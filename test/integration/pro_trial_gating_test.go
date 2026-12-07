//go:build integration

package integration

// Real-Postgres coverage for the Pro trial gating (drserver#130): the
// legacy_free backfill, the self-built-only roadmap count, the task gate's
// join, the anchor-owner SQL predicate, and the trial reminder query/claim.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"dr/server/database"
	"dr/server/types"

	"github.com/google/uuid"
)

// gatingUser inserts a user (the DB trigger creates a free entitlement) and
// returns its id.
func gatingUser(t *testing.T, email string) string {
	t.Helper()
	id := uuid.NewString()
	if err := testDB.Exec(`INSERT INTO users (user_id, email) VALUES (?, ?)`, id, email).Error; err != nil {
		t.Fatalf("insert user: %v", err)
	}
	return id
}

// gatingRoadmap inserts a roadmap row and returns its id.
func gatingRoadmap(t *testing.T, userID, roadmapType string, started bool, anchorID *string, archived bool) string {
	t.Helper()
	id := uuid.NewString()
	var start *time.Time
	if started {
		now := time.Now().UTC()
		start = &now
	}
	if err := testDB.Exec(
		`INSERT INTO roadmaps (roadmap_id, user_id, type, start_date, anchor_id, archived) VALUES (?, ?, ?, ?, ?, ?)`,
		id, userID, roadmapType, start, anchorID, archived,
	).Error; err != nil {
		t.Fatalf("insert roadmap: %v", err)
	}
	return id
}

func legacyFree(t *testing.T, roadmapID string) bool {
	t.Helper()
	var v bool
	if err := testDB.Raw(`SELECT legacy_free FROM roadmaps WHERE roadmap_id = ?`, roadmapID).Scan(&v).Error; err != nil {
		t.Fatalf("read legacy_free: %v", err)
	}
	return v
}

// Migration: started or anchored roadmaps get legacy_free = true; unstarted
// AI roadmaps stay false. The real migration file is re-applied after seeding
// (it is idempotent) so the backfill UPDATE runs against these rows.
func TestProGating_MigrationBackfillsLegacyFree(t *testing.T) {
	owner := gatingUser(t, "owner-migration@example.com")
	anchor := gatingUser(t, "anchor-migration@example.com")

	startedAI := gatingRoadmap(t, owner, "ai_generated", true, nil, false)
	startedCustom := gatingRoadmap(t, owner, "custom_made", true, nil, false)
	anchoredUnstarted := gatingRoadmap(t, owner, "custom_made", false, &anchor, false)
	unstartedAI := gatingRoadmap(t, owner, "ai_generated", false, nil, false)

	b, err := os.ReadFile(filepath.Join("..", "..", "supabase", "migrations", "20261205000000_pro_trial_gating.sql"))
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if err := testDB.Exec(string(b)).Error; err != nil {
		t.Fatalf("re-apply migration: %v", err)
	}

	for name, tc := range map[string]struct {
		id   string
		want bool
	}{
		"started AI":         {startedAI, true},
		"started self-built": {startedCustom, true},
		"anchored unstarted": {anchoredUnstarted, true},
		"unstarted AI":       {unstartedAI, false},
	} {
		if got := legacyFree(t, tc.id); got != tc.want {
			t.Errorf("%s: legacy_free = %v, want %v", name, got, tc.want)
		}
	}
}

// ActiveRoadmapCount counts only non-archived self-built roadmaps, so a free
// user with one self-built roadmap and any number of AI roadmaps is at 1/1.
func TestProGating_ActiveRoadmapCountIgnoresAIRoadmaps(t *testing.T) {
	user := gatingUser(t, "count@example.com")
	gatingRoadmap(t, user, "custom_made", false, nil, false)
	gatingRoadmap(t, user, "custom_made", false, nil, true) // archived
	gatingRoadmap(t, user, "ai_generated", true, nil, false)
	gatingRoadmap(t, user, "ai_generated", false, nil, false)

	ctx, err := database.GetUserPlanContext(user)
	if err != nil {
		t.Fatalf("GetUserPlanContext: %v", err)
	}
	if ctx.ActiveRoadmapCount != 1 {
		t.Fatalf("ActiveRoadmapCount = %d, want 1", ctx.ActiveRoadmapCount)
	}

	res, err := database.CheckCreateRoadmap(user)
	if err != nil || res == nil || res.Feature != "active_roadmaps" || res.Current != 1 {
		t.Fatalf("CheckCreateRoadmap = %+v, %v; want active_roadmaps block at 1", res, err)
	}
}

// The task gate's join: a task in a milestone of a free user's non-legacy AI
// roadmap is blocked; a standalone task (no milestone) is not.
func TestProGating_TaskGateJoin(t *testing.T) {
	user := gatingUser(t, "tasks@example.com")
	roadmap := gatingRoadmap(t, user, "ai_generated", true, nil, false)

	milestoneID, roadmapTaskID, standaloneID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	mustExec(t, `INSERT INTO milestones (milestone_id, roadmap_id, user_id) VALUES (?, ?, ?)`, milestoneID, roadmap, user)
	mustExec(t, `INSERT INTO tasks (task_id, roadmap_id, milestone_id, user_id) VALUES (?, ?, ?, ?)`, roadmapTaskID, roadmap, milestoneID, user)
	mustExec(t, `INSERT INTO tasks (task_id, user_id) VALUES (?, ?)`, standaloneID, user)

	res, err := database.CheckRunAIRoadmapForTask(user, roadmapTaskID)
	if err != nil || res == nil || res.Feature != string(types.FeatureAIRoadmaps) {
		t.Fatalf("AI roadmap task: got %+v, %v; want ai_roadmaps block", res, err)
	}
	if res, err := database.CheckRunAIRoadmapForTask(user, standaloneID); err != nil || res != nil {
		t.Fatalf("standalone task: got %+v, %v; want allowed", res, err)
	}
	// Someone else's task: not found for this caller -> allowed through to
	// the handler's own 404.
	other := gatingUser(t, "tasks-other@example.com")
	if res, err := database.CheckRunAIRoadmapForTask(other, roadmapTaskID); err != nil || res != nil {
		t.Fatalf("other user's task: got %+v, %v; want allowed", res, err)
	}
}

// The generic roadmap update can't be used to start or complete an AI roadmap
// for free: the gate reads start_date/completed from the real row and only
// fires when the patch would change them.
func TestProGating_UpdateGate(t *testing.T) {
	user := gatingUser(t, "update-gate@example.com")
	unstartedAI := gatingRoadmap(t, user, "ai_generated", false, nil, false)
	startedAI := gatingRoadmap(t, user, "ai_generated", true, nil, false)
	custom := gatingRoadmap(t, user, "custom_made", false, nil, false)
	legacyAI := gatingRoadmap(t, user, "ai_generated", true, nil, false)
	mustExec(t, `UPDATE roadmaps SET legacy_free = true WHERE roadmap_id = ?`, legacyAI)

	var storedStart time.Time
	if err := testDB.Raw(`SELECT start_date FROM roadmaps WHERE roadmap_id = ?`, startedAI).Scan(&storedStart).Error; err != nil {
		t.Fatalf("read start_date: %v", err)
	}
	now := time.Now().UTC()

	blocked := func(name, roadmapID string, patch types.Roadmap, want bool) {
		t.Helper()
		res, err := database.CheckRunAIRoadmapForUpdate(user, roadmapID, patch)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := res != nil; got != want {
			t.Errorf("%s: blocked = %v, want %v (%+v)", name, got, want, res)
		}
		if res != nil && res.Feature != string(types.FeatureAIRoadmaps) {
			t.Errorf("%s: feature = %q, want ai_roadmaps", name, res.Feature)
		}
	}

	blocked("start an unstarted AI roadmap", unstartedAI, types.Roadmap{StartDate: &now}, true)
	blocked("complete a started AI roadmap", startedAI, types.Roadmap{Completed: true}, true)
	blocked("plain edit", startedAI, types.Roadmap{Goal: "New goal"}, false)
	blocked("echo the stored start_date", startedAI, types.Roadmap{Goal: "New goal", StartDate: &storedStart}, false)
	blocked("legacy AI roadmap", legacyAI, types.Roadmap{Completed: true}, false)
	blocked("self-built roadmap", custom, types.Roadmap{StartDate: &now}, false)

	// Once the owner is on Pro (a trial counts), the same patch is allowed.
	mustExec(t, `UPDATE entitlements SET plan = 'paid', status = 'trialing' WHERE user_id = ?`, user)
	blocked("trialing owner", unstartedAI, types.Roadmap{StartDate: &now}, false)
}

// Milestone edits follow the milestone-create rule: gated on a started AI
// roadmap, free on an unstarted preview.
func TestProGating_MilestoneGateJoin(t *testing.T) {
	user := gatingUser(t, "milestone-gate@example.com")
	started := gatingRoadmap(t, user, "ai_generated", true, nil, false)
	preview := gatingRoadmap(t, user, "ai_generated", false, nil, false)
	startedMilestone, previewMilestone := uuid.NewString(), uuid.NewString()
	mustExec(t, `INSERT INTO milestones (milestone_id, roadmap_id, user_id) VALUES (?, ?, ?)`, startedMilestone, started, user)
	mustExec(t, `INSERT INTO milestones (milestone_id, roadmap_id, user_id) VALUES (?, ?, ?)`, previewMilestone, preview, user)

	if res, err := database.CheckRunAIRoadmapForMilestone(user, startedMilestone, true); err != nil || res == nil {
		t.Fatalf("started roadmap milestone: got %+v, %v; want ai_roadmaps block", res, err)
	}
	if res, err := database.CheckRunAIRoadmapForMilestone(user, previewMilestone, true); err != nil || res != nil {
		t.Fatalf("preview milestone edit: got %+v, %v; want allowed", res, err)
	}
	// Marking a preview milestone reached uses onlyIfStarted=false.
	if res, err := database.CheckRunAIRoadmapForMilestone(user, previewMilestone, false); err != nil || res == nil {
		t.Fatalf("preview milestone reached: got %+v, %v; want ai_roadmaps block", res, err)
	}
}

// Copying a shared roadmap obeys the same cap as creating one: a self-built
// copy is blocked at the free limit, an AI copy is not (it is gated at start).
func TestProGating_CopySharedRoadmapCap(t *testing.T) {
	owner := gatingUser(t, "share-owner@example.com")
	sharedCustom := gatingRoadmap(t, owner, "custom_made", false, nil, false)
	sharedAI := gatingRoadmap(t, owner, "ai_generated", false, nil, false)
	customToken, aiToken := "tok-"+uuid.NewString(), "tok-"+uuid.NewString()
	mustExec(t, `UPDATE roadmaps SET share_token = ? WHERE roadmap_id = ?`, customToken, sharedCustom)
	mustExec(t, `UPDATE roadmaps SET share_token = ? WHERE roadmap_id = ?`, aiToken, sharedAI)

	copier := gatingUser(t, "share-copier@example.com")
	if res, err := database.CheckCopySharedRoadmap(copier, customToken); err != nil || res != nil {
		t.Fatalf("under the cap: got %+v, %v; want allowed", res, err)
	}

	gatingRoadmap(t, copier, "custom_made", false, nil, false) // now at 1/1
	res, err := database.CheckCopySharedRoadmap(copier, customToken)
	if err != nil || res == nil || res.Feature != "active_roadmaps" || res.Current != 1 {
		t.Fatalf("self-built copy at the cap: got %+v, %v; want active_roadmaps block at 1", res, err)
	}
	if res, err := database.CheckCopySharedRoadmap(copier, aiToken); err != nil || res != nil {
		t.Fatalf("AI copy at the cap: got %+v, %v; want allowed", res, err)
	}
	if res, err := database.CheckCopySharedRoadmap(copier, "no-such-token"); err != nil || res != nil {
		t.Fatalf("unknown token: got %+v, %v; want allowed through to the 404", res, err)
	}
}

// AnchorOwnerActiveSQL against real Postgres: legacy roadmaps, paid owners
// and whitelisted-domain owners keep Anchor features; lapsed owners don't.
func TestProGating_AnchorOwnerActiveSQL(t *testing.T) {
	t.Setenv("PRO_WHITELIST_DOMAINS", "")
	free := gatingUser(t, "lapsed@example.com")
	paid := gatingUser(t, "paid@example.com")
	staff := gatingUser(t, "staff@deadreckoner.io")
	mustExec(t, `UPDATE entitlements SET plan = 'paid', status = 'active' WHERE user_id = ?`, paid)

	lapsed := gatingRoadmap(t, free, "custom_made", true, nil, false)
	legacy := gatingRoadmap(t, free, "custom_made", true, nil, false)
	mustExec(t, `UPDATE roadmaps SET legacy_free = true WHERE roadmap_id = ?`, legacy)
	paidRM := gatingRoadmap(t, paid, "ai_generated", true, nil, false)
	staffRM := gatingRoadmap(t, staff, "ai_generated", true, nil, false)

	expr, args := database.AnchorOwnerActiveSQL("r")
	var active []string
	q := `SELECT r.roadmap_id FROM roadmaps r WHERE r.roadmap_id IN (?) AND ` + expr
	if err := testDB.Raw(q, append([]any{[]string{lapsed, legacy, paidRM, staffRM}}, args...)...).Scan(&active).Error; err != nil {
		t.Fatalf("query: %v", err)
	}
	got := map[string]bool{}
	for _, id := range active {
		got[id] = true
	}
	if got[lapsed] || !got[legacy] || !got[paidRM] || !got[staffRM] {
		t.Fatalf("active = %v; want legacy, paid and staff only (lapsed=%s)", active, lapsed)
	}

	if ok, err := database.RoadmapOwnerHasAnchorAccess(lapsed); err != nil || ok {
		t.Fatalf("RoadmapOwnerHasAnchorAccess(lapsed) = %v, %v; want false", ok, err)
	}
}

// Reminder query: sends once at the 48h boundary, skips cancelled trials and
// already-reminded rows, and the claim makes it a once-only send.
func TestProGating_TrialReminderCandidatesAndClaim(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	due := gatingUser(t, "trial-due@example.com")
	edge := gatingUser(t, "trial-edge@example.com")
	tooEarly := gatingUser(t, "trial-early@example.com")
	cancelled := gatingUser(t, "trial-cancelled@example.com")
	converted := gatingUser(t, "trial-converted@example.com")
	reminded := gatingUser(t, "trial-reminded@example.com")
	ended := gatingUser(t, "trial-ended@example.com")

	setTrial := func(userID, status string, endsIn time.Duration, cancelledAt, remindedAt *time.Time) {
		mustExec(t, `UPDATE entitlements SET plan = 'paid', status = ?, trial_ends_at = ?, cancelled_at = ?, trial_reminder_sent_at = ? WHERE user_id = ?`,
			status, now.Add(endsIn), cancelledAt, remindedAt, userID)
	}
	past := now.Add(-time.Hour)
	setTrial(due, "trialing", 47*time.Hour, nil, nil)
	setTrial(edge, "trialing", 48*time.Hour, nil, nil) // exactly at the boundary: included
	setTrial(tooEarly, "trialing", 49*time.Hour, nil, nil)
	setTrial(cancelled, "trialing", 40*time.Hour, &past, nil)
	setTrial(converted, "active", 40*time.Hour, nil, nil)
	setTrial(reminded, "trialing", 40*time.Hour, nil, &past)
	setTrial(ended, "trialing", -time.Hour, nil, nil)

	list := func() map[string]bool {
		t.Helper()
		got, err := database.ListTrialReminderCandidates(now)
		if err != nil {
			t.Fatalf("ListTrialReminderCandidates: %v", err)
		}
		out := map[string]bool{}
		for _, c := range got {
			out[c.UserID] = true
		}
		return out
	}

	got := list()
	if !got[due] || !got[edge] {
		t.Fatalf("due/edge trials missing from candidates: %v", got)
	}
	for name, id := range map[string]string{"too early": tooEarly, "cancelled": cancelled, "converted": converted, "reminded": reminded, "ended": ended} {
		if got[id] {
			t.Errorf("%s trial must not be a candidate", name)
		}
	}

	if ok, err := database.ClaimTrialReminder(due, now); err != nil || !ok {
		t.Fatalf("first claim = %v, %v; want true", ok, err)
	}
	if ok, err := database.ClaimTrialReminder(due, now); err != nil || ok {
		t.Fatalf("second claim = %v, %v; want false (no resend)", ok, err)
	}
	if list()[due] {
		t.Fatal("claimed trial must drop out of the candidates")
	}
	// A cancelled trial can't be claimed even if asked directly.
	if ok, err := database.ClaimTrialReminder(cancelled, now); err != nil || ok {
		t.Fatalf("claim cancelled = %v, %v; want false", ok, err)
	}
}

func mustExec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if err := testDB.Exec(sql, args...).Error; err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}
