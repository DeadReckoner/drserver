//go:build integration

package integration

// Real-Postgres coverage for replaying RevenueCat events that were dropped as
// noop_unknown because the entitlement identifier wasn't recognised
// (drserver#139).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"dr/server/api/handlers"
	"dr/server/database"
	"dr/server/types"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func insertDroppedRCEvent(t *testing.T, userID string, ts time.Time) string {
	t.Helper()
	eventID := uuid.NewString()
	payload, err := json.Marshal(map[string]any{
		"api_version": "1.0",
		"event": map[string]any{
			"id":                 eventID,
			"type":               "INITIAL_PURCHASE",
			"app_user_id":        userID,
			"store":              "APP_STORE",
			"environment":        "SANDBOX",
			"product_id":         "com.deadreckoner.pro.monthly",
			"period_type":        "TRIAL",
			"event_timestamp_ms": ts.UnixMilli(),
			"purchased_at_ms":    ts.UnixMilli(),
			"expiration_at_ms":   ts.Add(7 * 24 * time.Hour).UnixMilli(),
			"entitlement_ids":    []string{"Dead Reckoner Pro"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.InsertEntitlementEvent(testDB, &types.EntitlementEvent{
		EventID:          eventID,
		UserID:           &userID,
		Provider:         "revenuecat",
		Store:            "APP_STORE",
		EventType:        "INITIAL_PURCHASE",
		ProductID:        "com.deadreckoner.pro.monthly",
		EventTimestampMs: ts.UnixMilli(),
		Payload:          types.JSONRaw(payload),
		ApplyStatus:      "noop_unknown",
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	return eventID
}

func postReplay(t *testing.T, eventID string) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/admin/revenuecat/events/:eventid/replay", handlers.NewAdminHandler(testDB).ReplayRevenueCatEvent)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/admin/revenuecat/events/"+eventID+"/replay", nil))
	return w.Code
}

func TestRevenueCatReplay_UnlocksDroppedTrial(t *testing.T) {
	t.Setenv("REVENUECAT_PRO_ENTITLEMENT_ID", "")
	userID := gatingUser(t, "rc-replay-"+uuid.NewString()[:8]+"@example.com")
	eventID := insertDroppedRCEvent(t, userID, time.Now().Add(-24*time.Hour))
	// Touch the entitlement after the event, like AI usage would; replay
	// must not treat the event as stale because of it.
	mustExec(t, `UPDATE entitlements SET ai_generations_used = 1 WHERE user_id = ?`, userID)

	if code := postReplay(t, eventID); code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200", code)
	}

	var ent types.Entitlement
	if err := testDB.Where("user_id = ?", userID).First(&ent).Error; err != nil {
		t.Fatal(err)
	}
	if ent.Plan != types.PlanPaid || ent.Status == nil || *ent.Status != "trialing" {
		t.Fatalf("entitlement = plan %q status %v; want paid/trialing", ent.Plan, ent.Status)
	}
	row, err := database.GetEntitlementEvent(testDB, eventID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ApplyStatus != "applied" {
		t.Fatalf("event apply_status = %q, want applied", row.ApplyStatus)
	}

	// A second replay is refused: the event is no longer noop_unknown.
	if code := postReplay(t, eventID); code != http.StatusConflict {
		t.Fatalf("second replay status = %d, want 409", code)
	}
}

func TestRevenueCatReplay_RefusedWhenNewerEventApplied(t *testing.T) {
	t.Setenv("REVENUECAT_PRO_ENTITLEMENT_ID", "")
	userID := gatingUser(t, "rc-replay-"+uuid.NewString()[:8]+"@example.com")
	ts := time.Now().Add(-24 * time.Hour)
	eventID := insertDroppedRCEvent(t, userID, ts)
	if err := database.InsertEntitlementEvent(testDB, &types.EntitlementEvent{
		EventID:          uuid.NewString(),
		UserID:           &userID,
		Provider:         "revenuecat",
		EventType:        "EXPIRATION",
		EventTimestampMs: ts.Add(time.Hour).UnixMilli(),
		Payload:          types.JSONRaw(`{}`),
		ApplyStatus:      "applied",
	}); err != nil {
		t.Fatal(err)
	}

	if code := postReplay(t, eventID); code != http.StatusConflict {
		t.Fatalf("replay status = %d, want 409", code)
	}
}
