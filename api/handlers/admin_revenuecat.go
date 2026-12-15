package handlers

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"dr/server/api/utils"
	"dr/server/database"
	"dr/server/log"
	"dr/server/webhooks/revenuecat"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// ReplayRevenueCatEvent re-applies a RevenueCat webhook event that was
// recorded in entitlement_events but dropped as noop_unknown, for example
// because its entitlement identifier was not recognised at the time
// (drserver#139). Resending the event from the RevenueCat dashboard does not
// help, because the webhook's idempotency check answers "duplicate".
//
//	POST /admin/revenuecat/events/:eventid/replay
//	X-Admin-Key: <ADMIN_API_KEY>
//
// Responses:
//
//	200 - replayed; body has the new apply_status ("applied" on success)
//	404 - no event with that id was recorded
//	409 - the event can't be replayed: it wasn't a noop_unknown, its
//	      entitlement is still unrecognised, or a newer event has already been
//	      applied for the same user
//
// Replay does not send lifecycle emails or analytics events; analytics were
// already emitted when the webhook first arrived.
func (h *AdminHandler) ReplayRevenueCatEvent(c *gin.Context) {
	ctx := c.Request.Context()
	eventID := c.Param("eventid")

	row, err := database.GetEntitlementEvent(h.db, eventID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		utils.NotFoundResponse(c, "event")
		return
	}
	if err != nil {
		utils.InternalErrorResponse(c, err)
		return
	}
	if row.ApplyStatus != revenuecat.ApplyStatusNoopUnknown {
		c.JSON(http.StatusConflict, gin.H{
			"error":        "only events with apply_status noop_unknown can be replayed",
			"apply_status": row.ApplyStatus,
		})
		return
	}

	var env revenuecat.Envelope
	if err := json.Unmarshal(row.Payload, &env); err != nil {
		utils.InternalErrorResponse(c, err)
		return
	}
	evt := env.Event
	if revenuecat.IsUnrecognisedEntitlement(evt) {
		c.JSON(http.StatusConflict, gin.H{
			"error":                    "event entitlement is still not recognised; check " + revenuecat.ProEntitlementEnvVar,
			"entitlement_id":           evt.EntitlementID,
			"entitlement_ids":          evt.EntitlementIDs,
			"expected_entitlement_ids": revenuecat.ProEntitlementIDs(),
		})
		return
	}

	userID := revenuecat.ResolveUserID(evt)
	if userID != "" {
		newer, err := database.HasNewerAppliedEntitlementEvent(h.db, userID, evt.EventTimestampMs)
		if err != nil {
			utils.InternalErrorResponse(c, err)
			return
		}
		if newer {
			c.JSON(http.StatusConflict, gin.H{
				"error": "a newer event has already been applied for this user; replaying would overwrite it",
			})
			return
		}
	}

	var applyStatus string
	txErr := h.db.Transaction(func(tx *gorm.DB) error {
		s, applyErr := revenuecat.Replay(tx, evt)
		applyStatus = s
		applyErrMsg := ""
		if applyErr != nil {
			applyStatus = revenuecat.ApplyStatusError
			applyErrMsg = applyErr.Error()
		}

		// Link the audit row to the user if it wasn't linked when first
		// recorded and the user exists (same FK rule as the webhook).
		var userIDPtr *string
		if row.UserID == nil && userID != "" {
			exists, err := userExists(tx, userID)
			if err != nil {
				return err
			}
			if exists {
				userIDPtr = &userID
			}
		}
		return database.UpdateEntitlementEventApplyResult(tx, eventID, applyStatus, applyErrMsg, userIDPtr)
	})
	if txErr != nil {
		log.Failure(ctx, log.FailureBilling, log.ErrorCode(txErr), txErr,
			slog.String("provider", "revenuecat"),
			slog.String("stage", "admin_replay"),
			slog.String("event_id", eventID))
		utils.InternalErrorResponse(c, txErr)
		return
	}

	log.Info(ctx, "RC webhook: admin replay", "event_id="+eventID, "apply="+applyStatus)
	utils.DataResponse(c, http.StatusOK, gin.H{
		"event_id":        eventID,
		"previous_status": row.ApplyStatus,
		"apply_status":    applyStatus,
	})
}
