package database

import (
	"testing"
	"time"

	"dr/server/types"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// newSqlmockDB returns a *gorm.DB backed by go-sqlmock using regex query
// matching. Inlined here (instead of using internal/testutil) to avoid an
// import cycle: testutil already imports the database package.
func newSqlmockDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	sqlDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err, "sqlmock.New")
	gormDB, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		_ = sqlDB.Close()
		t.Fatalf("gorm.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("unmet sqlmock expectations: %v", err)
		}
		_ = sqlDB.Close()
	})
	return gormDB, mock
}

const testUserID = "11111111-1111-1111-1111-111111111111"

// entitlementRow returns a sqlmock.Rows for SELECT * FROM entitlements.
// Column set must match the order Gorm uses (it pulls from the model's
// declared field order).
func entitlementRow(plan string, aiUsed int, periodStart time.Time) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"user_id", "plan", "source", "status",
		"current_period_start", "current_period_end", "trial_ends_at", "cancelled_at",
		"provider_customer_id", "provider_subscription_id", "product_id",
		"ai_generations_used", "ai_generations_period_start",
		"created_at", "updated_at",
	}).AddRow(
		testUserID, plan, "default", nil,
		nil, nil, nil, nil,
		nil, nil, nil,
		aiUsed, periodStart,
		time.Now(), time.Now(),
	)
}

// expectWhitelistEmailLookup stubs the email lookup that applyProWhitelist
// runs inside GetEntitlement for non-paid users. Returns a non-whitelisted
// address so the overlay leaves the plan unchanged (free stays free). Paid
// users skip this lookup, so only insert it on free paths.
func expectWhitelistEmailLookup(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`SELECT "email" FROM "users" WHERE user_id = \$1`).
		WithArgs(testUserID).
		WillReturnRows(sqlmock.NewRows([]string{"email"}).AddRow("not-whitelisted@gmail.com"))
}

// expectGetUserPlanContext stubs the read sequence GetUserPlanContext emits:
// SELECT entitlements, the whitelist email lookup (free users only), then
// COUNT roadmaps, then COUNT habits.
func expectGetUserPlanContext(t *testing.T, mock sqlmock.Sqlmock, plan string, aiUsed, roadmapCount, habitCount int) {
	t.Helper()
	now := time.Now().UTC()
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(entitlementRow(plan, aiUsed, now))
	if plan != types.PlanPaid {
		expectWhitelistEmailLookup(mock)
	}
	// Only self-built roadmaps count toward the free cap (drserver#130).
	mock.ExpectQuery(`SELECT count\(\*\) FROM "roadmaps" WHERE user_id = \$1 AND archived = \$2 AND type = \$3`).
		WithArgs(testUserID, false, "custom_made").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(roadmapCount))
	mock.ExpectQuery(`SELECT count\(\*\) FROM "habits" WHERE user_id = \$1 AND archived = \$2`).
		WithArgs(testUserID, false).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(habitCount))
}

// withMockDB installs a sqlmock-backed *gorm.DB as the package global for the
// duration of one test case.
func withMockDB(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	mockDB, mock := newSqlmockDB(t)
	restore := SetDBForTest(mockDB)
	t.Cleanup(restore)
	return mock
}

func TestCheckCreateRoadmap_FreeUnderLimit_Allowed(t *testing.T) {
	mock := withMockDB(t)
	expectGetUserPlanContext(t, mock, types.PlanFree, 0, 0, 0)

	res, err := CheckCreateRoadmap(testUserID)
	require.NoError(t, err)
	assert.Nil(t, res, "user with 0 active roadmaps should be allowed")
}

func TestCheckCreateRoadmap_FreeAtLimit_Blocked(t *testing.T) {
	mock := withMockDB(t)
	expectGetUserPlanContext(t, mock, types.PlanFree, 0, 1, 0)

	res, err := CheckCreateRoadmap(testUserID)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "plan_limit", res.Code)
	assert.Equal(t, "active_roadmaps", res.Feature)
	assert.Equal(t, 1, res.Limit)
	assert.Equal(t, 1, res.Current)
}

func TestCheckCreateRoadmap_Paid_AlwaysAllowed(t *testing.T) {
	mock := withMockDB(t)
	expectGetUserPlanContext(t, mock, types.PlanPaid, 0, 99, 0)

	res, err := CheckCreateRoadmap(testUserID)
	require.NoError(t, err)
	assert.Nil(t, res, "paid users have no roadmap cap")
}

func TestCheckCreateHabit_FreeAtLimit_Blocked(t *testing.T) {
	mock := withMockDB(t)
	expectGetUserPlanContext(t, mock, types.PlanFree, 0, 0, 2)

	res, err := CheckCreateHabit(testUserID)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "active_habits", res.Feature)
	assert.Equal(t, 2, res.Limit)
	assert.Equal(t, 2, res.Current)
	assert.Equal(t, "Free users can track up to 2 active habits. Upgrade for unlimited habits.", res.Message)
}

// A free user who already had 3 habits under the old limit keeps them all,
// but can't add a fourth (or restore one) until they're under 2.
func TestCheckCreateHabit_FreeOverLegacyLimit_BlockedButKeepsHabits(t *testing.T) {
	mock := withMockDB(t)
	expectGetUserPlanContext(t, mock, types.PlanFree, 0, 0, 3)

	res, err := CheckCreateHabit(testUserID)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, 2, res.Limit)
	assert.Equal(t, 3, res.Current)
}

func TestCheckCreateHabit_FreeUnderLimit_Allowed(t *testing.T) {
	mock := withMockDB(t)
	expectGetUserPlanContext(t, mock, types.PlanFree, 0, 0, 1)

	res, err := CheckCreateHabit(testUserID)
	require.NoError(t, err)
	assert.Nil(t, res)
}

func TestCheckAIGeneration_FreeAtLimit_Blocked(t *testing.T) {
	mock := withMockDB(t)
	expectGetUserPlanContext(t, mock, types.PlanFree, 3, 0, 0)

	res, err := CheckAIGeneration(testUserID)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "ai_generations_per_day", res.Feature)
	assert.Equal(t, 3, res.Limit)
	assert.Equal(t, 3, res.Current)
}

func TestCheckAIGeneration_FreeUnderLimit_Allowed(t *testing.T) {
	mock := withMockDB(t)
	expectGetUserPlanContext(t, mock, types.PlanFree, 2, 0, 0)

	res, err := CheckAIGeneration(testUserID)
	require.NoError(t, err)
	assert.Nil(t, res)
}

func TestCheckAIGeneration_Paid_AlwaysAllowed(t *testing.T) {
	mock := withMockDB(t)
	expectGetUserPlanContext(t, mock, types.PlanPaid, 9999, 0, 0)

	res, err := CheckAIGeneration(testUserID)
	require.NoError(t, err)
	assert.Nil(t, res)
}

// Roadmap Anchors are Pro-only (drserver#130): a free owner is blocked even
// with no Anchor yet, with limit 0 / current 0.
func TestCheckCreateRoadmapAnchor_Free_Blocked(t *testing.T) {
	mock := withMockDB(t)
	now := time.Now().UTC()
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(entitlementRow(types.PlanFree, 0, now))
	expectWhitelistEmailLookup(mock)

	res, err := CheckCreateRoadmapAnchor(testUserID)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "plan_limit", res.Code)
	assert.Equal(t, "roadmap_anchors", res.Feature)
	assert.Equal(t, 0, res.Limit)
	assert.Equal(t, 0, res.Current)
	assert.Equal(t, "Anchors are a Pro feature. Start your free trial to add an Anchor.", res.Message)
}

func TestCheckCreateRoadmapAnchor_Paid_Allowed(t *testing.T) {
	mock := withMockDB(t)
	now := time.Now().UTC()
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(entitlementRow(types.PlanPaid, 0, now))

	res, err := CheckCreateRoadmapAnchor(testUserID)
	require.NoError(t, err)
	assert.Nil(t, res)
}

func TestCheckCreateHabitAnchor_FreeAlwaysBlocked(t *testing.T) {
	mock := withMockDB(t)
	now := time.Now().UTC()
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(entitlementRow(types.PlanFree, 0, now))
	expectWhitelistEmailLookup(mock)

	res, err := CheckCreateHabitAnchor(testUserID)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "habit_anchors", res.Feature)
	assert.Equal(t, 0, res.Limit, "habit anchors have no numeric cap on free - the feature itself is paid-only")
}

func TestCheckCreateHabitAnchor_Paid_Allowed(t *testing.T) {
	mock := withMockDB(t)
	now := time.Now().UTC()
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(entitlementRow(types.PlanPaid, 0, now))

	res, err := CheckCreateHabitAnchor(testUserID)
	require.NoError(t, err)
	assert.Nil(t, res)
}

func TestCheckPaidFeature_Free_Blocked(t *testing.T) {
	mock := withMockDB(t)
	now := time.Now().UTC()
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(entitlementRow(types.PlanFree, 0, now))
	expectWhitelistEmailLookup(mock)

	res, err := CheckPaidFeature(testUserID, types.FeatureArchive, "Archive is Pro.")
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, string(types.FeatureArchive), res.Feature)
	assert.Equal(t, "Archive is Pro.", res.Message)
}

func TestCheckPaidFeature_Paid_Allowed(t *testing.T) {
	mock := withMockDB(t)
	now := time.Now().UTC()
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(entitlementRow(types.PlanPaid, 0, now))

	res, err := CheckPaidFeature(testUserID, types.FeatureCustomReminders, "")
	require.NoError(t, err)
	assert.Nil(t, res)
}

// --- CheckRunAIRoadmap (drserver#130) -----------------------------------------

func TestCheckRunAIRoadmap(t *testing.T) {
	ai := string(types.RoadmapTypeAIGenerated)
	custom := string(types.RoadmapTypeCustomMade)
	trialing := types.EntitlementStatusTrialing

	cases := []struct {
		name    string
		roadmap types.Roadmap
		plan    string // "" = no entitlement lookup expected
		status  *string
		blocked bool
	}{
		{name: "paid owner, AI roadmap", roadmap: types.Roadmap{Type: ai}, plan: types.PlanPaid},
		{name: "trialing owner, AI roadmap", roadmap: types.Roadmap{Type: ai}, plan: types.PlanPaid, status: &trialing},
		{name: "free owner, self-built roadmap", roadmap: types.Roadmap{Type: custom}},
		{name: "free owner, legacy AI roadmap", roadmap: types.Roadmap{Type: ai, LegacyFree: true}},
		{name: "free owner, AI roadmap, not legacy", roadmap: types.Roadmap{Type: ai}, plan: types.PlanFree, blocked: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := withMockDB(t)
			if tc.plan != "" {
				mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
					WithArgs(testUserID, 1).
					WillReturnRows(sqlmock.NewRows([]string{"user_id", "plan", "status"}).
						AddRow(testUserID, tc.plan, tc.status))
				if tc.plan != types.PlanPaid {
					expectWhitelistEmailLookup(mock)
				}
			}

			res, err := CheckRunAIRoadmap(testUserID, tc.roadmap)
			require.NoError(t, err)
			if !tc.blocked {
				assert.Nil(t, res)
				return
			}
			require.NotNil(t, res)
			assert.Equal(t, "plan_limit", res.Code)
			assert.Equal(t, "ai_roadmaps", res.Feature)
			assert.Equal(t, 0, res.Limit)
			assert.Equal(t, 0, res.Current)
			assert.Equal(t, "Start your AI roadmap with Pro. Try it free for 14 days.", res.Message)
		})
	}
}

// With onlyIfStarted, an unstarted AI roadmap is a free preview: allowed
// without any entitlement lookup.
func TestCheckRunAIRoadmapByID_OnlyIfStarted_UnstartedAllowed(t *testing.T) {
	mock := withMockDB(t)
	mock.ExpectQuery(`SELECT roadmaps\.roadmap_id, roadmaps\.user_id, roadmaps\.type, roadmaps\.legacy_free, roadmaps\.start_date FROM "roadmaps" WHERE roadmaps\.roadmap_id = \$1 AND roadmaps\.user_id = \$2`).
		WithArgs("rm-1", testUserID, 1).
		WillReturnRows(sqlmock.NewRows([]string{"roadmap_id", "user_id", "type", "legacy_free", "start_date"}).
			AddRow("rm-1", testUserID, "ai_generated", false, nil))

	res, err := CheckRunAIRoadmapByID(testUserID, "rm-1", true)
	require.NoError(t, err)
	assert.Nil(t, res)
}

// A roadmap the caller doesn't own (or that doesn't exist) is let through so
// the handler's own lookup returns its usual 404.
func TestCheckRunAIRoadmapForMilestone_NotFoundAllowed(t *testing.T) {
	mock := withMockDB(t)
	mock.ExpectQuery(`FROM "roadmaps" JOIN milestones ON milestones\.roadmap_id = roadmaps\.roadmap_id WHERE milestones\.milestone_id = \$1 AND roadmaps\.user_id = \$2`).
		WithArgs("m-1", testUserID, 1).
		WillReturnRows(sqlmock.NewRows([]string{"roadmap_id"}))

	res, err := CheckRunAIRoadmapForMilestone(testUserID, "m-1", false)
	require.NoError(t, err)
	assert.Nil(t, res)
}

// --- CheckRunAIRoadmapForUpdate (PATCH /roadmaps/:id side door) ----------------

const updateGateQuery = `SELECT roadmaps\.roadmap_id, roadmaps\.user_id, roadmaps\.type, roadmaps\.legacy_free, roadmaps\.start_date, roadmaps\.completed FROM "roadmaps" WHERE roadmaps\.roadmap_id = \$1 AND roadmaps\.user_id = \$2`

func expectUpdateGateRoadmap(mock sqlmock.Sqlmock, roadmapType string, legacyFree bool, startDate *time.Time, completed bool) {
	mock.ExpectQuery(updateGateQuery).
		WithArgs("rm-1", testUserID, 1).
		WillReturnRows(sqlmock.NewRows([]string{"roadmap_id", "user_id", "type", "legacy_free", "start_date", "completed"}).
			AddRow("rm-1", testUserID, roadmapType, legacyFree, startDate, completed))
}

func expectFreeEntitlement(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "plan", "status"}).
			AddRow(testUserID, types.PlanFree, nil))
	expectWhitelistEmailLookup(mock)
}

func TestCheckRunAIRoadmapForUpdate(t *testing.T) {
	ai := string(types.RoadmapTypeAIGenerated)
	custom := string(types.RoadmapTypeCustomMade)
	started := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	other := started.AddDate(0, 0, 3)

	cases := []struct {
		name  string
		patch types.Roadmap
		// stored roadmap; lookup is false when the patch can't start or
		// complete anything, so no query at all is expected.
		lookup     bool
		storedType string
		legacy     bool
		storedDate *time.Time
		storedDone bool
		entLookup  bool
		blocked    bool
	}{
		{name: "plain edit: no queries", patch: types.Roadmap{Goal: "New goal", Days: 30}},
		{name: "start_date on unstarted AI roadmap", patch: types.Roadmap{StartDate: &started},
			lookup: true, storedType: ai, entLookup: true, blocked: true},
		{name: "completed on AI roadmap", patch: types.Roadmap{Completed: true},
			lookup: true, storedType: ai, storedDate: &started, entLookup: true, blocked: true},
		{name: "start_date moved on started AI roadmap", patch: types.Roadmap{StartDate: &other},
			lookup: true, storedType: ai, storedDate: &started, entLookup: true, blocked: true},
		{name: "echoes the stored start_date and completed: nothing changes",
			patch:  types.Roadmap{Goal: "New goal", StartDate: &started, Completed: true},
			lookup: true, storedType: ai, storedDate: &started, storedDone: true},
		{name: "legacy AI roadmap", patch: types.Roadmap{Completed: true},
			lookup: true, storedType: ai, legacy: true, storedDate: &started},
		{name: "self-built roadmap", patch: types.Roadmap{StartDate: &started},
			lookup: true, storedType: custom},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := withMockDB(t)
			if tc.lookup {
				expectUpdateGateRoadmap(mock, tc.storedType, tc.legacy, tc.storedDate, tc.storedDone)
			}
			if tc.entLookup {
				expectFreeEntitlement(mock)
			}

			res, err := CheckRunAIRoadmapForUpdate(testUserID, "rm-1", tc.patch)
			require.NoError(t, err)
			if !tc.blocked {
				assert.Nil(t, res)
				return
			}
			require.NotNil(t, res)
			assert.Equal(t, "ai_roadmaps", res.Feature)
		})
	}
}

// A roadmap the caller doesn't own is let through; the update itself 404s.
func TestCheckRunAIRoadmapForUpdate_NotFoundAllowed(t *testing.T) {
	mock := withMockDB(t)
	mock.ExpectQuery(updateGateQuery).
		WithArgs("rm-1", testUserID, 1).
		WillReturnRows(sqlmock.NewRows([]string{"roadmap_id"}))

	res, err := CheckRunAIRoadmapForUpdate(testUserID, "rm-1", types.Roadmap{Completed: true})
	require.NoError(t, err)
	assert.Nil(t, res)
}

// --- CheckCreateStartedAIRoadmap (POST /roadmaps side door) --------------------

func TestCheckCreateStartedAIRoadmap(t *testing.T) {
	ai := string(types.RoadmapTypeAIGenerated)
	started := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	t.Run("unstarted AI roadmap is free to save: no queries", func(t *testing.T) {
		withMockDB(t)
		res, err := CheckCreateStartedAIRoadmap(testUserID, types.Roadmap{Type: ai})
		require.NoError(t, err)
		assert.Nil(t, res)
	})
	t.Run("already started: blocked for a free user", func(t *testing.T) {
		mock := withMockDB(t)
		expectFreeEntitlement(mock)
		res, err := CheckCreateStartedAIRoadmap(testUserID, types.Roadmap{Type: ai, StartDate: &started})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "ai_roadmaps", res.Feature)
	})
	t.Run("legacy_free in the body is ignored", func(t *testing.T) {
		mock := withMockDB(t)
		expectFreeEntitlement(mock)
		res, err := CheckCreateStartedAIRoadmap(testUserID,
			types.Roadmap{Type: ai, Completed: true, LegacyFree: true})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "ai_roadmaps", res.Feature)
	})
}

// --- CheckCopySharedRoadmap ----------------------------------------------------

func expectSharedRoadmapType(mock sqlmock.Sqlmock, rows *sqlmock.Rows) {
	mock.ExpectQuery(`SELECT roadmap_id, type FROM "roadmaps" WHERE share_token = \$1`).
		WithArgs("tok-1", 1).
		WillReturnRows(rows)
}

// Copying a self-built roadmap is creating one: it obeys the free cap.
func TestCheckCopySharedRoadmap_SelfBuilt_AtCap_Blocked(t *testing.T) {
	mock := withMockDB(t)
	expectSharedRoadmapType(mock, sqlmock.NewRows([]string{"roadmap_id", "type"}).AddRow("rm-1", "custom_made"))
	expectGetUserPlanContext(t, mock, types.PlanFree, 0, 1, 0)

	res, err := CheckCopySharedRoadmap(testUserID, "tok-1")
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "active_roadmaps", res.Feature)
	assert.Equal(t, 1, res.Limit)
	assert.Equal(t, 1, res.Current)
}

func TestCheckCopySharedRoadmap_SelfBuilt_UnderCap_Allowed(t *testing.T) {
	mock := withMockDB(t)
	expectSharedRoadmapType(mock, sqlmock.NewRows([]string{"roadmap_id", "type"}).AddRow("rm-1", "custom_made"))
	expectGetUserPlanContext(t, mock, types.PlanFree, 0, 0, 0)

	res, err := CheckCopySharedRoadmap(testUserID, "tok-1")
	require.NoError(t, err)
	assert.Nil(t, res)
}

// AI copies don't count toward the self-built cap (no plan queries): they are
// gated when started, like any other AI roadmap.
func TestCheckCopySharedRoadmap_AIRoadmap_SkipsCap(t *testing.T) {
	mock := withMockDB(t)
	expectSharedRoadmapType(mock, sqlmock.NewRows([]string{"roadmap_id", "type"}).AddRow("rm-1", "ai_generated"))

	res, err := CheckCopySharedRoadmap(testUserID, "tok-1")
	require.NoError(t, err)
	assert.Nil(t, res)
}

// An unknown token is let through so the handler answers 404, not 402.
func TestCheckCopySharedRoadmap_UnknownToken_Allowed(t *testing.T) {
	mock := withMockDB(t)
	expectSharedRoadmapType(mock, sqlmock.NewRows([]string{"roadmap_id", "type"}))

	res, err := CheckCopySharedRoadmap(testUserID, "tok-1")
	require.NoError(t, err)
	assert.Nil(t, res)
}

// --- RoadmapOwnerHasAnchorAccess ----------------------------------------------

func TestRoadmapOwnerHasAnchorAccess(t *testing.T) {
	cases := []struct {
		name   string
		legacy bool
		plan   string
		want   bool
	}{
		{name: "legacy roadmap, lapsed owner", legacy: true, want: true},
		{name: "paid owner", plan: types.PlanPaid, want: true},
		{name: "lapsed owner, not legacy", plan: types.PlanFree, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := withMockDB(t)
			mock.ExpectQuery(`SELECT roadmap_id, user_id, legacy_free FROM "roadmaps" WHERE roadmap_id = \$1`).
				WithArgs("rm-1", 1).
				WillReturnRows(sqlmock.NewRows([]string{"roadmap_id", "user_id", "legacy_free"}).
					AddRow("rm-1", testUserID, tc.legacy))
			if !tc.legacy {
				mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
					WithArgs(testUserID, 1).
					WillReturnRows(entitlementRow(tc.plan, 0, time.Now().UTC()))
				if tc.plan != types.PlanPaid {
					expectWhitelistEmailLookup(mock)
				}
			}

			got, err := RoadmapOwnerHasAnchorAccess("rm-1")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestAnchorOwnerActiveSQL_CoversLegacyPaidAndWhitelist(t *testing.T) {
	expr, args := AnchorOwnerActiveSQL("r")
	assert.Contains(t, expr, "r.legacy_free")
	assert.Contains(t, expr, "ent.user_id = r.user_id AND ent.plan = 'paid'")
	assert.Contains(t, expr, "owner_u.user_id = r.user_id")
	require.Len(t, args, 1)
	assert.Equal(t, types.ProWhitelistDomains(), args[0])
}
