package handlers_test

// Handler-level coverage for the Pro trial gates (drserver#130): AI roadmaps
// need Pro to run, Anchors are Pro-only, import is Pro, and Anchor-side
// actions on a lapsed owner's roadmap get a 409 (not a paywall).

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"dr/server/database"
	"dr/server/internal/testutil"
	"dr/server/types"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const gateOtherUser = "22222222-2222-2222-2222-222222222222"

// gateMockDB installs a sqlmock DB as the database package global with
// gating on.
func gateMockDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	t.Setenv("PRO_GATING_ENABLED", "true")
	mockDB, mock := testutil.NewSqlmockDBRegex(t)
	t.Cleanup(database.SetDBForTest(mockDB))
	return mock
}

// gateExpectEntitlement stubs GetEntitlement for userID. Free users also get
// the whitelist email lookup (a non-whitelisted address).
func gateExpectEntitlement(mock sqlmock.Sqlmock, userID, plan string) {
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(userID, 1).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "plan", "ai_generations_used", "ai_generations_period_start"}).
			AddRow(userID, plan, 0, time.Now().UTC()))
	if plan != types.PlanPaid {
		mock.ExpectQuery(`SELECT "email" FROM "users" WHERE user_id = \$1`).
			WithArgs(userID).
			WillReturnRows(sqlmock.NewRows([]string{"email"}).AddRow("someone@example.com"))
	}
}

// gateExpectRoadmapByID stubs CheckRunAIRoadmapByID's roadmap lookup.
func gateExpectRoadmapByID(mock sqlmock.Sqlmock, roadmapID, roadmapType string, legacyFree, started bool) {
	var startDate any
	if started {
		startDate = time.Now().UTC()
	}
	mock.ExpectQuery(`SELECT roadmaps\.roadmap_id, roadmaps\.user_id, roadmaps\.type, roadmaps\.legacy_free, roadmaps\.start_date FROM "roadmaps" WHERE roadmaps\.roadmap_id = \$1 AND roadmaps\.user_id = \$2`).
		WithArgs(roadmapID, testUser, 1).
		WillReturnRows(sqlmock.NewRows([]string{"roadmap_id", "user_id", "type", "legacy_free", "start_date"}).
			AddRow(roadmapID, testUser, roadmapType, legacyFree, startDate))
}

func decodeLimit(t *testing.T, body []byte) types.PlanLimitError {
	t.Helper()
	var out types.PlanLimitError
	require.NoError(t, json.Unmarshal(body, &out))
	return out
}

// --- PUT /roadmaps/:id/start -------------------------------------------------

// expectFullRoadmap stubs GetRoadmapFull for a roadmap with no children.
func expectFullRoadmap(mock sqlmock.Sqlmock, roadmapID, roadmapType string, legacyFree bool) {
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(`SELECT \* FROM "roadmaps" WHERE user_id = \$1 AND roadmap_id = \$2`).
		WillReturnRows(sqlmock.NewRows([]string{"roadmap_id", "user_id", "type", "legacy_free"}).
			AddRow(roadmapID, testUser, roadmapType, legacyFree))
	mock.ExpectQuery(`SELECT \* FROM "phases" WHERE "phases"\."roadmap_id" = \$1`).
		WillReturnRows(sqlmock.NewRows([]string{"phase_id"}))
	mock.ExpectQuery(`SELECT \* FROM "milestones" WHERE "milestones"\."roadmap_id" = \$1`).
		WillReturnRows(sqlmock.NewRows([]string{"milestone_id"}))
}

// The main trigger: a free owner can't start an unstarted, non-legacy AI
// roadmap, and nothing gets scheduled (an UPDATE would be an unexpected query
// and turn the response into a 500).
func TestStartRoadmap_FreeOwner_AIRoadmap_402(t *testing.T) {
	mock := gateMockDB(t)
	roadmapID := uuid.NewString()
	expectFullRoadmap(mock, roadmapID, "ai_generated", false)
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	router := newTestRouter(&testutil.FakeRoadmapService{})
	w := testutil.Do(t, router, http.MethodPut, "/api/v1/roadmaps/"+roadmapID+"/start", testUser, nil)

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	got := decodeLimit(t, w.Body.Bytes())
	assert.Equal(t, "plan_limit", got.Code)
	assert.Equal(t, "ai_roadmaps", got.Feature)
	assert.Equal(t, 0, got.Limit)
	assert.Equal(t, 0, got.Current)
	assert.Equal(t, "Start your AI roadmap with Pro. Try it free for 14 days.", got.Message)
}

// --- Restart / Resume ---------------------------------------------------------

func TestRestartRoadmap_FreeOwner_AIRoadmap_402(t *testing.T) {
	mock := gateMockDB(t)
	roadmapID := uuid.NewString()
	gateExpectRoadmapByID(mock, roadmapID, "ai_generated", false, true)
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	called := false
	router := newTestRouter(&testutil.FakeRoadmapService{
		RestartFunc: func(*gin.Context, string) (types.Roadmap, error) {
			called = true
			return types.Roadmap{}, nil
		},
	})
	w := testutil.Do(t, router, http.MethodPut, "/api/v1/roadmaps/"+roadmapID+"/restart", testUser, nil)

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	assert.Equal(t, "ai_roadmaps", decodeLimit(t, w.Body.Bytes()).Feature)
	assert.False(t, called)
}

func TestResumeRoadmap_PaidOwner_AIRoadmap_Allowed(t *testing.T) {
	mock := gateMockDB(t)
	roadmapID := uuid.NewString()
	gateExpectRoadmapByID(mock, roadmapID, "ai_generated", false, true)
	gateExpectEntitlement(mock, testUser, types.PlanPaid)

	called := false
	router := newTestRouter(&testutil.FakeRoadmapService{
		ResumeFunc: func(*gin.Context, string) (types.Roadmap, error) {
			called = true
			return types.Roadmap{RoadmapID: roadmapID}, nil
		},
	})
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/roadmaps/"+roadmapID+"/resume", testUser, nil)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, called)
}

// Legacy roadmaps finish under the old rules: no entitlement lookup at all.
func TestResumeRoadmap_FreeOwner_LegacyAIRoadmap_Allowed(t *testing.T) {
	mock := gateMockDB(t)
	roadmapID := uuid.NewString()
	gateExpectRoadmapByID(mock, roadmapID, "ai_generated", true, true)

	router := newTestRouter(&testutil.FakeRoadmapService{
		ResumeFunc: func(*gin.Context, string) (types.Roadmap, error) {
			return types.Roadmap{RoadmapID: roadmapID}, nil
		},
	})
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/roadmaps/"+roadmapID+"/resume", testUser, nil)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// --- Restore -----------------------------------------------------------------

// Restoring an archived AI roadmap skips the self-built cap; running it is
// gated separately.
func TestRestoreRoadmap_AIRoadmap_SkipsSelfBuiltCap(t *testing.T) {
	mock := gateMockDB(t)
	roadmapID := uuid.NewString()
	mock.ExpectQuery(`SELECT roadmap_id, type FROM "roadmaps" WHERE roadmap_id = \$1 AND user_id = \$2`).
		WithArgs(roadmapID, testUser, 1).
		WillReturnRows(sqlmock.NewRows([]string{"roadmap_id", "type"}).AddRow(roadmapID, "ai_generated"))

	called := false
	router := newTestRouter(&testutil.FakeRoadmapService{
		RestoreFunc: func(*gin.Context, string, bool) (types.Roadmap, error) {
			called = true
			return types.Roadmap{RoadmapID: roadmapID}, nil
		},
	})
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/roadmaps/"+roadmapID+"/restore", testUser, nil)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, called)
}

// --- Create roadmap ------------------------------------------------------------

// Saving an AI roadmap doesn't go through the self-built cap (no plan
// queries at all): it's gated when started instead.
func TestCreateRoadmap_AIRoadmap_SkipsSelfBuiltCap(t *testing.T) {
	gateMockDB(t)

	called := false
	router := newTestRouter(&testutil.FakeRoadmapService{
		CreateFunc: func(_ *gin.Context, r types.Roadmap) (types.Roadmap, error) {
			called = true
			return r, nil
		},
	})
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/roadmaps", testUser,
		types.Roadmap{Goal: "Learn Go", Type: "ai_generated"})

	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	assert.True(t, called)
}

// --- Tasks / steps -----------------------------------------------------------

func gateExpectTaskRoadmap(mock sqlmock.Sqlmock, taskID string, row *sqlmock.Rows) {
	mock.ExpectQuery(`FROM "roadmaps" JOIN milestones ON milestones\.roadmap_id = roadmaps\.roadmap_id JOIN tasks ON tasks\.milestone_id = milestones\.milestone_id WHERE tasks\.task_id = \$1 AND roadmaps\.user_id = \$2`).
		WithArgs(taskID, testUser, 1).
		WillReturnRows(row)
}

func gateRoadmapRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"roadmap_id", "user_id", "type", "legacy_free", "start_date"})
}

func TestUpdateTask_FreeOwner_AIRoadmapTask_402(t *testing.T) {
	mock := gateMockDB(t)
	taskID := uuid.NewString()
	gateExpectTaskRoadmap(mock, taskID, gateRoadmapRows().
		AddRow(uuid.NewString(), testUser, "ai_generated", false, time.Now()))
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	called := false
	router := newTaskRouter(&testutil.FakeTaskService{
		UpdateFunc: func(*gin.Context, string, types.Task) types.Task {
			called = true
			return types.Task{}
		},
	})
	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/tasks/"+taskID, testUser, types.Task{Completed: true})

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	assert.Equal(t, "ai_roadmaps", decodeLimit(t, w.Body.Bytes()).Feature)
	assert.False(t, called)
}

// Standalone (and habit) tasks have no milestone, so the join finds no
// roadmap and the task is never gated.
func TestDeleteTask_StandaloneTask_NotGated(t *testing.T) {
	mock := gateMockDB(t)
	taskID := uuid.NewString()
	gateExpectTaskRoadmap(mock, taskID, gateRoadmapRows())

	called := false
	router := newTaskRouter(&testutil.FakeTaskService{
		DeleteFunc: func(*gin.Context, string) error {
			called = true
			return nil
		},
	})
	w := testutil.Do(t, router, http.MethodDelete, "/api/v1/tasks/"+taskID, testUser, nil)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, called)
}

func TestCompleteAllSteps_SelfBuiltRoadmapTask_NotGated(t *testing.T) {
	mock := gateMockDB(t)
	taskID := uuid.NewString()
	gateExpectTaskRoadmap(mock, taskID, gateRoadmapRows().
		AddRow(uuid.NewString(), testUser, "custom_made", false, time.Now()))

	called := false
	router := newTaskRouter(&testutil.FakeTaskService{
		CompleteAllStepsFunc: func(*gin.Context, string) (int64, error) {
			called = true
			return 0, nil
		},
	})
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/tasks/"+taskID+"/steps/complete-all", testUser, nil)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, called)
}

// --- Anchors -----------------------------------------------------------------

func TestCreateAnchorRequest_FreeOwner_402RoadmapAnchors(t *testing.T) {
	mock := gateMockDB(t)
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	router := newTestRouter(&testutil.FakeRoadmapService{})
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/roadmaps/"+uuid.NewString()+"/anchor-request", testUser,
		map[string]string{"anchor_id": gateOtherUser})

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	got := decodeLimit(t, w.Body.Bytes())
	assert.Equal(t, "roadmap_anchors", got.Feature)
	assert.Equal(t, 0, got.Limit)
	assert.Equal(t, 0, got.Current)
}

// The request was sent during the owner's trial, which has since ended. The
// Anchor (the caller) gets a 409 owner_not_pro - never a 402 paywall - and
// the request stays pending (no UPDATE runs).
func TestAcceptAnchorRequest_LapsedOwner_409(t *testing.T) {
	mock := gateMockDB(t)
	requestID := uuid.NewString()
	roadmapID := uuid.NewString()
	mock.ExpectQuery(`SELECT \* FROM "anchor_requests" WHERE request_id = \$1`).
		WithArgs(requestID, 1).
		WillReturnRows(sqlmock.NewRows([]string{"request_id", "roadmap_id", "anchor_id", "requester_id", "status", "target_type"}).
			AddRow(requestID, roadmapID, testUser, gateOtherUser, "pending", "roadmap"))
	mock.ExpectQuery(`SELECT roadmap_id, user_id, legacy_free FROM "roadmaps" WHERE roadmap_id = \$1`).
		WithArgs(roadmapID, 1).
		WillReturnRows(sqlmock.NewRows([]string{"roadmap_id", "user_id", "legacy_free"}).
			AddRow(roadmapID, gateOtherUser, false))
	gateExpectEntitlement(mock, gateOtherUser, types.PlanFree)

	router := newTestRouter(&testutil.FakeRoadmapService{})
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/anchor-requests/"+requestID+"/accept", testUser, nil)

	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "owner_not_pro", body["code"])
	assert.Equal(t, "This roadmap's owner needs Pro to add an Anchor.", body["message"])
}

// --- Import ------------------------------------------------------------------

// Import is Pro: a free user gets 402 plan_import before CheckAIGeneration,
// and no background job is created (the INSERT would be an unexpected query).
func TestImportPlan_FreeUser_402PlanImport_NoJob(t *testing.T) {
	t.Setenv("PRO_GATING_ENABLED", "true")
	router, mock := newImportRouter(t)
	gateExpectEntitlement(mock, importUserID, types.PlanFree)

	w := postPlanImport(t, router, []byte("%PDF-1.7 stub"), "")

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	got := decodeLimit(t, w.Body.Bytes())
	assert.Equal(t, "plan_import", got.Feature)
	assert.Equal(t, "Importing an existing plan is a Pro feature. Try it free for 14 days.", got.Message)
}

// --- Side doors: endpoints that can run an AI roadmap without PUT /start -------

func gateExpectRoadmapForUpdate(mock sqlmock.Sqlmock, roadmapID, roadmapType string, startDate any, completed bool) {
	mock.ExpectQuery(`SELECT roadmaps\.roadmap_id, roadmaps\.user_id, roadmaps\.type, roadmaps\.legacy_free, roadmaps\.start_date, roadmaps\.completed FROM "roadmaps" WHERE roadmaps\.roadmap_id = \$1 AND roadmaps\.user_id = \$2`).
		WithArgs(roadmapID, testUser, 1).
		WillReturnRows(sqlmock.NewRows([]string{"roadmap_id", "user_id", "type", "legacy_free", "start_date", "completed"}).
			AddRow(roadmapID, testUser, roadmapType, false, startDate, completed))
}

func gateExpectMilestoneRoadmap(mock sqlmock.Sqlmock, milestoneID string, row *sqlmock.Rows) {
	mock.ExpectQuery(`FROM "roadmaps" JOIN milestones ON milestones\.roadmap_id = roadmaps\.roadmap_id WHERE milestones\.milestone_id = \$1 AND roadmaps\.user_id = \$2`).
		WithArgs(milestoneID, testUser, 1).
		WillReturnRows(row)
}

// The generic update writes start_date from the body, so it must not start an
// AI roadmap for a free owner any more than PUT /start does.
func TestUpdateRoadmap_FreeOwner_StartDateOnAIRoadmap_402(t *testing.T) {
	mock := gateMockDB(t)
	roadmapID := uuid.NewString()
	gateExpectRoadmapForUpdate(mock, roadmapID, "ai_generated", nil, false)
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	called := false
	router := newTestRouter(&testutil.FakeRoadmapService{
		UpdateFunc: func(*gin.Context, string, types.Roadmap) types.Roadmap {
			called = true
			return types.Roadmap{}
		},
	})
	start := time.Now().UTC()
	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/roadmaps/"+roadmapID, testUser,
		types.Roadmap{StartDate: &start})

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	assert.Equal(t, "ai_roadmaps", decodeLimit(t, w.Body.Bytes()).Feature)
	assert.False(t, called)
}

func TestUpdateRoadmap_FreeOwner_CompletedOnAIRoadmap_402(t *testing.T) {
	mock := gateMockDB(t)
	roadmapID := uuid.NewString()
	gateExpectRoadmapForUpdate(mock, roadmapID, "ai_generated", time.Now().UTC(), false)
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	called := false
	router := newTestRouter(&testutil.FakeRoadmapService{
		UpdateFunc: func(*gin.Context, string, types.Roadmap) types.Roadmap {
			called = true
			return types.Roadmap{}
		},
	})
	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/roadmaps/"+roadmapID, testUser,
		map[string]any{"completed": true})

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	assert.Equal(t, "ai_roadmaps", decodeLimit(t, w.Body.Bytes()).Feature)
	assert.False(t, called)
}

// What the app's edit form sends (goal, description, days) is never gated and
// costs no plan queries: any query here would be unexpected.
func TestUpdateRoadmap_PlainEdit_NotGated(t *testing.T) {
	gateMockDB(t)
	roadmapID := uuid.NewString()

	called := false
	router := newTestRouter(&testutil.FakeRoadmapService{
		UpdateFunc: func(_ *gin.Context, id string, _ types.Roadmap) types.Roadmap {
			called = true
			return types.Roadmap{RoadmapID: id}
		},
	})
	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/roadmaps/"+roadmapID, testUser,
		map[string]any{"goal": "Run a marathon", "description": "Sub 4h", "days": 120})

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.True(t, called)
}

// Saving an AI roadmap that is already started would skip PUT /start.
func TestCreateRoadmap_FreeUser_StartedAIRoadmap_402(t *testing.T) {
	mock := gateMockDB(t)
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	called := false
	router := newTestRouter(&testutil.FakeRoadmapService{
		CreateFunc: func(_ *gin.Context, r types.Roadmap) (types.Roadmap, error) {
			called = true
			return r, nil
		},
	})
	start := time.Now().UTC()
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/roadmaps", testUser,
		types.Roadmap{Goal: "Learn Go", Type: "ai_generated", StartDate: &start, LegacyFree: true})

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	assert.Equal(t, "ai_roadmaps", decodeLimit(t, w.Body.Bytes()).Feature)
	assert.False(t, called)
}

func TestShiftDates_FreeOwner_StartedAIRoadmap_402(t *testing.T) {
	mock := gateMockDB(t)
	roadmapID := uuid.NewString()
	gateExpectRoadmapByID(mock, roadmapID, "ai_generated", false, true)
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	called := false
	router := newTestRouter(&testutil.FakeRoadmapService{
		ShiftDatesFunc: func(*gin.Context, string, int) (types.Roadmap, error) {
			called = true
			return types.Roadmap{}, nil
		},
	})
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/roadmaps/"+roadmapID+"/shift", testUser,
		types.ShiftDatesRequest{Days: 2})

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	assert.Equal(t, "ai_roadmaps", decodeLimit(t, w.Body.Bytes()).Feature)
	assert.False(t, called)
}

// Realign has no service seam: a write would be an unexpected query and turn
// the response into something other than the 402.
func TestRealignDates_FreeOwner_StartedAIRoadmap_402(t *testing.T) {
	mock := gateMockDB(t)
	roadmapID := uuid.NewString()
	gateExpectRoadmapByID(mock, roadmapID, "ai_generated", false, true)
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	router := newTestRouter(&testutil.FakeRoadmapService{})
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/roadmaps/"+roadmapID+"/realign", testUser, nil)

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	assert.Equal(t, "ai_roadmaps", decodeLimit(t, w.Body.Bytes()).Feature)
}

func TestUpdateMilestone_FreeOwner_StartedAIRoadmap_402(t *testing.T) {
	mock := gateMockDB(t)
	milestoneID := uuid.NewString()
	gateExpectMilestoneRoadmap(mock, milestoneID, gateRoadmapRows().
		AddRow(uuid.NewString(), testUser, "ai_generated", false, time.Now()))
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	router := newTestRouter(&testutil.FakeRoadmapService{})
	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/milestones/"+milestoneID, testUser,
		map[string]any{"sub_goal": "Renamed"})

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	assert.Equal(t, "ai_roadmaps", decodeLimit(t, w.Body.Bytes()).Feature)
}

// Marking a milestone reached is progress, so it needs Pro even while the AI
// roadmap is still an unstarted preview.
func TestUpdateMilestone_FreeOwner_ReachedOnUnstartedAIRoadmap_402(t *testing.T) {
	mock := gateMockDB(t)
	milestoneID := uuid.NewString()
	gateExpectMilestoneRoadmap(mock, milestoneID, gateRoadmapRows().
		AddRow(uuid.NewString(), testUser, "ai_generated", false, nil))
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	router := newTestRouter(&testutil.FakeRoadmapService{})
	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/milestones/"+milestoneID, testUser,
		map[string]any{"reached": true})

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	assert.Equal(t, "ai_roadmaps", decodeLimit(t, w.Body.Bytes()).Feature)
}

// Renaming a milestone of an unstarted preview stays free: no entitlement
// lookup, and the handler goes on to its own milestone lookup (stubbed empty
// here, hence the 404).
func TestUpdateMilestone_FreeOwner_UnstartedPreviewEdit_NotGated(t *testing.T) {
	mock := gateMockDB(t)
	milestoneID := uuid.NewString()
	gateExpectMilestoneRoadmap(mock, milestoneID, gateRoadmapRows().
		AddRow(uuid.NewString(), testUser, "ai_generated", false, nil))
	mock.ExpectQuery(`SELECT \* FROM "milestones" WHERE user_id = \$1 AND milestone_id = \$2`).
		WillReturnRows(sqlmock.NewRows([]string{"milestone_id"}))

	router := newTestRouter(&testutil.FakeRoadmapService{})
	w := testutil.Do(t, router, http.MethodPatch, "/api/v1/milestones/"+milestoneID, testUser,
		map[string]any{"sub_goal": "Renamed"})

	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
}

func TestDeleteMilestone_FreeOwner_StartedAIRoadmap_402(t *testing.T) {
	mock := gateMockDB(t)
	milestoneID := uuid.NewString()
	gateExpectMilestoneRoadmap(mock, milestoneID, gateRoadmapRows().
		AddRow(uuid.NewString(), testUser, "ai_generated", false, time.Now()))
	gateExpectEntitlement(mock, testUser, types.PlanFree)

	router := newTestRouter(&testutil.FakeRoadmapService{})
	w := testutil.Do(t, router, http.MethodDelete, "/api/v1/milestones/"+milestoneID, testUser, nil)

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	assert.Equal(t, "ai_roadmaps", decodeLimit(t, w.Body.Bytes()).Feature)
}

// --- Copy a shared roadmap -----------------------------------------------------

// A copy is a new roadmap: a free user already at the self-built cap gets the
// same 402 as POST /roadmaps, and nothing is copied (the share-token load
// would be an unexpected query).
func TestCopySharedRoadmap_FreeUser_SelfBuiltAtCap_402(t *testing.T) {
	mock := gateMockDB(t)
	mock.ExpectQuery(`SELECT roadmap_id, type FROM "roadmaps" WHERE share_token = \$1`).
		WithArgs("tok-abc", 1).
		WillReturnRows(sqlmock.NewRows([]string{"roadmap_id", "type"}).AddRow(uuid.NewString(), "custom_made"))
	gateExpectEntitlement(mock, testUser, types.PlanFree)
	mock.ExpectQuery(`SELECT count\(\*\) FROM "roadmaps" WHERE user_id = \$1 AND archived = \$2 AND type = \$3`).
		WithArgs(testUser, false, "custom_made").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`SELECT count\(\*\) FROM "habits" WHERE user_id = \$1 AND archived = \$2`).
		WithArgs(testUser, false).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	router := newTestRouter(&testutil.FakeRoadmapService{})
	w := testutil.Do(t, router, http.MethodPost, "/api/v1/roadmaps/shared/tok-abc/copy", testUser, nil)

	require.Equal(t, http.StatusPaymentRequired, w.Code, w.Body.String())
	got := decodeLimit(t, w.Body.Bytes())
	assert.Equal(t, "active_roadmaps", got.Feature)
	assert.Equal(t, 1, got.Limit)
	assert.Equal(t, 1, got.Current)
}
