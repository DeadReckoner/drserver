package jobs

import (
	"context"
	"fmt"
	"time"

	"dr/server/analytics"
	"dr/server/database"
	"dr/server/log"
	"dr/server/notifications"

	"gorm.io/gorm"
)

// trialEndingType is the push data.type for the trial reminder. The app
// routes a tap on it to Settings (Membership / Manage subscription).
const trialEndingType = "trial_ending"

// trialEndingDeps are the side effects of the trial reminder scan, injectable
// so tests can drive it without a database or push provider.
type trialEndingDeps struct {
	ListCandidates func(now time.Time) ([]database.TrialReminderCandidate, error)
	// PushAllowed reports whether the user can receive this push at all: the
	// global push channel is on and they have an active push token.
	PushAllowed func(userID string) (bool, error)
	Location    func(userID string) *time.Location
	Claim       func(userID string, now time.Time) (bool, error)
	Send        notifications.PushSender
	Emit        func(ctx context.Context, userID string)
	Now         func() time.Time
}

// ScanTrialEndingReminders is the cron entry point for the "Your Pro trial
// ends in 2 days" push (drserver#130). Runs hourly; each trial is reminded
// once, between 48h and 0h before trial_ends_at.
//
// This is a transactional billing notice, so it bypasses the cascade resolver
// (per-goal / friend toggles, digest mode, quiet hours) and goes straight to
// the push sender. It still respects the global push opt-out and a missing
// push token.
//
// The db param is unused (the database helpers bind their own connection) but
// kept so registration in main.setupScheduler reads like every other job.
func ScanTrialEndingReminders(_ *gorm.DB) func() {
	return scanTrialEndingRemindersWith(trialEndingDeps{
		ListCandidates: database.ListTrialReminderCandidates,
		PushAllowed:    pushAllowed,
		Location:       database.UserLocation,
		Claim:          database.ClaimTrialReminder,
		Send:           notifications.DefaultPushSender,
		Emit: func(ctx context.Context, userID string) {
			analytics.EmitScheduler(analytics.WithUserID(ctx, userID),
				analytics.EventTrialReminderSent,
				analytics.Props("notification_type", trialEndingType))
		},
		Now: time.Now,
	})
}

// pushAllowed is the production PushAllowed: push channel enabled in the
// user's notification settings, and at least one active push token.
func pushAllowed(userID string) (bool, error) {
	settings, err := database.EnsureNotificationSettings(userID)
	if err != nil {
		return false, err
	}
	if !settings.PushEnabled {
		return false, nil
	}
	return len(database.GetActivePushTokens(context.Background(), userID)) > 0, nil
}

// trialEndingBody renders the reminder body, with the charge date as the
// user's local calendar day.
func trialEndingBody(trialEndsAt time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return fmt.Sprintf(
		"Your subscription starts on %s unless you cancel before then. You can manage it in Settings.",
		trialEndsAt.In(loc).Format("January 2"),
	)
}

// trialEndingOnTime is how much trial must be left for the reminder to count
// as sent on schedule. The hourly scan normally sends it within an hour of the
// 48h mark; anything well short of that is a late send.
const trialEndingOnTime = 36 * time.Hour

// trialEndingTitle renders the reminder title. On schedule it is the fixed
// "ends in 2 days". A late send (push turned back on, or the trial re-enabled,
// inside the last two days) says "tomorrow" or "today" by the user's local
// calendar instead, so the title never overstates the time left and agrees
// with the charge date in the body.
func trialEndingTitle(trialEndsAt, now time.Time, loc *time.Location) string {
	const inTwoDays = "Your Pro trial ends in 2 days"
	if trialEndsAt.Sub(now) > trialEndingOnTime {
		return inTwoDays
	}
	if loc == nil {
		loc = time.UTC
	}
	ey, em, ed := trialEndsAt.In(loc).Date()
	ny, nm, nd := now.In(loc).Date()
	endDay := time.Date(ey, em, ed, 0, 0, 0, 0, time.UTC)
	today := time.Date(ny, nm, nd, 0, 0, 0, 0, time.UTC)
	switch int(endDay.Sub(today).Hours() / 24) {
	case 0:
		return "Your Pro trial ends today"
	case 1:
		return "Your Pro trial ends tomorrow"
	default:
		return inTwoDays
	}
}

func scanTrialEndingRemindersWith(d trialEndingDeps) func() {
	return func() {
		ctx := scanCtx("scan_trial_ending")
		now := d.Now()

		candidates, err := d.ListCandidates(now)
		if err != nil {
			log.Error(ctx, "find candidates failed", err)
			return
		}

		var sent, skipped int
		for _, c := range candidates {
			allowed, err := d.PushAllowed(c.UserID)
			if err != nil {
				log.Error(ctx, "push eligibility lookup failed", err, "user_id", c.UserID)
				continue
			}
			if !allowed {
				// Not claimed: if they turn push back on (or register a
				// device) before the trial ends, a later run still sends it.
				skipped++
				continue
			}

			// Claim before sending so the reminder goes out once even if two
			// runs overlap; the claim re-checks that the trial is still live.
			claimed, err := d.Claim(c.UserID, now)
			if err != nil {
				log.Error(ctx, "claim trial reminder failed", err, "user_id", c.UserID)
				continue
			}
			if !claimed {
				skipped++
				continue
			}

			loc := d.Location(c.UserID)
			d.Send(c.UserID, trialEndingType,
				trialEndingTitle(c.TrialEndsAt, now, loc),
				trialEndingBody(c.TrialEndsAt, loc),
				map[string]any{"type": trialEndingType},
			)
			d.Emit(ctx, c.UserID)
			sent++
		}

		summarize(ctx, len(candidates) > 0,
			fmt.Sprintf("processed %d trial reminder candidates: %d sent, %d skipped", len(candidates), sent, skipped))
	}
}
