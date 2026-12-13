package database

import (
	"errors"
	"time"

	"dr/server/types"

	"gorm.io/gorm"
)

// UserPlanContext bundles a user's entitlement with the live usage counts that
// Step 2 enforcement (and the /billing/status endpoint today) need to make
// gating decisions in a single read pass.
type UserPlanContext struct {
	Entitlement *types.Entitlement
	// ActiveRoadmapCount counts non-archived SELF-BUILT (custom_made)
	// roadmaps only; AI roadmaps don't count toward the free cap.
	ActiveRoadmapCount int
	ActiveHabitCount   int
}

// GetEntitlement returns the entitlement row for a user, lazily creating one if
// it is missing. The DB trigger handles new users, but this guard keeps the API
// safe if the trigger is ever disabled or a backfill is skipped.
//
// Before returning, it applies the Pro email whitelist overlay (see
// applyProWhitelist): users on a whitelisted domain (e.g. @deadreckoner.io)
// are reported as paid without a real subscription.
func GetEntitlement(userID string) (*types.Entitlement, error) {
	if userID == "" {
		return nil, errors.New("missing user_id")
	}

	var ent types.Entitlement
	err := db.Where("user_id = ?", userID).First(&ent).Error
	if err == nil {
		applyProWhitelist(&ent)
		return &ent, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	// Missing row - create a default free entitlement. ON CONFLICT DO NOTHING
	// equivalent: tolerate races with the user-insert trigger.
	ent = types.Entitlement{
		UserID:                   userID,
		Plan:                     types.PlanFree,
		Source:                   types.EntitlementSourceDefault,
		AIGenerationsPeriodStart: time.Now().UTC(),
	}
	if err := db.Create(&ent).Error; err != nil {
		// Another writer may have created it between First and Create; re-read.
		if err2 := db.Where("user_id = ?", userID).First(&ent).Error; err2 == nil {
			applyProWhitelist(&ent)
			return &ent, nil
		}
		return nil, err
	}
	applyProWhitelist(&ent)
	return &ent, nil
}

// applyProWhitelist is a READ-TIME OVERLAY: if the entitlement's user is on a
// whitelisted email domain, it reports them as paid (source=comp) in-memory
// WITHOUT writing to the DB. This keeps the real subscription row untouched -
// an employee can still test real sandbox purchases and the stored row
// reflects reality, while they always retain Pro access via this overlay.
//
// Skipped when the user is already paid (real subscribers don't need the
// overlay, and we avoid the extra user-email lookup on that path). The email
// lookup is a single indexed PK query; for non-paid users it runs once per
// entitlement resolution, which is acceptable at this app's scale. If it ever
// shows up in profiling, thread the auth-context email through instead.
func applyProWhitelist(ent *types.Entitlement) {
	if ent == nil || ent.IsPaid() {
		return
	}
	var email string
	if err := db.Model(&types.User{}).
		Select("email").
		Where("user_id = ?", ent.UserID).
		Scan(&email).Error; err != nil {
		// Soft-fail: a lookup error must not break entitlement resolution.
		// Worst case the user is treated as free until the next read.
		return
	}
	if types.IsProWhitelistedEmail(email) {
		ent.Plan = types.PlanPaid
		ent.Source = types.EntitlementSourceComp
	}
}

// GetUserPlanContext returns an entitlement plus active counts in a single call.
// The AI generation counter is reset lazily here when the UTC calendar day has
// rolled over since AIGenerationsPeriodStart (daily cap, drmobile#183).
func GetUserPlanContext(userID string) (*UserPlanContext, error) {
	ent, err := GetEntitlement(userID)
	if err != nil {
		return nil, err
	}

	if shouldResetAIPeriod(ent.AIGenerationsPeriodStart, time.Now().UTC()) {
		now := time.Now().UTC()
		updates := map[string]interface{}{
			"ai_generations_used":         0,
			"ai_generations_period_start": now,
		}
		if err := db.Model(&types.Entitlement{}).
			Where("user_id = ?", userID).
			Updates(updates).Error; err != nil {
			return nil, err
		}
		ent.AIGenerationsUsed = 0
		ent.AIGenerationsPeriodStart = now
	}

	// Only self-built roadmaps count toward the free cap (drserver#130). AI
	// roadmaps are gated when they are started instead (CheckRunAIRoadmap).
	var roadmapCount, habitCount int64
	if err := db.Model(&types.Roadmap{}).
		Where("user_id = ? AND archived = ? AND type = ?", userID, false, string(types.RoadmapTypeCustomMade)).
		Count(&roadmapCount).Error; err != nil {
		return nil, err
	}
	if err := db.Model(&types.Habit{}).
		Where("user_id = ? AND archived = ?", userID, false).
		Count(&habitCount).Error; err != nil {
		return nil, err
	}

	return &UserPlanContext{
		Entitlement:        ent,
		ActiveRoadmapCount: int(roadmapCount),
		ActiveHabitCount:   int(habitCount),
	}, nil
}

// IncrementAIGenerations atomically bumps the user's AI generation counter.
// Callers should invoke this after a successful AI generation completes.
// The counter is reset lazily by GetUserPlanContext when the UTC day rolls.
func IncrementAIGenerations(userID string) error {
	if userID == "" {
		return errors.New("missing user_id")
	}
	// Ensure a row exists first - safer than UPDATE ... WHERE which silently no-ops.
	if _, err := GetEntitlement(userID); err != nil {
		return err
	}
	return db.Model(&types.Entitlement{}).
		Where("user_id = ?", userID).
		UpdateColumn("ai_generations_used", gorm.Expr("ai_generations_used + 1")).
		Error
}

// shouldResetAIPeriod returns true when `now` is on a different calendar day
// (in UTC) than `periodStart`. The AI generation cap is per-day
// (drmobile#183); older rows with a month-old period_start simply reset on
// the next check. Exposed for testing.
func shouldResetAIPeriod(periodStart, now time.Time) bool {
	ps := periodStart.UTC()
	n := now.UTC()
	return ps.Year() != n.Year() || ps.YearDay() != n.YearDay()
}

// trialReminderWindow is how far ahead of trial_ends_at the "trial ends in 2
// days" reminder goes out (drserver#130).
const trialReminderWindow = 48 * time.Hour

// TrialReminderCandidate is one trialing user whose trial ends within the
// reminder window and who hasn't been reminded yet.
type TrialReminderCandidate struct {
	UserID      string    `gorm:"column:user_id"`
	TrialEndsAt time.Time `gorm:"column:trial_ends_at"`
}

// trialReminderDueSQL selects trials that will convert to a paid charge
// within the window and haven't had a reminder. Cancelled trials (cancelled_at
// set, or status no longer trialing) are excluded: no charge is coming.
const trialReminderDueSQL = `status = 'trialing'
	AND cancelled_at IS NULL
	AND trial_ends_at > ?
	AND trial_ends_at <= ?
	AND trial_reminder_sent_at IS NULL`

// ListTrialReminderCandidates returns the users due a trial-ending reminder
// as of now.
func ListTrialReminderCandidates(now time.Time) ([]TrialReminderCandidate, error) {
	var out []TrialReminderCandidate
	err := db.Model(&types.Entitlement{}).
		Select("user_id, trial_ends_at").
		Where(trialReminderDueSQL, now, now.Add(trialReminderWindow)).
		Order("trial_ends_at ASC").
		Scan(&out).Error
	return out, err
}

// ClaimTrialReminder atomically marks the reminder as sent for one user,
// re-checking the candidate conditions so a cancellation or a concurrent run
// between list and send can't produce a second (or wrong) push. Returns true
// only for the caller that flipped the row.
func ClaimTrialReminder(userID string, now time.Time) (bool, error) {
	res := db.Model(&types.Entitlement{}).
		Where("user_id = ?", userID).
		Where(trialReminderDueSQL, now, now.Add(trialReminderWindow)).
		Update("trial_reminder_sent_at", now)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}
