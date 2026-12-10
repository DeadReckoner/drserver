package jobs

import (
	"context"
	"testing"
	"time"

	"dr/server/database"
	"dr/server/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sentPush struct {
	userID, notificationType, title, body string
	data                                  map[string]any
}

// trialHarness wires scanTrialEndingRemindersWith to in-memory fakes. claimed
// mirrors trial_reminder_sent_at: Claim succeeds once per user.
type trialHarness struct {
	candidates []database.TrialReminderCandidate
	noPush     map[string]bool
	claimed    map[string]bool
	sent       []sentPush
	emitted    []string
}

func (h *trialHarness) deps(now time.Time) trialEndingDeps {
	if h.claimed == nil {
		h.claimed = map[string]bool{}
	}
	return trialEndingDeps{
		ListCandidates: func(time.Time) ([]database.TrialReminderCandidate, error) {
			// The SQL excludes already-claimed rows; mirror that.
			var out []database.TrialReminderCandidate
			for _, c := range h.candidates {
				if !h.claimed[c.UserID] {
					out = append(out, c)
				}
			}
			return out, nil
		},
		PushAllowed: func(userID string) (bool, error) { return !h.noPush[userID], nil },
		Location: func(string) *time.Location {
			loc, _ := time.LoadLocation("America/Los_Angeles")
			return loc
		},
		Claim: func(userID string, _ time.Time) (bool, error) {
			if h.claimed[userID] {
				return false, nil
			}
			h.claimed[userID] = true
			return true, nil
		},
		Send: func(userID, notificationType, title, body string, data map[string]any) {
			h.sent = append(h.sent, sentPush{userID, notificationType, title, body, data})
		},
		Emit: func(_ context.Context, userID string) { h.emitted = append(h.emitted, userID) },
		Now:  func() time.Time { return now },
	}
}

func TestScanTrialEndingReminders_SendsOnceWithCopyAndType(t *testing.T) {
	now := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	// 03:00 UTC on Dec 8 is still Dec 7 in Los Angeles.
	ends := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	h := &trialHarness{candidates: []database.TrialReminderCandidate{{UserID: "u1", TrialEndsAt: ends}}}

	run := scanTrialEndingRemindersWith(h.deps(now))
	run()
	run() // second hourly run must not resend

	require.Len(t, h.sent, 1)
	got := h.sent[0]
	assert.Equal(t, "u1", got.userID)
	assert.Equal(t, "trial_ending", got.notificationType)
	assert.Equal(t, "trial_ending", got.data["type"])
	assert.Equal(t, "Your Pro trial ends in 2 days", got.title)
	assert.Equal(t, "Your subscription starts on December 7 unless you cancel before then. You can manage it in Settings.", got.body)
	assert.Equal(t, []string{"u1"}, h.emitted, "trial_reminder_sent emitted once")
}

// Push opted out or no token: no send and no claim, so the reminder can still
// go out on a later run if they turn push back on before the trial ends.
func TestScanTrialEndingReminders_RespectsPushOptOut(t *testing.T) {
	now := time.Now()
	h := &trialHarness{
		candidates: []database.TrialReminderCandidate{{UserID: "u1", TrialEndsAt: now.Add(40 * time.Hour)}},
		noPush:     map[string]bool{"u1": true},
	}
	scanTrialEndingRemindersWith(h.deps(now))()

	assert.Empty(t, h.sent)
	assert.Empty(t, h.emitted)
	assert.False(t, h.claimed["u1"])
}

// A trial cancelled between the candidate scan and the claim fails the claim
// (the UPDATE re-checks status/cancelled_at), so nothing is sent.
func TestScanTrialEndingReminders_LostClaimSkipsSend(t *testing.T) {
	now := time.Now()
	h := &trialHarness{
		candidates: []database.TrialReminderCandidate{{UserID: "u1", TrialEndsAt: now.Add(40 * time.Hour)}},
	}
	d := h.deps(now)
	d.Claim = func(string, time.Time) (bool, error) { return false, nil }
	scanTrialEndingRemindersWith(d)()

	assert.Empty(t, h.sent)
}

// On schedule the title is the fixed "in 2 days". A late send names the day by
// the user's local calendar, so it never promises more time than is left.
func TestTrialEndingTitle(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	// 18:00 on Dec 5 in Los Angeles.
	now := time.Date(2026, 12, 6, 2, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		left time.Duration
		loc  *time.Location
		want string
	}{
		{"on schedule, just inside the window", 47*time.Hour + 30*time.Minute, la, "Your Pro trial ends in 2 days"},
		{"on schedule, an hour late", 46 * time.Hour, la, "Your Pro trial ends in 2 days"},
		{"late, ends the next local day", 20 * time.Hour, la, "Your Pro trial ends tomorrow"},
		{"late, ends later the same local day", 3 * time.Hour, la, "Your Pro trial ends today"},
		{"late, past local midnight is tomorrow", 7 * time.Hour, la, "Your Pro trial ends tomorrow"},
		{"late, two local days away", 31 * time.Hour, la, "Your Pro trial ends in 2 days"},
		{"no location falls back to UTC", 20 * time.Hour, nil, "Your Pro trial ends today"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, trialEndingTitle(now.Add(tc.left), now, tc.loc))
		})
	}
}

// A reminder that goes out late (here 20h before the charge) says so.
func TestScanTrialEndingReminders_LateSendUsesRealTimeLeft(t *testing.T) {
	now := time.Date(2026, 12, 6, 2, 0, 0, 0, time.UTC)
	h := &trialHarness{candidates: []database.TrialReminderCandidate{
		{UserID: "u1", TrialEndsAt: now.Add(20 * time.Hour)},
	}}
	scanTrialEndingRemindersWith(h.deps(now))()

	require.Len(t, h.sent, 1)
	assert.Equal(t, "Your Pro trial ends tomorrow", h.sent[0].title)
	assert.Equal(t, "Your subscription starts on December 6 unless you cancel before then. You can manage it in Settings.", h.sent[0].body)
}

func TestTrialEndingBody_DefaultsToUTC(t *testing.T) {
	ends := time.Date(2026, 1, 9, 12, 0, 0, 0, time.UTC)
	assert.Contains(t, trialEndingBody(ends, nil), "starts on January 9 ")
}

// The candidate query must exclude cancelled trials and already-reminded
// rows, and bound trial_ends_at to (now, now+48h].
func TestListTrialReminderCandidates_Query(t *testing.T) {
	db, mock := testutil.NewSqlmockDBRegex(t)
	t.Cleanup(database.SetDBForTest(db))

	now := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`SELECT user_id, trial_ends_at FROM "entitlements" WHERE status = 'trialing'\s+AND cancelled_at IS NULL\s+AND trial_ends_at > \$1\s+AND trial_ends_at <= \$2\s+AND trial_reminder_sent_at IS NULL ORDER BY trial_ends_at ASC`).
		WithArgs(now, now.Add(48*time.Hour)).
		WillReturnRows(mock.NewRows([]string{"user_id", "trial_ends_at"}).AddRow("u1", now.Add(47*time.Hour)))

	got, err := database.ListTrialReminderCandidates(now)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "u1", got[0].UserID)
}
