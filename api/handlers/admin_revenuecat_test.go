package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"dr/server/webhooks/revenuecat"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	replayEventID = "2DFE268F-5615-4C4A-8957-83BD7E1DB86C"
	replayUserID  = "8400d569-9bfd-4cc0-a13e-f81b96edddd5"
)

func replayRouter(db *gorm.DB) *gin.Engine {
	r := gin.New()
	h := NewAdminHandler(db)
	r.POST("/admin/revenuecat/events/:eventid/replay", h.ReplayRevenueCatEvent)
	return r
}

func postReplay(t *testing.T, db *gorm.DB, eventID string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/revenuecat/events/"+eventID+"/replay", nil)
	w := httptest.NewRecorder()
	replayRouter(db).ServeHTTP(w, req)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w, body
}

func replayPayload(t *testing.T, entitlementIDs []string, tsMs int64) string {
	t.Helper()
	buf, err := json.Marshal(map[string]any{
		"api_version": "1.0",
		"event": map[string]any{
			"id":                 replayEventID,
			"type":               "INITIAL_PURCHASE",
			"app_user_id":        replayUserID,
			"store":              "APP_STORE",
			"environment":        "SANDBOX",
			"product_id":         "com.deadreckoner.pro.monthly",
			"period_type":        "TRIAL",
			"event_timestamp_ms": tsMs,
			"purchased_at_ms":    tsMs,
			"expiration_at_ms":   time.UnixMilli(tsMs).Add(7 * 24 * time.Hour).UnixMilli(),
			"entitlement_ids":    entitlementIDs,
		},
	})
	require.NoError(t, err)
	return string(buf)
}

func expectEventRow(mock sqlmock.Sqlmock, status string, userID any, payload string, tsMs int64) {
	mock.ExpectQuery(`SELECT \* FROM "entitlement_events" WHERE event_id = \$1`).
		WithArgs(replayEventID, 1).
		WillReturnRows(sqlmock.NewRows([]string{
			"event_id", "user_id", "provider", "store", "event_type", "product_id",
			"event_timestamp_ms", "received_at", "payload", "apply_status", "apply_error",
		}).AddRow(
			replayEventID, userID, "revenuecat", "APP_STORE", "INITIAL_PURCHASE",
			"com.deadreckoner.pro.monthly", tsMs, time.UnixMilli(tsMs), payload, status, nil,
		))
}

func TestReplayRevenueCatEvent_NotFound(t *testing.T) {
	db, mock := newRCDB(t)
	mock.ExpectQuery(`SELECT \* FROM "entitlement_events" WHERE event_id = \$1`).
		WithArgs("missing", 1).
		WillReturnError(gorm.ErrRecordNotFound)

	w, _ := postReplay(t, db, "missing")
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestReplayRevenueCatEvent_AlreadyApplied_Conflict(t *testing.T) {
	db, mock := newRCDB(t)
	ts := time.Now().Add(-24 * time.Hour).UnixMilli()
	expectEventRow(mock, revenuecat.ApplyStatusApplied, replayUserID,
		replayPayload(t, []string{"Dead Reckoner Pro"}, ts), ts)

	w, body := postReplay(t, db, replayEventID)
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Equal(t, revenuecat.ApplyStatusApplied, body["apply_status"])
}

func TestReplayRevenueCatEvent_StillUnrecognised_Conflict(t *testing.T) {
	t.Setenv(revenuecat.ProEntitlementEnvVar, "")
	db, mock := newRCDB(t)
	ts := time.Now().Add(-24 * time.Hour).UnixMilli()
	expectEventRow(mock, revenuecat.ApplyStatusNoopUnknown, replayUserID,
		replayPayload(t, []string{"Something Else"}, ts), ts)

	w, _ := postReplay(t, db, replayEventID)
	assert.Equal(t, http.StatusConflict, w.Code)
}

func TestReplayRevenueCatEvent_NewerEventApplied_Conflict(t *testing.T) {
	t.Setenv(revenuecat.ProEntitlementEnvVar, "")
	db, mock := newRCDB(t)
	ts := time.Now().Add(-24 * time.Hour).UnixMilli()
	expectEventRow(mock, revenuecat.ApplyStatusNoopUnknown, replayUserID,
		replayPayload(t, []string{"Dead Reckoner Pro"}, ts), ts)
	mock.ExpectQuery(`SELECT count\(\*\) FROM "entitlement_events" WHERE user_id = \$1 AND event_timestamp_ms > \$2 AND apply_status = \$3`).
		WithArgs(replayUserID, ts, "applied").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))

	w, _ := postReplay(t, db, replayEventID)
	assert.Equal(t, http.StatusConflict, w.Code)
}

func TestReplayRevenueCatEvent_AppliesDroppedTrial(t *testing.T) {
	t.Setenv(revenuecat.ProEntitlementEnvVar, "")
	db, mock := newRCDB(t)
	ts := time.Now().Add(-24 * time.Hour).UnixMilli()
	expectEventRow(mock, revenuecat.ApplyStatusNoopUnknown, replayUserID,
		replayPayload(t, []string{"Dead Reckoner Pro"}, ts), ts)
	mock.ExpectQuery(`SELECT count\(\*\) FROM "entitlement_events" WHERE user_id = \$1`).
		WithArgs(replayUserID, ts, "applied").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	mock.ExpectBegin()
	// Entitlement row was touched after the event (e.g. AI usage); replay
	// must still apply.
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(replayUserID, 1).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "plan", "source", "updated_at"}).
			AddRow(replayUserID, "free", "default", time.Now()))
	mock.ExpectExec(`UPDATE "entitlements" SET .*"plan"=.*"status"=`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE "entitlement_events" SET "apply_error"=\$1,"apply_status"=\$2 WHERE event_id = \$3`).
		WithArgs(nil, revenuecat.ApplyStatusApplied, replayEventID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	w, body := postReplay(t, db, replayEventID)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
	data, _ := body["data"].(map[string]any)
	if data == nil {
		data = body
	}
	assert.Equal(t, revenuecat.ApplyStatusApplied, data["apply_status"])
	assert.Equal(t, revenuecat.ApplyStatusNoopUnknown, data["previous_status"])
}
