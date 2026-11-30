//go:build integration

package integration

// End-to-end tests for habit checklist steps (drserver#126): real HTTP
// handlers, the production DBHabitService, and the real habit_steps /
// habit_step_checks migration on Postgres.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dr/server/api/handlers"
	"dr/server/database"
	"dr/server/internal/testutil"
	"dr/server/types"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func habitStepsRouter() *gin.Engine {
	return testutil.NewTestRouterFromHandlers(&handlers.Handlers{
		Habit: handlers.NewHabitHandler(testDB),
	})
}

// stepsHabitJSON is a habit as the API returns it, decoded loosely enough to
// also check that "steps" / "checked_step_ids" are arrays and never null.
type stepsHabitJSON struct {
	HabitID        string            `json:"habit_id"`
	Title          string            `json:"title"`
	Steps          []types.HabitStep `json:"steps"`
	IsCompleted    bool              `json:"is_completed"`
	CheckedStepIDs []string          `json:"checked_step_ids"`
}

func mustStatus(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("status: got %d, want %d; body=%s", w.Code, want, w.Body.String())
	}
}

func stepInputs(titles ...string) []types.HabitStepInput {
	out := make([]types.HabitStepInput, len(titles))
	for i, title := range titles {
		out[i] = types.HabitStepInput{Title: title}
	}
	return out
}

// createStepsHabit creates a daily habit starting 2026-11-01 with the given
// step titles and returns it as the API returned it.
func createStepsHabit(t *testing.T, r *gin.Engine, userID, title string, steps ...string) stepsHabitJSON {
	t.Helper()
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	w := testutil.Do(t, r, http.MethodPost, "/api/v1/habits", userID, types.CreateHabitRequest{
		Title:          title,
		RecurrenceType: types.RecurrenceDaily,
		StartDate:      &start,
		Steps:          stepInputs(steps...),
	})
	mustStatus(t, w, http.StatusCreated)
	if !strings.Contains(w.Body.String(), `"steps":[`) {
		t.Fatalf("create response must carry a steps array; body=%s", w.Body.String())
	}
	var h stepsHabitJSON
	testutil.DecodeJSON(t, w, &h)
	return h
}

func stepIDs(h stepsHabitJSON) []string {
	ids := make([]string, len(h.Steps))
	for i, s := range h.Steps {
		ids[i] = s.StepID
	}
	return ids
}

func checkStep(t *testing.T, r *gin.Engine, method, userID, habitID, stepID, date string) (*httptest.ResponseRecorder, types.HabitStepCheckResponse) {
	t.Helper()
	path := "/api/v1/habits/" + habitID + "/steps/" + stepID + "/check"
	if date != "" {
		path += "?date=" + date
	}
	w := testutil.Do(t, r, method, path, userID, nil)
	var resp types.HabitStepCheckResponse
	if w.Code == http.StatusOK {
		if !strings.Contains(w.Body.String(), `"checked_step_ids":[`) {
			t.Fatalf("checked_step_ids must be an array; body=%s", w.Body.String())
		}
		testutil.DecodeJSON(t, w, &resp)
	}
	return w, resp
}

func habitForDate(t *testing.T, r *gin.Engine, userID, habitID, date string) stepsHabitJSON {
	t.Helper()
	w := testutil.Do(t, r, http.MethodGet, "/api/v1/habits/date/"+date, userID, nil)
	mustStatus(t, w, http.StatusOK)
	var list []stepsHabitJSON
	testutil.DecodeJSON(t, w, &list)
	for _, h := range list {
		if h.HabitID == habitID {
			if h.CheckedStepIDs == nil || h.Steps == nil {
				t.Fatalf("steps/checked_step_ids must never be null; body=%s", w.Body.String())
			}
			return h
		}
	}
	t.Fatalf("habit %s not in /habits/date/%s; body=%s", habitID, date, w.Body.String())
	return stepsHabitJSON{}
}

func completionCount(t *testing.T, habitID, date string) int {
	t.Helper()
	return countRows(t, `select count(*) from habit_completions where habit_id = ? and date = ?::date`, habitID, date)
}

func TestHabitSteps_CreateUpdateReplace(t *testing.T) {
	r := habitStepsRouter()
	user := createUser(t, "UTC")

	h := createStepsHabit(t, r, user, "Morning routine", "Hydrate", "Mobility 10 min", "Journal")
	if len(h.Steps) != 3 {
		t.Fatalf("want 3 steps, got %+v", h.Steps)
	}
	for i, s := range h.Steps {
		if s.Position != i || s.StepID == "" {
			t.Errorf("step %d = %+v, want position %d and an id", i, s, i)
		}
	}
	if h.Steps[1].Title != "Mobility 10 min" {
		t.Errorf("step order: %+v", h.Steps)
	}

	// GET returns the same list.
	w := testutil.Do(t, r, http.MethodGet, "/api/v1/habits/"+h.HabitID, user, nil)
	mustStatus(t, w, http.StatusOK)
	var got stepsHabitJSON
	testutil.DecodeJSON(t, w, &got)
	if len(got.Steps) != 3 || got.Steps[2].StepID != h.Steps[2].StepID {
		t.Fatalf("GET steps mismatch: %+v", got.Steps)
	}

	// Check "Mobility" today so we can see the check survive the edit.
	w, _ = checkStep(t, r, http.MethodPost, user, h.HabitID, h.Steps[1].StepID, "2026-11-02")
	mustStatus(t, w, http.StatusOK)

	// Replace: keep Mobility (renamed, moved first), add a new step, drop
	// Hydrate and Journal.
	keep := h.Steps[1].StepID
	newSteps := []types.HabitStepInput{{StepID: &keep, Title: "  Mobility 15 min  "}, {Title: "Cold shower"}}
	w = testutil.Do(t, r, http.MethodPatch, "/api/v1/habits/"+h.HabitID, user, types.UpdateHabitRequest{Steps: &newSteps})
	mustStatus(t, w, http.StatusOK)
	testutil.DecodeJSON(t, w, &got)
	if len(got.Steps) != 2 {
		t.Fatalf("after replace want 2 steps, got %+v", got.Steps)
	}
	if got.Steps[0].StepID != keep || got.Steps[0].Title != "Mobility 15 min" || got.Steps[0].Position != 0 {
		t.Errorf("kept step = %+v, want id %s, trimmed new title, position 0", got.Steps[0], keep)
	}
	if got.Steps[1].StepID == "" || got.Steps[1].StepID == keep || got.Steps[1].Position != 1 {
		t.Errorf("new step = %+v", got.Steps[1])
	}
	if n := countRows(t, `select count(*) from habit_steps where habit_id = ?`, h.HabitID); n != 2 {
		t.Errorf("habit_steps rows = %d, want 2 (removed steps deleted)", n)
	}
	day := habitForDate(t, r, user, h.HabitID, "2026-11-02")
	if len(day.CheckedStepIDs) != 1 || day.CheckedStepIDs[0] != keep {
		t.Errorf("check on kept step must survive the edit, got %v", day.CheckedStepIDs)
	}

	// PATCH without steps leaves them alone.
	title := "Morning routine v2"
	w = testutil.Do(t, r, http.MethodPatch, "/api/v1/habits/"+h.HabitID, user, types.UpdateHabitRequest{Title: &title})
	mustStatus(t, w, http.StatusOK)
	testutil.DecodeJSON(t, w, &got)
	if len(got.Steps) != 2 || got.Title != title {
		t.Errorf("PATCH without steps changed them: %+v", got)
	}

	// A step_id from another habit is rejected and changes nothing.
	other := createStepsHabit(t, r, user, "Evening", "Read")
	foreign := other.Steps[0].StepID
	bad := []types.HabitStepInput{{StepID: &foreign, Title: "stolen"}}
	w = testutil.Do(t, r, http.MethodPatch, "/api/v1/habits/"+h.HabitID, user, types.UpdateHabitRequest{Steps: &bad})
	mustStatus(t, w, http.StatusBadRequest)
	if n := countRows(t, `select count(*) from habit_steps where habit_id = ?`, h.HabitID); n != 2 {
		t.Errorf("rejected PATCH changed steps: %d rows", n)
	}

	// Too many steps / blank title are 400.
	many := make([]types.HabitStepInput, types.MaxHabitSteps+1)
	for i := range many {
		many[i] = types.HabitStepInput{Title: "s"}
	}
	w = testutil.Do(t, r, http.MethodPatch, "/api/v1/habits/"+h.HabitID, user, types.UpdateHabitRequest{Steps: &many})
	mustStatus(t, w, http.StatusBadRequest)
	blank := stepInputs("   ")
	w = testutil.Do(t, r, http.MethodPatch, "/api/v1/habits/"+h.HabitID, user, types.UpdateHabitRequest{Steps: &blank})
	mustStatus(t, w, http.StatusBadRequest)

	// steps: [] removes them all.
	empty := []types.HabitStepInput{}
	w = testutil.Do(t, r, http.MethodPatch, "/api/v1/habits/"+h.HabitID, user, types.UpdateHabitRequest{Steps: &empty})
	mustStatus(t, w, http.StatusOK)
	if !strings.Contains(w.Body.String(), `"steps":[]`) {
		t.Errorf("want steps: [] after clearing; body=%s", w.Body.String())
	}

	// A habit created without steps reports steps: [] everywhere.
	plain := createStepsHabit(t, r, user, "Plain")
	if len(plain.Steps) != 0 {
		t.Errorf("plain habit steps = %+v", plain.Steps)
	}
	w = testutil.Do(t, r, http.MethodGet, "/api/v1/habits", user, nil)
	mustStatus(t, w, http.StatusOK)
	if strings.Contains(w.Body.String(), `"steps":null`) {
		t.Errorf("GET /habits must not return steps: null; body=%s", w.Body.String())
	}
}

func TestHabitSteps_CheckingCompletesOnlyWhenAllChecked(t *testing.T) {
	r := habitStepsRouter()
	user := createUser(t, "UTC")
	h := createStepsHabit(t, r, user, "Morning routine", "Hydrate", "Mobility", "Journal")
	ids := stepIDs(h)
	const day = "2026-11-02"

	// Partial: two of three checked.
	for _, id := range ids[:2] {
		w, resp := checkStep(t, r, http.MethodPost, user, h.HabitID, id, day)
		mustStatus(t, w, http.StatusOK)
		if resp.IsCompleted {
			t.Fatalf("partial check completed the habit: %+v", resp)
		}
	}
	// Idempotent re-check.
	w, resp := checkStep(t, r, http.MethodPost, user, h.HabitID, ids[0], day)
	mustStatus(t, w, http.StatusOK)
	if len(resp.CheckedStepIDs) != 2 || resp.IsCompleted || resp.Date != day || resp.HabitID != h.HabitID {
		t.Fatalf("after partial checks: %+v", resp)
	}
	if n := completionCount(t, h.HabitID, day); n != 0 {
		t.Fatalf("partial check created %d completions", n)
	}

	// No effect on stats.
	w = testutil.Do(t, r, http.MethodGet, "/api/v1/habits/"+h.HabitID+"/stats", user, nil)
	mustStatus(t, w, http.StatusOK)
	var stats types.HabitStatsResponse
	testutil.DecodeJSON(t, w, &stats)
	if stats.TotalCompletions != 0 || stats.CurrentStreak != 0 {
		t.Errorf("partial check moved stats: %+v", stats)
	}
	dayView := habitForDate(t, r, user, h.HabitID, day)
	if dayView.IsCompleted || len(dayView.CheckedStepIDs) != 2 {
		t.Errorf("/habits/date after partial: %+v", dayView)
	}

	// Last step completes.
	w, resp = checkStep(t, r, http.MethodPost, user, h.HabitID, ids[2], day)
	mustStatus(t, w, http.StatusOK)
	if !resp.IsCompleted || len(resp.CheckedStepIDs) != 3 {
		t.Fatalf("checking last step: %+v", resp)
	}
	if n := completionCount(t, h.HabitID, day); n != 1 {
		t.Fatalf("want 1 completion after last step, got %d", n)
	}
	// Re-checking a step of a completed habit is fine and does not duplicate.
	w, resp = checkStep(t, r, http.MethodPost, user, h.HabitID, ids[2], day)
	mustStatus(t, w, http.StatusOK)
	if !resp.IsCompleted || completionCount(t, h.HabitID, day) != 1 {
		t.Fatalf("re-check after completion: %+v", resp)
	}

	// The next occurrence starts with nothing checked.
	next := habitForDate(t, r, user, h.HabitID, "2026-11-03")
	if next.IsCompleted || len(next.CheckedStepIDs) != 0 || len(next.Steps) != 3 {
		t.Errorf("next occurrence: %+v", next)
	}
	// /habits/range shows the same per day.
	w = testutil.Do(t, r, http.MethodGet, "/api/v1/habits/range?start=2026-11-02&end=2026-11-03", user, nil)
	mustStatus(t, w, http.StatusOK)
	var byDate map[string][]stepsHabitJSON
	testutil.DecodeJSON(t, w, &byDate)
	if got := byDate[day][0]; !got.IsCompleted || len(got.CheckedStepIDs) != 3 {
		t.Errorf("range %s: %+v", day, got)
	}
	if got := byDate["2026-11-03"][0]; got.IsCompleted || got.CheckedStepIDs == nil || len(got.CheckedStepIDs) != 0 {
		t.Errorf("range next day: %+v", got)
	}

	// Unchecking one step uncompletes and leaves the others checked.
	w, resp = checkStep(t, r, http.MethodDelete, user, h.HabitID, ids[1], day)
	mustStatus(t, w, http.StatusOK)
	if resp.IsCompleted || len(resp.CheckedStepIDs) != 2 {
		t.Fatalf("uncheck: %+v", resp)
	}
	if n := completionCount(t, h.HabitID, day); n != 0 {
		t.Fatalf("uncheck left %d completions", n)
	}
	// Idempotent uncheck.
	w, resp = checkStep(t, r, http.MethodDelete, user, h.HabitID, ids[1], day)
	mustStatus(t, w, http.StatusOK)
	if resp.IsCompleted || len(resp.CheckedStepIDs) != 2 {
		t.Fatalf("repeat uncheck: %+v", resp)
	}
}

func TestHabitSteps_CompleteEndpointsSyncSteps(t *testing.T) {
	r := habitStepsRouter()
	user := createUser(t, "UTC")
	h := createStepsHabit(t, r, user, "Morning routine", "Hydrate", "Journal")
	const day = "2026-11-04"
	date := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)

	w := testutil.Do(t, r, http.MethodPost, "/api/v1/habits/"+h.HabitID+"/complete", user,
		types.CompleteHabitRequest{Date: &date})
	mustStatus(t, w, http.StatusCreated)
	view := habitForDate(t, r, user, h.HabitID, day)
	if !view.IsCompleted || len(view.CheckedStepIDs) != 2 {
		t.Fatalf("POST /complete must check every step: %+v", view)
	}

	w = testutil.Do(t, r, http.MethodDelete, "/api/v1/habits/"+h.HabitID+"/complete?date="+day, user, nil)
	mustStatus(t, w, http.StatusOK)
	view = habitForDate(t, r, user, h.HabitID, day)
	if view.IsCompleted || len(view.CheckedStepIDs) != 0 {
		t.Fatalf("DELETE /complete must clear every check: %+v", view)
	}

	// A habit without steps still completes as before.
	plain := createStepsHabit(t, r, user, "Plain")
	w = testutil.Do(t, r, http.MethodPost, "/api/v1/habits/"+plain.HabitID+"/complete", user,
		types.CompleteHabitRequest{Date: &date})
	mustStatus(t, w, http.StatusCreated)
	if view := habitForDate(t, r, user, plain.HabitID, day); !view.IsCompleted || len(view.CheckedStepIDs) != 0 {
		t.Fatalf("plain habit: %+v", view)
	}
}

func TestHabitSteps_OtherUsersStepsAreNotFound(t *testing.T) {
	r := habitStepsRouter()
	owner := createUser(t, "UTC")
	intruder := createUser(t, "UTC")
	h := createStepsHabit(t, r, owner, "Owner habit", "Only step")
	mine := createStepsHabit(t, r, intruder, "Intruder habit", "Mine")
	stepID := h.Steps[0].StepID

	cases := []struct {
		name, method, user, habit, step string
	}{
		{"check another user's step", http.MethodPost, intruder, h.HabitID, stepID},
		{"uncheck another user's step", http.MethodDelete, intruder, h.HabitID, stepID},
		{"own habit, foreign step", http.MethodPost, intruder, mine.HabitID, stepID},
		{"owner, step from a different habit", http.MethodPost, owner, h.HabitID, mine.Steps[0].StepID},
		{"unknown step", http.MethodPost, owner, h.HabitID, uuid.NewString()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := checkStep(t, r, tc.method, tc.user, tc.habit, tc.step, "2026-11-02")
			mustStatus(t, w, http.StatusNotFound)
		})
	}
	if n := countRows(t, `select count(*) from habit_step_checks where step_id = ?`, stepID); n != 0 {
		t.Errorf("foreign check wrote %d rows", n)
	}
	if n := countRows(t, `select count(*) from habit_completions where habit_id = ?`, h.HabitID); n != 0 {
		t.Errorf("foreign check completed the habit")
	}

	// Another user can't graft the step onto their habit via PATCH either.
	bad := []types.HabitStepInput{{StepID: &stepID, Title: "x"}}
	w := testutil.Do(t, r, http.MethodPatch, "/api/v1/habits/"+mine.HabitID, intruder, types.UpdateHabitRequest{Steps: &bad})
	mustStatus(t, w, http.StatusBadRequest)
}

func TestHabitSteps_DefaultDateIsUsersToday(t *testing.T) {
	r := habitStepsRouter()
	// Far east of UTC, so "today" here can be a day ahead of UTC's today.
	user := createUser(t, "Pacific/Kiritimati")
	h := createStepsHabit(t, r, user, "Routine", "Only")

	w, resp := checkStep(t, r, http.MethodPost, user, h.HabitID, h.Steps[0].StepID, "")
	mustStatus(t, w, http.StatusOK)
	loc, _ := time.LoadLocation("Pacific/Kiritimati")
	if want := types.Now().In(loc).Format("2006-01-02"); resp.Date != want {
		t.Errorf("default date = %s, want user's today %s", resp.Date, want)
	}
	if !resp.IsCompleted {
		t.Errorf("single step checked must complete: %+v", resp)
	}
}

func TestHabitSteps_DoNotCountTowardFreeHabitLimit(t *testing.T) {
	r := habitStepsRouter()
	user := createUser(t, "UTC")

	full := make([]string, types.MaxHabitSteps)
	for i := range full {
		full[i] = "step"
	}
	for i := 0; i < types.FreeLimits.ActiveHabits-1; i++ {
		createStepsHabit(t, r, user, "habit", full...)
	}
	limitErr, err := database.CheckCreateHabit(user)
	if err != nil {
		t.Fatalf("CheckCreateHabit: %v", err)
	}
	if limitErr != nil {
		t.Fatalf("steps were counted toward the habit limit: %+v", limitErr)
	}

	createStepsHabit(t, r, user, "last", full...)
	limitErr, err = database.CheckCreateHabit(user)
	if err != nil {
		t.Fatalf("CheckCreateHabit: %v", err)
	}
	if limitErr == nil || limitErr.Current != types.FreeLimits.ActiveHabits {
		t.Fatalf("want limit hit at exactly %d habits, got %+v", types.FreeLimits.ActiveHabits, limitErr)
	}
}

// Guard against the JSON helpers drifting: a decoded nil must have come from
// a missing/null field, which the API must never send.
func TestHabitSteps_JSONNeverNull(t *testing.T) {
	b, _ := json.Marshal(types.HabitWithStatus{})
	if !strings.Contains(string(b), `"steps":[]`) || !strings.Contains(string(b), `"checked_step_ids":[]`) {
		t.Fatalf("zero HabitWithStatus marshals as %s", b)
	}
}
