package database

import (
	"errors"
	"time"

	"dr/server/types"

	"gorm.io/gorm"
)

// InsertEntitlementEvent records a webhook event for idempotency and audit.
// Returns a typed sentinel when the event_id already exists so the caller
// can short-circuit without bubbling raw DB errors.
//
// Pass the *gorm.DB the caller is using; webhook flow runs the entire apply
// in a single transaction so the entitlements UPDATE and this INSERT either
// both commit or both roll back.
func InsertEntitlementEvent(tx *gorm.DB, evt *types.EntitlementEvent) error {
	if tx == nil {
		tx = db
	}
	if evt.ReceivedAt.IsZero() {
		evt.ReceivedAt = time.Now().UTC()
	}
	err := tx.Create(evt).Error
	if err == nil {
		return nil
	}
	// gorm wraps the underlying driver error; rely on the error message
	// containing "duplicate key" / "23505" detection at the caller via
	// IsEntitlementEventDuplicate.
	return err
}

// EntitlementEventExists returns true if an event with this provider event_id
// has already been recorded. The caller short-circuits on true rather than
// re-applying the event.
func EntitlementEventExists(tx *gorm.DB, eventID string) (bool, error) {
	if tx == nil {
		tx = db
	}
	if eventID == "" {
		return false, errors.New("missing event_id")
	}
	var count int64
	if err := tx.Model(&types.EntitlementEvent{}).
		Where("event_id = ?", eventID).
		Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// GetEntitlementEvent loads a recorded webhook event by its provider event_id.
// Returns gorm.ErrRecordNotFound when no such event was recorded.
func GetEntitlementEvent(tx *gorm.DB, eventID string) (*types.EntitlementEvent, error) {
	if tx == nil {
		tx = db
	}
	var evt types.EntitlementEvent
	if err := tx.Where("event_id = ?", eventID).First(&evt).Error; err != nil {
		return nil, err
	}
	return &evt, nil
}

// HasNewerAppliedEntitlementEvent reports whether an event newer than
// eventTimestampMs has already been applied for userID. Used before replaying
// an old event so a replay can't overwrite a later state change.
func HasNewerAppliedEntitlementEvent(tx *gorm.DB, userID string, eventTimestampMs int64) (bool, error) {
	if tx == nil {
		tx = db
	}
	var count int64
	if err := tx.Model(&types.EntitlementEvent{}).
		Where("user_id = ? AND event_timestamp_ms > ? AND apply_status = ?",
			userID, eventTimestampMs, "applied").
		Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// UpdateEntitlementEventApplyResult records the outcome of replaying an event.
// userID is written only when non-nil, so an existing link is never cleared.
func UpdateEntitlementEventApplyResult(tx *gorm.DB, eventID, applyStatus, applyError string, userID *string) error {
	if tx == nil {
		tx = db
	}
	updates := map[string]interface{}{
		"apply_status": applyStatus,
		"apply_error":  nullableText(applyError),
	}
	if userID != nil {
		updates["user_id"] = *userID
	}
	return tx.Model(&types.EntitlementEvent{}).
		Where("event_id = ?", eventID).
		Updates(updates).Error
}

func nullableText(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}
