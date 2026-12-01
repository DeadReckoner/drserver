package handlers_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"dr/server/analytics"
	"dr/server/internal/testutil"
	"dr/server/types"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// stepEventRecorder is an analytics sink that keeps event names, so tests can
// assert which completion events a step action emitted.
type stepEventRecorder struct {
	mu    sync.Mutex
	names []string
}

func (r *stepEventRecorder) Send(e analytics.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names = append(r.names, e.EventName)
}
func (r *stepEventRecorder) Close(context.Context) error { return nil }
func (r *stepEventRecorder) count(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, got := range r.names {
		if got == name {
			n++
		}
	}
	return n
}

func recordEvents(t *testing.T) *stepEventRecorder {
	t.Helper()
	rec := &stepEventRecorder{}
	t.Cleanup(analytics.SetSink(rec))
	return rec
}

func stepPath(habitID, stepID, query string) string {
	p := "/api/v1/habits/" + habitID + "/steps/" + stepID + "/check"
	if query != "" {
		p += "?" + query
	}
	return p
}

// --- Create / Update with steps ----------------------------------------------

func TestHabitSteps_Create_PassesTrimmedOrderedSteps(t *testing.T) {
	var received types.Habit
	svc := &testutil.FakeHabitService{
		CreateFunc: func(c *gin.Context, h types.Habit) (types.Habit, error) {
			received = h
			h.HabitID = uuid.NewString()
			return h, nil
		},
	}
	router := newHabitRouter(svc)

	w := testutil.Do(t, router, http.MethodPost, "/api/v1/habits", testUser, types.CreateHabitRequest{
		Title:          "Morning routine",
		RecurrenceType: types.RecurrenceDaily,
		Steps: []types.HabitStepInput{
			{Title: " Hydrate "}, {Title: "Mobility 10 min"}, {Title: "Journal"},
		},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
	if len(received.Steps) != 3 {
		t.Fatalf("service got %d steps, want 3", len(received.Steps))
	}
	for i, want := range []string{"Hydrate", "Mobility 10 min", "Journal"} {
		if received.Steps[i].Title != want || received.Steps[i].Position != i {
			t.Errorf("step %d = %+v, want title %q position %d", i, received.Steps[i], want, i)
		}
	}
}

func TestHabitSteps_Create_NoSteps_ReturnsEmptyArray(t *testing.T) {
	svc := &testutil.FakeHabitService{
		CreateFunc: func(c *gin.Context, h types.Habit) (types.Habit, error) {
			h.HabitID = uuid.NewString()
			return h, nil
		},
	}
	router := newHabitRouter(svc)

	w := testutil.Do(t, router, http.MethodPost, "/api/v1/habits", testUser,
		types.CreateHabitRequest{Title: "plain", RecurrenceType: types.RecurrenceDaily})
	if w.Code != http.StatusCreated {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"steps":[]`) {
		t.Errorf("want steps: [] in body, got %s", w.Body.String())
	}
}

func TestHabitSteps_Create_InvalidSteps_Return400(t *testing.T) {
	existing := uuid.NewString()
	tooMany := make([]types.HabitStepInput, types.MaxHabitSteps+1)
	for i := range tooMany {
		tooMany[i] = types.HabitStepInput{Title: "s"}
	}
	cases := []struct {
		name  string
		steps []types.HabitStepInput
	}{
		{"too many", tooMany},
		{"blank title", []types.HabitStepInput{{Title: "   "}}},
		{"title too long", []types.HabitStepInput{{Title: strings.Repeat("a", types.MaxHabitStepTitleLength+1)}}},
		{"step_id on a new habit", []types.HabitStepInput{{StepID: &existing, Title: "x"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Unstubbed service: reaching it panics.
			router := newHabitRouter(&testutil.FakeHabitService{})
			w := testutil.Do(t, router, http.MethodPost, "/api/v1/habits", testUser, types.CreateHabitRequest{
				Title: "x", RecurrenceType: types.RecurrenceDaily, Steps: tc.steps,
			})
			if w.Code != http.StatusBadRequest {
				t.Errorf("got %d, want 400; body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func TestHabitSteps_Update_ReplacesStepsBeforeFields(t *testing.T) {
	id := uuid.NewString()
	keep := uuid.NewString()
	var order []string
	var replaced types.HabitSteps
	svc := &testutil.FakeHabitService{
		GetFunc: func(c *gin.Context, habitID string) types.Habit {
			return types.Habit{HabitID: habitID, Title: "old"}
		},
		ReplaceStepsFunc: func(c *gin.Context, _ string, steps types.HabitSteps) (types.HabitSteps, error) {
			order = append(order, "steps")
			replaced = steps
			return steps, nil
		},
		UpdateFunc: func(c *gin.Context, _ string, h types.Habit) (types.Habit, error) {
			order = append(order, "update")
			h.Steps = replaced
			return h, nil
		},
	}
	router := newHabitRouter(svc)

	steps := []types.HabitStepInput{{Title: "New first"}, {StepID: &keep, Title: "Kept"}}
	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/habits/"+id, testUser, types.UpdateHabitRequest{Steps: &steps})
	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
	if strings.Join(order, ",") != "steps,update" {
		t.Errorf("call order = %v, want steps then update", order)
	}
	if len(replaced) != 2 || replaced[1].StepID != keep || replaced[1].Position != 1 || replaced[0].StepID != "" {
		t.Errorf("replaced = %+v", replaced)
	}
}

func TestHabitSteps_Update_WithoutSteps_LeavesThemAlone(t *testing.T) {
	// ReplaceStepsFunc unset: calling it would panic.
	svc := &testutil.FakeHabitService{
		GetFunc: func(c *gin.Context, habitID string) types.Habit { return types.Habit{HabitID: habitID} },
		UpdateFunc: func(c *gin.Context, _ string, h types.Habit) (types.Habit, error) {
			return h, nil
		},
	}
	router := newHabitRouter(svc)

	title := "renamed"
	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/habits/"+uuid.NewString(), testUser,
		types.UpdateHabitRequest{Title: &title})
	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
}

func TestHabitSteps_Update_ForeignStepID_Returns400_NoFieldUpdate(t *testing.T) {
	// UpdateFunc unset: the field update must not run after a rejected list.
	svc := &testutil.FakeHabitService{
		GetFunc: func(c *gin.Context, habitID string) types.Habit { return types.Habit{HabitID: habitID} },
		ReplaceStepsFunc: func(c *gin.Context, _ string, _ types.HabitSteps) (types.HabitSteps, error) {
			return nil, types.ErrInvalidHabitStep
		},
	}
	router := newHabitRouter(svc)

	foreign := uuid.NewString()
	steps := []types.HabitStepInput{{StepID: &foreign, Title: "x"}}
	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/habits/"+uuid.NewString(), testUser,
		types.UpdateHabitRequest{Steps: &steps})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

// --- Check / uncheck ---------------------------------------------------------

// toggle builds the service's answer to a step toggle.
func toggle(habitID string, date time.Time, completed bool, checked ...string) types.HabitStepToggle {
	return types.HabitStepToggle{State: types.HabitStepCheckResponse{
		HabitID:        habitID,
		Date:           dayOf(date),
		CheckedStepIDs: append(types.StepIDs{}, checked...),
		IsCompleted:    completed,
	}}
}

func TestHabitSteps_PartialCheck_DoesNotComplete(t *testing.T) {
	rec := recordEvents(t)
	habitID, stepID := uuid.NewString(), uuid.NewString()
	var gotDate time.Time
	var gotChecked bool
	svc := &testutil.FakeHabitService{
		ToggleStepFunc: func(c *gin.Context, h, _ string, date time.Time, checked bool) (types.HabitStepToggle, error) {
			gotDate, gotChecked = date, checked
			return toggle(h, date, false, stepID), nil
		},
	}
	router := newHabitRouter(svc)

	w := testutil.Do(t, router, http.MethodPost, stepPath(habitID, stepID, "date=2026-11-02"), testUser, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
	var resp types.HabitStepCheckResponse
	testutil.DecodeJSON(t, w, &resp)
	if resp.IsCompleted || resp.Date != "2026-11-02" || len(resp.CheckedStepIDs) != 1 {
		t.Errorf("resp = %+v", resp)
	}
	if dayOf(gotDate) != "2026-11-02" || !gotChecked {
		t.Errorf("service got date=%s checked=%v, want 2026-11-02 true", dayOf(gotDate), gotChecked)
	}
	if n := rec.count(analytics.EventWorkItemCompleted); n != 0 {
		t.Errorf("partial check emitted %d work_item_completed events", n)
	}
}

func TestHabitSteps_LastCheck_EmitsCompletedOnlyWhenTheRowWasCreated(t *testing.T) {
	rec := recordEvents(t)
	habitID, stepID := uuid.NewString(), uuid.NewString()
	calls := 0
	svc := &testutil.FakeHabitService{
		ToggleStepFunc: func(c *gin.Context, h, _ string, date time.Time, _ bool) (types.HabitStepToggle, error) {
			calls++
			result := toggle(h, date, true, stepID)
			// Only the call that created the completion row reports it.
			// A repeat, or the loser of a race on the last step, sees a
			// completed habit but created nothing.
			if calls == 1 {
				result.CompletionCreated = &types.HabitCompletion{}
			}
			return result, nil
		},
	}
	router := newHabitRouter(svc)

	for i := 1; i <= 2; i++ {
		w := testutil.Do(t, router, http.MethodPost, stepPath(habitID, stepID, "date=2026-11-02"), testUser, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("call %d: status %d; body=%s", i, w.Code, w.Body.String())
		}
		var resp types.HabitStepCheckResponse
		testutil.DecodeJSON(t, w, &resp)
		if !resp.IsCompleted {
			t.Errorf("call %d: resp=%+v, want completed", i, resp)
		}
	}
	if n := rec.count(analytics.EventWorkItemCompleted); n != 1 {
		t.Errorf("work_item_completed emitted %d times over two checks, want 1", n)
	}
}

func TestHabitSteps_Uncheck_EmitsSkippedOnlyWhenTheRowWasRemoved(t *testing.T) {
	rec := recordEvents(t)
	calls := 0
	var gotChecked bool
	svc := &testutil.FakeHabitService{
		ToggleStepFunc: func(c *gin.Context, h, _ string, date time.Time, checked bool) (types.HabitStepToggle, error) {
			calls++
			gotChecked = checked
			result := toggle(h, date, false)
			// Two unchecks of a completed habit arriving together: only one
			// of them removes the completion row.
			result.CompletionRemoved = calls == 1
			return result, nil
		},
	}
	router := newHabitRouter(svc)

	for i := 1; i <= 2; i++ {
		w := testutil.Do(t, router, http.MethodDelete, stepPath(uuid.NewString(), uuid.NewString(), "date=2026-11-02"), testUser, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("call %d: status %d; body=%s", i, w.Code, w.Body.String())
		}
		var resp types.HabitStepCheckResponse
		testutil.DecodeJSON(t, w, &resp)
		if resp.IsCompleted {
			t.Errorf("call %d: resp=%+v, want not completed", i, resp)
		}
		if !strings.Contains(w.Body.String(), `"checked_step_ids":[]`) {
			t.Errorf("checked_step_ids must be [] not null: %s", w.Body.String())
		}
	}
	if gotChecked {
		t.Error("DELETE must ask the service to uncheck")
	}
	if n := rec.count(analytics.EventWorkItemSkipped); n != 1 {
		t.Errorf("work_item_skipped emitted %d times over two unchecks, want 1", n)
	}
}

func TestHabitSteps_Uncheck_NotCompleted_NoSkipped(t *testing.T) {
	rec := recordEvents(t)
	svc := &testutil.FakeHabitService{
		ToggleStepFunc: func(c *gin.Context, h, _ string, date time.Time, _ bool) (types.HabitStepToggle, error) {
			return toggle(h, date, false), nil
		},
	}
	router := newHabitRouter(svc)

	w := testutil.Do(t, router, http.MethodDelete, stepPath(uuid.NewString(), uuid.NewString(), ""), testUser, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
	if n := rec.count(analytics.EventWorkItemSkipped); n != 0 {
		t.Errorf("work_item_skipped emitted %d times, want 0", n)
	}
}

func TestHabitSteps_DefaultDate_IsUsersToday(t *testing.T) {
	// 23:30 UTC on Nov 2 is already Nov 3 in Auckland.
	testutil.FreezeTime(t, time.Date(2026, 11, 2, 23, 30, 0, 0, time.UTC))
	loc, err := time.LoadLocation("Pacific/Auckland")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	var got time.Time
	svc := &testutil.FakeHabitService{
		LocationFunc: func(c *gin.Context) *time.Location { return loc },
		ToggleStepFunc: func(c *gin.Context, h, _ string, date time.Time, _ bool) (types.HabitStepToggle, error) {
			got = date
			return toggle(h, date, false), nil
		},
	}
	router := newHabitRouter(svc)

	w := testutil.Do(t, router, http.MethodPost, stepPath(uuid.NewString(), uuid.NewString(), ""), testUser, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
	if dayOf(got) != "2026-11-03" {
		t.Errorf("default date = %s, want 2026-11-03 (user's today)", dayOf(got))
	}
}

func TestHabitSteps_CheckErrors(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		path   string
		status int
	}{
		{"habit not found", types.ErrHabitNotFound, stepPath(uuid.NewString(), uuid.NewString(), ""), http.StatusNotFound},
		{"step not found", types.ErrHabitStepNotFound, stepPath(uuid.NewString(), uuid.NewString(), ""), http.StatusNotFound},
		{"bad date", nil, stepPath(uuid.NewString(), uuid.NewString(), "date=11-02-2026"), http.StatusBadRequest},
		{"bad step uuid", nil, stepPath(uuid.NewString(), "not-a-uuid", ""), http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := recordEvents(t)
			svc := &testutil.FakeHabitService{}
			if tc.err != nil {
				err := tc.err
				svc.ToggleStepFunc = func(c *gin.Context, _, _ string, _ time.Time, _ bool) (types.HabitStepToggle, error) {
					return types.HabitStepToggle{}, err
				}
			}
			router := newHabitRouter(svc)
			for _, method := range []string{http.MethodPost, http.MethodDelete} {
				w := testutil.Do(t, router, method, tc.path, testUser, nil)
				if w.Code != tc.status {
					t.Errorf("%s: got %d, want %d; body=%s", method, w.Code, tc.status, w.Body.String())
				}
			}
			if n := rec.count(analytics.EventWorkItemCompleted) + rec.count(analytics.EventWorkItemSkipped); n != 0 {
				t.Errorf("a failed toggle emitted %d completion events", n)
			}
		})
	}
}

// --- Editing the step list keeps today's completion in step -------------------

func TestHabitSteps_Update_CompletesTodayWhenEditLeavesAllStepsChecked(t *testing.T) {
	// 23:30 UTC on Nov 2 is already Nov 3 in Auckland.
	testutil.FreezeTime(t, time.Date(2026, 11, 2, 23, 30, 0, 0, time.UTC))
	loc, err := time.LoadLocation("Pacific/Auckland")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	cases := []struct {
		name       string
		created    *types.HabitCompletion
		syncErr    error
		wantEvents int
	}{
		{"edit left every step checked", &types.HabitCompletion{}, nil, 1},
		{"nothing to complete", nil, nil, 0},
		// The edit is already saved by then, so it must still succeed.
		{"sync fails", nil, types.ErrHabitNotFound, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := recordEvents(t)
			var syncDate time.Time
			var order []string
			svc := &testutil.FakeHabitService{
				LocationFunc: func(c *gin.Context) *time.Location { return loc },
				GetFunc: func(c *gin.Context, habitID string) types.Habit {
					return types.Habit{HabitID: habitID, Title: "old"}
				},
				ReplaceStepsFunc: func(c *gin.Context, _ string, steps types.HabitSteps) (types.HabitSteps, error) {
					order = append(order, "steps")
					return steps, nil
				},
				UpdateFunc: func(c *gin.Context, _ string, h types.Habit) (types.Habit, error) {
					order = append(order, "update")
					return h, nil
				},
				CompleteIfAllStepsCheckedFunc: func(c *gin.Context, _ string, date time.Time) (*types.HabitCompletion, error) {
					order = append(order, "sync")
					syncDate = date
					return tc.created, tc.syncErr
				},
			}
			router := newHabitRouter(svc)

			steps := []types.HabitStepInput{{Title: "Only step left"}}
			w := testutil.Do(t, router, http.MethodPatch, "/api/v1/habits/"+uuid.NewString(), testUser, types.UpdateHabitRequest{Steps: &steps})
			if w.Code != http.StatusOK {
				t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
			}
			if strings.Join(order, ",") != "steps,update,sync" {
				t.Errorf("call order = %v, want steps, update, then sync", order)
			}
			if dayOf(syncDate) != "2026-11-03" {
				t.Errorf("sync date = %s, want 2026-11-03 (user's today)", dayOf(syncDate))
			}
			if n := rec.count(analytics.EventWorkItemCompleted); n != tc.wantEvents {
				t.Errorf("work_item_completed emitted %d times, want %d", n, tc.wantEvents)
			}
		})
	}
}

func TestHabitSteps_Update_WithoutSteps_DoesNotSyncCompletion(t *testing.T) {
	synced := false
	title := "new title"
	svc := &testutil.FakeHabitService{
		GetFunc: func(c *gin.Context, habitID string) types.Habit {
			return types.Habit{HabitID: habitID, Title: "old"}
		},
		UpdateFunc: func(c *gin.Context, _ string, h types.Habit) (types.Habit, error) { return h, nil },
		CompleteIfAllStepsCheckedFunc: func(c *gin.Context, _ string, _ time.Time) (*types.HabitCompletion, error) {
			synced = true
			return nil, nil
		},
	}
	router := newHabitRouter(svc)

	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/habits/"+uuid.NewString(), testUser, types.UpdateHabitRequest{Title: &title})
	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
	if synced {
		t.Error("an edit that does not touch steps must not touch completion")
	}
}

// --- Existing complete / uncomplete keep steps in sync ------------------------

func TestHabitSteps_CompleteEndpoint_ChecksAllSteps(t *testing.T) {
	var checkedAll time.Time
	svc := &testutil.FakeHabitService{
		CompleteFunc: func(c *gin.Context, _ string, _ time.Time, _ string) (*types.HabitCompletion, error) {
			return &types.HabitCompletion{}, nil
		},
		CheckAllStepsFunc: func(c *gin.Context, _ string, date time.Time) error {
			checkedAll = date
			return nil
		},
	}
	router := newHabitRouter(svc)

	target := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/habits/"+uuid.NewString()+"/complete", testUser,
		types.CompleteHabitRequest{Date: &target})
	if w.Code != http.StatusCreated {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
	if !checkedAll.Equal(target) {
		t.Errorf("CheckAllSteps date = %v, want %v", checkedAll, target)
	}
}

func TestHabitSteps_UncompleteEndpoint_ClearsAllChecks(t *testing.T) {
	var cleared time.Time
	svc := &testutil.FakeHabitService{
		UncompleteFunc: func(c *gin.Context, _ string, _ time.Time) (bool, error) { return true, nil },
		ClearStepChecksFunc: func(c *gin.Context, _ string, date time.Time) error {
			cleared = date
			return nil
		},
	}
	router := newHabitRouter(svc)

	w := testutil.Do(t, router, http.MethodDelete, "/api/v1/habits/"+uuid.NewString()+"/complete?date=2026-11-02", testUser, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
	if dayOf(cleared) != "2026-11-02" {
		t.Errorf("ClearStepChecks date = %s, want 2026-11-02", dayOf(cleared))
	}
}

func TestHabitSteps_UncompleteEndpoint_EmitsSkippedOnlyWhenARowWasRemoved(t *testing.T) {
	for _, tc := range []struct {
		name    string
		removed bool
		want    int
	}{
		{"completion removed", true, 1},
		// A second DELETE for the same day, or the loser of a race.
		{"nothing to remove", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := recordEvents(t)
			svc := &testutil.FakeHabitService{
				UncompleteFunc: func(c *gin.Context, _ string, _ time.Time) (bool, error) { return tc.removed, nil },
			}
			router := newHabitRouter(svc)

			w := testutil.Do(t, router, http.MethodDelete, "/api/v1/habits/"+uuid.NewString()+"/complete?date=2026-11-02", testUser, nil)
			if w.Code != http.StatusOK {
				t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
			}
			if n := rec.count(analytics.EventWorkItemSkipped); n != tc.want {
				t.Errorf("work_item_skipped emitted %d times, want %d", n, tc.want)
			}
		})
	}
}

// --- Responses ----------------------------------------------------------------

func TestHabitSteps_ForDate_NeverNullArrays(t *testing.T) {
	svc := &testutil.FakeHabitService{
		ForDateFunc: func(c *gin.Context, _ time.Time) ([]types.HabitWithStatus, error) {
			return []types.HabitWithStatus{{Habit: types.Habit{HabitID: uuid.NewString()}}}, nil
		},
	}
	router := newHabitRouter(svc)

	w := testutil.Do(t, router, http.MethodGet, "/api/v1/habits/date/2026-11-02", testUser, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d; body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"steps":[]`) || !strings.Contains(body, `"checked_step_ids":[]`) {
		t.Errorf("want empty arrays, got %s", body)
	}
}
