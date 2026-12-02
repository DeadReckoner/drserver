//go:build integration

package integration

// End-to-end tests for habit checklist steps (drserver#126): real HTTP
// handlers, the production DBHabitService, and the real habit_steps /
// habit_step_checks migration on Postgres.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"dr/server/analytics"
	"dr/server/api/handlers"
	"dr/server/database"
	"dr/server/internal/testutil"
	"dr/server/types"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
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

// --- Concurrency -----------------------------------------------------------------
//
// These fire real requests at the same moment against real Postgres. Before
// the check, the state read and the completion change shared one transaction
// under the habit's row lock, each of them failed on some rounds.

// stepEventCounter is an analytics sink that counts events by name.
type stepEventCounter struct {
	mu sync.Mutex
	n  map[string]int
}

func (e *stepEventCounter) Send(ev analytics.Event) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.n[ev.EventName]++
}
func (e *stepEventCounter) Close(context.Context) error { return nil }
func (e *stepEventCounter) count(name string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.n[name]
}

func countStepEvents(t *testing.T) *stepEventCounter {
	t.Helper()
	rec := &stepEventCounter{n: map[string]int{}}
	t.Cleanup(analytics.SetSink(rec))
	return rec
}

// toggleResult is one step request's outcome. It is collected inside a
// goroutine, so nothing here may fail the test directly.
type toggleResult struct {
	status int
	resp   types.HabitStepCheckResponse
	body   string
}

// toggleTogether sends every request at the same moment and returns the
// results in the order given. Each request is {method, stepID}.
func toggleTogether(t *testing.T, r *gin.Engine, userID, habitID, date string, requests ...[2]string) []toggleResult {
	t.Helper()
	results := make([]toggleResult, len(requests))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, req := range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w := testutil.Do(t, r, req[0], "/api/v1/habits/"+habitID+"/steps/"+req[1]+"/check?date="+date, userID, nil)
			res := toggleResult{status: w.Code, body: w.Body.String()}
			_ = json.Unmarshal(w.Body.Bytes(), &res.resp)
			results[i] = res
		}()
	}
	close(start)
	wg.Wait()
	for i, res := range results {
		if res.status != http.StatusOK {
			t.Fatalf("request %d (%s %s): status %d; body=%s", i, requests[i][0], requests[i][1], res.status, res.body)
		}
	}
	return results
}

const raceRounds = 40

func TestHabitSteps_CheckAndUncheckTogether_NeverLeavePartialCredit(t *testing.T) {
	r := habitStepsRouter()
	user := createUser(t, "UTC")
	h := createStepsHabit(t, r, user, "Two steps", "A", "B")
	a, b := stepIDs(h)[0], stepIDs(h)[1]
	const day = "2026-11-02"

	for round := 0; round < raceRounds; round++ {
		// Start from: A checked, B unchecked, not completed.
		w, _ := checkStep(t, r, http.MethodPost, user, h.HabitID, a, day)
		mustStatus(t, w, http.StatusOK)
		w, _ = checkStep(t, r, http.MethodDelete, user, h.HabitID, b, day)
		mustStatus(t, w, http.StatusOK)

		// Check B and uncheck A at the same moment. Whichever runs first, A
		// ends unchecked, so the habit must not end completed.
		results := toggleTogether(t, r, user, h.HabitID, day,
			[2]string{http.MethodPost, b}, [2]string{http.MethodDelete, a})

		for i, res := range results {
			if res.resp.IsCompleted && len(res.resp.CheckedStepIDs) != 2 {
				t.Fatalf("round %d, request %d: completed with %d of 2 steps checked: %s", round, i, len(res.resp.CheckedStepIDs), res.body)
			}
		}
		view := habitForDate(t, r, user, h.HabitID, day)
		if len(view.CheckedStepIDs) != 1 || view.CheckedStepIDs[0] != b {
			t.Fatalf("round %d: checked = %v, want only B", round, view.CheckedStepIDs)
		}
		if n := completionCount(t, h.HabitID, day); n != 0 || view.IsCompleted {
			t.Fatalf("round %d: habit is completed (rows=%d, is_completed=%v) with step A unchecked", round, n, view.IsCompleted)
		}
	}
}

func TestHabitSteps_LastTwoChecksTogether_CompleteExactlyOnce(t *testing.T) {
	rec := countStepEvents(t)
	r := habitStepsRouter()
	user := createUser(t, "UTC")
	h := createStepsHabit(t, r, user, "Two steps", "A", "B")
	a, b := stepIDs(h)[0], stepIDs(h)[1]
	const day = "2026-11-02"

	for round := 0; round < raceRounds; round++ {
		// Both steps checked at the same moment, from nothing checked. Each
		// request alone sees only part of the list checked unless they are
		// serialized; the habit must still end completed, once.
		toggleTogether(t, r, user, h.HabitID, day,
			[2]string{http.MethodPost, a}, [2]string{http.MethodPost, b})

		view := habitForDate(t, r, user, h.HabitID, day)
		if n := completionCount(t, h.HabitID, day); n != 1 || !view.IsCompleted || len(view.CheckedStepIDs) != 2 {
			t.Fatalf("round %d: rows=%d is_completed=%v checked=%v, want completed once with both checked", round, n, view.IsCompleted, view.CheckedStepIDs)
		}
		if got := rec.count(analytics.EventWorkItemCompleted); got != round+1 {
			t.Fatalf("round %d: work_item_completed emitted %d times in total, want %d", round, got, round+1)
		}

		// Back to nothing checked for the next round.
		for _, id := range []string{a, b} {
			w, _ := checkStep(t, r, http.MethodDelete, user, h.HabitID, id, day)
			mustStatus(t, w, http.StatusOK)
		}
	}
}

func TestHabitSteps_TwoUnchecksTogether_EmitOneSkipped(t *testing.T) {
	rec := countStepEvents(t)
	r := habitStepsRouter()
	user := createUser(t, "UTC")
	h := createStepsHabit(t, r, user, "Two steps", "A", "B")
	a, b := stepIDs(h)[0], stepIDs(h)[1]
	const day = "2026-11-02"

	for round := 0; round < raceRounds; round++ {
		// Complete the habit, one step at a time.
		for _, id := range []string{a, b} {
			w, _ := checkStep(t, r, http.MethodPost, user, h.HabitID, id, day)
			mustStatus(t, w, http.StatusOK)
		}
		if n := completionCount(t, h.HabitID, day); n != 1 {
			t.Fatalf("round %d: setup left %d completions, want 1", round, n)
		}

		// Uncheck both at the same moment. Only one request removes the
		// completion, so only one may report it.
		toggleTogether(t, r, user, h.HabitID, day,
			[2]string{http.MethodDelete, a}, [2]string{http.MethodDelete, b})

		if n := completionCount(t, h.HabitID, day); n != 0 {
			t.Fatalf("round %d: %d completions left after unchecking both steps", round, n)
		}
		if got := rec.count(analytics.EventWorkItemSkipped); got != round+1 {
			t.Fatalf("round %d: work_item_skipped emitted %d times in total, want %d (one per completion removed)", round, got, round+1)
		}
	}
	if done, skipped := rec.count(analytics.EventWorkItemCompleted), rec.count(analytics.EventWorkItemSkipped); done != skipped {
		t.Errorf("completed=%d skipped=%d: every completion was undone, so they must net to zero", done, skipped)
	}
}

// --- Editing the step list ---------------------------------------------------------

func TestHabitSteps_RemovingTheOnlyUncheckedStep_CompletesToday(t *testing.T) {
	rec := countStepEvents(t)
	r := habitStepsRouter()
	user := createUser(t, "UTC")
	h := createStepsHabit(t, r, user, "Morning routine", "Hydrate", "Journal")
	hydrate, journal := h.Steps[0], h.Steps[1]
	today := time.Now().UTC().Format("2006-01-02")

	// Today: Hydrate checked, Journal not. No date param, so the server uses
	// the user's today, the same day the edit below brings in line.
	w, resp := checkStep(t, r, http.MethodPost, user, h.HabitID, hydrate.StepID, "")
	mustStatus(t, w, http.StatusOK)
	if resp.IsCompleted || resp.Date != today {
		t.Fatalf("after one of two steps: %+v (today=%s)", resp, today)
	}

	// An edit that keeps both steps changes nothing about completion.
	both := []types.HabitStepInput{
		{StepID: &hydrate.StepID, Title: "Hydrate"},
		{StepID: &journal.StepID, Title: "Journal (5 min)"},
	}
	w = testutil.Do(t, r, http.MethodPatch, "/api/v1/habits/"+h.HabitID, user, types.UpdateHabitRequest{Steps: &both})
	mustStatus(t, w, http.StatusOK)
	if n := completionCount(t, h.HabitID, today); n != 0 {
		t.Fatalf("an edit with a step still unchecked created %d completions", n)
	}

	// Remove Journal, the only unchecked step. Every remaining step is now
	// checked, so today must count as complete without another tap.
	onlyHydrate := []types.HabitStepInput{{StepID: &hydrate.StepID, Title: "Hydrate"}}
	w = testutil.Do(t, r, http.MethodPatch, "/api/v1/habits/"+h.HabitID, user, types.UpdateHabitRequest{Steps: &onlyHydrate})
	mustStatus(t, w, http.StatusOK)

	if n := completionCount(t, h.HabitID, today); n != 1 {
		t.Fatalf("want 1 completion for today after removing the only unchecked step, got %d", n)
	}
	view := habitForDate(t, r, user, h.HabitID, today)
	if !view.IsCompleted || len(view.Steps) != 1 || len(view.CheckedStepIDs) != 1 {
		t.Errorf("today after the edit: %+v", view)
	}
	if got := rec.count(analytics.EventWorkItemCompleted); got != 1 {
		t.Errorf("work_item_completed emitted %d times, want 1", got)
	}

	// Saving the same list again must not complete or report it a second time.
	w = testutil.Do(t, r, http.MethodPatch, "/api/v1/habits/"+h.HabitID, user, types.UpdateHabitRequest{Steps: &onlyHydrate})
	mustStatus(t, w, http.StatusOK)
	if n, got := completionCount(t, h.HabitID, today), rec.count(analytics.EventWorkItemCompleted); n != 1 || got != 1 {
		t.Errorf("after a repeat edit: completions=%d events=%d, want 1 and 1", n, got)
	}
}

// --- POST / DELETE /complete on a habit with steps ---------------------------------

// invariantHolds reports whether "completed exactly when every step is
// checked" holds for the habit on a date.
func invariantHolds(t *testing.T, r *gin.Engine, userID, habitID, date string, stepCount int) (bool, string) {
	t.Helper()
	view := habitForDate(t, r, userID, habitID, date)
	rows := completionCount(t, habitID, date)
	allChecked := len(view.CheckedStepIDs) == stepCount
	ok := (rows == 1) == allChecked && view.IsCompleted == allChecked
	return ok, "completions=" + string(rune('0'+rows)) + " is_completed=" + map[bool]string{true: "true", false: "false"}[view.IsCompleted] +
		" checked=" + strings.Join(view.CheckedStepIDs, ",")
}

// together runs every function at the same moment.
func together(fns ...func()) {
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, fn := range fns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			fn()
		}()
	}
	close(start)
	wg.Wait()
}

func TestHabitSteps_CompleteEndpointAndStepToggleTogether_StayInStep(t *testing.T) {
	r := habitStepsRouter()
	user := createUser(t, "UTC")
	h := createStepsHabit(t, r, user, "Two steps", "A", "B")
	a := stepIDs(h)[0]
	const day = "2026-11-05"
	date := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	stepPath := "/api/v1/habits/" + h.HabitID + "/steps/" + a + "/check?date=" + day
	completePath := "/api/v1/habits/" + h.HabitID + "/complete"
	// Marshalled up front: testutil.Do fails the test on a marshal error,
	// which must not happen inside a goroutine.
	body := types.CompleteHabitRequest{Date: &date}

	for round := 0; round < raceRounds; round++ {
		// From nothing checked: POST /complete (another device, or an older
		// build) at the same moment as an uncheck of step A.
		together(
			func() { testutil.Do(t, r, http.MethodPost, completePath, user, body) },
			func() { testutil.Do(t, r, http.MethodDelete, stepPath, user, nil) },
		)
		if ok, state := invariantHolds(t, r, user, h.HabitID, day, 2); !ok {
			t.Fatalf("round %d, complete with uncheck: %s", round, state)
		}

		// Make it completed with every step checked, then DELETE /complete at
		// the same moment as a re-check of step A.
		w := testutil.Do(t, r, http.MethodDelete, completePath+"?date="+day, user, nil)
		mustStatus(t, w, http.StatusOK)
		w = testutil.Do(t, r, http.MethodPost, completePath, user, body)
		mustStatus(t, w, http.StatusCreated)
		together(
			func() { testutil.Do(t, r, http.MethodDelete, completePath+"?date="+day, user, nil) },
			func() { testutil.Do(t, r, http.MethodPost, stepPath, user, nil) },
		)
		if ok, state := invariantHolds(t, r, user, h.HabitID, day, 2); !ok {
			t.Fatalf("round %d, uncomplete with re-check: %s", round, state)
		}

		// Back to nothing checked for the next round.
		w = testutil.Do(t, r, http.MethodDelete, completePath+"?date="+day, user, nil)
		mustStatus(t, w, http.StatusOK)
	}
}

func TestHabitSteps_CompleteEndpoint_SomeoneElsesHabit_IsNotFound(t *testing.T) {
	r := habitStepsRouter()
	owner := createUser(t, "UTC")
	other := createUser(t, "UTC")
	h := createStepsHabit(t, r, owner, "Mine", "A")
	const day = "2026-11-06"
	date := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)

	w := testutil.Do(t, r, http.MethodPost, "/api/v1/habits/"+h.HabitID+"/complete", other, types.CompleteHabitRequest{Date: &date})
	mustStatus(t, w, http.StatusNotFound)
	if n := completionCount(t, h.HabitID, day); n != 0 {
		t.Fatalf("another user created %d completions on this habit", n)
	}
	// The slot is still free for the owner.
	w = testutil.Do(t, r, http.MethodPost, "/api/v1/habits/"+h.HabitID+"/complete", owner, types.CompleteHabitRequest{Date: &date})
	mustStatus(t, w, http.StatusCreated)
}

// --- Row level security ------------------------------------------------------------
//
// The API server connects as a role that bypasses RLS, but the mobile app
// also ships a Supabase client, so these tables are reachable through
// PostgREST as the signed-in user. These tests act as that user.

// asSupabaseUser runs fn in a transaction as the "authenticated" role with the
// given user as auth.uid(), the way a PostgREST request arrives.
func asSupabaseUser(userID string, fn func(tx *gorm.DB) error) error {
	return testDB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`select set_config('request.jwt.claim.sub', ?, true)`, userID).Error; err != nil {
			return err
		}
		if err := tx.Exec(`set local role authenticated`).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

func TestHabitSteps_RLS_AnAnchorCannotOccupyTheOwnersCheck(t *testing.T) {
	// The harness creates the auth schema itself; real Supabase already lets
	// signed-in users call auth.uid().
	if err := testDB.Exec(`grant usage on schema auth to authenticated`).Error; err != nil {
		t.Fatalf("grant: %v", err)
	}
	r := habitStepsRouter()
	owner := createUser(t, "UTC")
	anchor := createUser(t, "UTC")
	h := createStepsHabit(t, r, owner, "Morning routine", "Hydrate")
	other := createStepsHabit(t, r, owner, "Evening routine", "Stretch")
	step := stepIDs(h)[0]
	otherStep := stepIDs(other)[0]
	const day = "2026-11-07"
	if err := testDB.Exec(`update habits set anchor_id = ? where habit_id = ?`, anchor, h.HabitID).Error; err != nil {
		t.Fatalf("set anchor: %v", err)
	}
	insertCheck := `insert into habit_step_checks (habit_id, step_id, user_id, date) values (?, ?, ?, ?::date)`

	// In production an anchor can read the habit's step ids (the "Anchors can
	// view steps of habits they anchor" policy), which is what makes the
	// next part reachable. The harness does not load that part of the habits
	// policies, so the ids are simply used here.

	// The anchor writes a check for the owner's step under their own user
	// id. The primary key is (step_id, date), so if this went in, the owner's
	// own check for that day would conflict and silently do nothing.
	err := asSupabaseUser(anchor, func(tx *gorm.DB) error {
		return tx.Exec(insertCheck, h.HabitID, step, anchor, day).Error
	})
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Fatalf("an anchor's check on someone else's habit must be refused by RLS, got err=%v", err)
	}

	// The owner can still check the step through the API and complete.
	w, resp := checkStep(t, r, http.MethodPost, owner, h.HabitID, step, day)
	mustStatus(t, w, http.StatusOK)
	if !resp.IsCompleted {
		t.Fatalf("owner's check did not complete the habit: %+v", resp)
	}

	// The owner may write their own check directly too...
	if err := asSupabaseUser(owner, func(tx *gorm.DB) error {
		return tx.Exec(insertCheck, h.HabitID, step, owner, "2026-11-08").Error
	}); err != nil {
		t.Fatalf("owner's own check was refused: %v", err)
	}
	// ...but not one that names a step of a different habit.
	err = asSupabaseUser(owner, func(tx *gorm.DB) error {
		return tx.Exec(insertCheck, h.HabitID, otherStep, owner, "2026-11-08").Error
	})
	if err == nil || !strings.Contains(err.Error(), "habit_step_checks_step_fkey") {
		t.Fatalf("a check naming another habit's step must be refused by the foreign key, got err=%v", err)
	}
}
