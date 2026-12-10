package handlers

// milestone_rated emission from AgentGenerateNextMilestoneAsync. White-box so
// the spawned generation job can be replaced with a no-op: left running, it
// would hit the package-global DB after the test returns and race with (or
// consume expectations of) whichever test runs next.
//
// Package-level identifiers carry the hfinRate prefix to avoid collisions.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"dr/server/agent"
	"dr/server/analytics"
	"dr/server/types"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	hfinRateUserID      = "48484848-5959-6060-7171-828282828282"
	hfinRateMilestoneID = "58585858-6969-7070-8181-929292929292"
	hfinRateRoadmapID   = "68686868-7979-8080-9191-030303030303"
)

func hfinRateRouter(t *testing.T) *gin.Engine {
	t.Helper()
	t.Setenv("PRO_GATING_ENABLED", "false")
	gin.SetMode(gin.TestMode)
	orig := runNextMilestoneGeneration
	runNextMilestoneGeneration = func(context.Context, agent.Provider, string, string, string, types.GenerateNextMilestoneRequest) {}
	t.Cleanup(func() { runNextMilestoneGeneration = orig })
	h := &AgentHandler{provider: &hfinAgFakeProvider{}}
	r := gin.New()
	r.POST("/next/:milestoneid", func(c *gin.Context) {
		c.Set("user_id", hfinRateUserID)
		c.Next()
	}, h.AgentGenerateNextMilestoneAsync)
	return r
}

func hfinRatePost(t *testing.T, r *gin.Engine, review map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	buf, err := json.Marshal(map[string]any{"goalName": "Run a marathon", "review": review})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/next/"+hfinRateMilestoneID, bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// hfinRateExpectAccepted stubs the milestone lookup and the job insert.
func hfinRateExpectAccepted(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`SELECT \* FROM "milestones" WHERE user_id = \$1 AND milestone_id = \$2`).
		WithArgs(hfinRateUserID, hfinRateMilestoneID, 1).
		WillReturnRows(sqlmock.NewRows([]string{"milestone_id", "roadmap_id", "user_id", "sub_goal"}).
			AddRow(hfinRateMilestoneID, hfinRateRoadmapID, hfinRateUserID, "Ship v1"))
	mock.ExpectQuery(`SELECT \* FROM "tasks" WHERE "tasks"\."milestone_id" = \$1 ORDER BY day ASC`).
		WithArgs(hfinRateMilestoneID).
		WillReturnRows(sqlmock.NewRows([]string{"task_id"}))
	mock.ExpectBegin()
	mock.ExpectQuery(`INSERT INTO "background_jobs"`).
		WillReturnRows(sqlmock.NewRows([]string{"created_at", "updated_at"}).AddRow(time.Now(), time.Now()))
	mock.ExpectCommit()
}

func hfinRateEvents(rec *analyticsRecorder) []analytics.Event {
	var out []analytics.Event
	for _, e := range rec.all() {
		if e.EventName == analytics.EventMilestoneRated {
			out = append(out, e)
		}
	}
	return out
}

func TestNextMilestoneAsync_WithRating_EmitsMilestoneRated(t *testing.T) {
	mock := hfinAgDB(t)
	rec := newAnalyticsRecorder()
	t.Cleanup(analytics.SetSink(rec))
	r := hfinRateRouter(t)

	hfinRateExpectAccepted(mock)

	w := hfinRatePost(t, r, map[string]any{"whatWorked": "pace", "rating": 8})
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())

	var body map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))

	events := hfinRateEvents(rec)
	require.Len(t, events, 1)
	props := events[0].Properties
	assert.Equal(t, hfinRateMilestoneID, props["milestone_id"])
	assert.Equal(t, hfinRateRoadmapID, props["roadmap_id"])
	assert.Equal(t, body["job_id"], props["job_id"])
	assert.Equal(t, 8, props["rating"])
}

func TestNextMilestoneAsync_WithoutRating_EmitsNothing(t *testing.T) {
	mock := hfinAgDB(t)
	rec := newAnalyticsRecorder()
	t.Cleanup(analytics.SetSink(rec))
	r := hfinRateRouter(t)

	hfinRateExpectAccepted(mock)

	w := hfinRatePost(t, r, map[string]any{"whatWorked": "pace"})
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	assert.Empty(t, hfinRateEvents(rec))
}

func TestNextMilestoneAsync_RatingOutOfRange_400(t *testing.T) {
	for _, rating := range []int{0, 11, -3} {
		hfinAgDB(t) // no expectations: binding fails before any query
		rec := newAnalyticsRecorder()
		t.Cleanup(analytics.SetSink(rec))
		r := hfinRateRouter(t)

		w := hfinRatePost(t, r, map[string]any{"rating": rating})
		assert.Equal(t, http.StatusBadRequest, w.Code, "rating %d: %s", rating, w.Body.String())
		assert.Empty(t, hfinRateEvents(rec), "rating %d must not be emitted", rating)
	}
}
