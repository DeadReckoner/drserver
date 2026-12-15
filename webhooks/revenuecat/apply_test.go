package revenuecat

import (
	"database/sql/driver"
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

const (
	testUserID      = "11111111-1111-1111-1111-111111111111"
	testOrigTxnID   = "1000000099999999"
	testEventID     = "test-event-id"
	testProductID   = "com.deadreckoner.pro.monthly"
	testSubAppleSrc = "apple"
)

func newDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	sqlDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	gormDB, err := gorm.Open(postgres.New(postgres.Config{
		Conn:                 sqlDB,
		PreferSimpleProtocol: true,
	}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("unmet sqlmock expectations: %v", err)
		}
		_ = sqlDB.Close()
	})
	return gormDB, mock
}

// entitlementsRow returns the SELECT * FROM entitlements payload used by the
// pre-flight read in Apply. The applier only inspects updated_at for stale
// detection so the other fields can be zero.
func entitlementsRow(updatedAt time.Time) *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"user_id", "plan", "source", "status",
		"current_period_start", "current_period_end", "trial_ends_at", "cancelled_at",
		"provider_customer_id", "provider_subscription_id", "product_id",
		"ai_generations_used", "ai_generations_period_start",
		"created_at", "updated_at",
	}).AddRow(
		testUserID, "free", "default", nil,
		nil, nil, nil, nil,
		nil, nil, nil,
		0, time.Now(),
		time.Now(), updatedAt,
	)
}

func expectPreflightRead(mock sqlmock.Sqlmock, updatedAt time.Time) {
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(entitlementsRow(updatedAt))
}

// --- ResolveUserID -----------------------------------------------------------

func TestResolveUserID_DirectMatch(t *testing.T) {
	got := ResolveUserID(Event{AppUserID: testUserID})
	assert.Equal(t, testUserID, got)
}

func TestResolveUserID_AnonymousFallsBackToAlias(t *testing.T) {
	got := ResolveUserID(Event{
		AppUserID: "$RCAnonymousID:abc",
		Aliases:   []string{testUserID},
	})
	assert.Equal(t, testUserID, got)
}

func TestResolveUserID_NoneValid(t *testing.T) {
	got := ResolveUserID(Event{
		AppUserID: "anonymous",
		Aliases:   []string{"also-not-a-uuid"},
	})
	assert.Empty(t, got)
}

// --- touchesProEntitlement ---------------------------------------------------

func TestTouchesProEntitlement(t *testing.T) {
	tests := []struct {
		name string
		env  string
		evt  Event
		want bool
	}{
		{"default: RC project identifier", "", Event{EntitlementIDs: []string{"Dead Reckoner Pro"}}, true},
		{"default: singular RC project identifier", "", Event{EntitlementID: "Dead Reckoner Pro"}, true},
		{"default: singular pro", "", Event{EntitlementID: "pro"}, true},
		{"default: plural contains pro", "", Event{EntitlementIDs: []string{"pro", "beta"}}, true},
		{"default: empty (legacy)", "", Event{}, true},
		{"default: non-pro only", "", Event{EntitlementID: "beta"}, false},
		{"default: case-sensitive", "", Event{EntitlementIDs: []string{"dead reckoner pro"}}, false},
		{"env: single id", "Gold", Event{EntitlementIDs: []string{"Gold"}}, true},
		{"env: replaces defaults", "Gold", Event{EntitlementIDs: []string{"pro"}}, false},
		{"env: list with spaces", " Gold , Dead Reckoner Pro ", Event{EntitlementIDs: []string{"Dead Reckoner Pro"}}, true},
		{"env: only separators falls back to defaults", " , ", Event{EntitlementIDs: []string{"Dead Reckoner Pro"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(ProEntitlementEnvVar, tt.env)
			assert.Equal(t, tt.want, touchesProEntitlement(tt.evt))
			assert.Equal(t, !tt.want, IsUnrecognisedEntitlement(tt.evt))
		})
	}
}

func TestProEntitlementIDs(t *testing.T) {
	t.Setenv(ProEntitlementEnvVar, "")
	assert.Equal(t, []string{"Dead Reckoner Pro", "pro"}, ProEntitlementIDs())

	t.Setenv(ProEntitlementEnvVar, "Dead Reckoner Pro, pro ,,legacy")
	assert.Equal(t, []string{"Dead Reckoner Pro", "pro", "legacy"}, ProEntitlementIDs())
}

// --- MapStoreToSource --------------------------------------------------------

func TestMapStoreToSource(t *testing.T) {
	cases := map[string]string{
		StoreAppStore:    "apple",
		StoreMacAppStore: "apple",
		StorePlayStore:   "google",
		StoreAmazon:      "google",
		StoreStripe:      "stripe",
		StorePromotional: "comp",
		"BOGUS":          "",
		"":               "",
	}
	for in, want := range cases {
		assert.Equalf(t, want, MapStoreToSource(in), "MapStoreToSource(%q)", in)
	}
}

// --- Apply: per-event-type ---------------------------------------------------

func TestApply_InitialPurchase_Trial(t *testing.T) {
	db, mock := newDB(t)
	staleTime := time.Now().Add(-1 * time.Hour)
	expectPreflightRead(mock, staleTime)
	mock.ExpectBegin()
	// A new trial clears trial_reminder_sent_at so it gets its own
	// "trial ends in 2 days" push (drserver#130).
	mock.ExpectExec(`UPDATE "entitlements" SET .*"trial_reminder_sent_at"=`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	evt := Event{
		ID:                    testEventID,
		Type:                  EventTypeInitialPurchase,
		AppUserID:             testUserID,
		Store:                 StoreAppStore,
		ProductID:             testProductID,
		PeriodType:            PeriodTypeTrial,
		EventTimestampMs:      time.Now().UnixMilli(),
		PurchasedAtMs:         time.Now().UnixMilli(),
		ExpirationAtMs:        time.Now().Add(7 * 24 * time.Hour).UnixMilli(),
		EntitlementIDs:        []string{"pro"},
		OriginalTransactionID: testOrigTxnID,
	}

	status, err := Apply(db, evt)
	assert.Equal(t, ApplyStatusApplied, status)
	assert.NoError(t, err)
}

// argRecorder is a sqlmock.Argument that accepts anything and remembers what
// it saw, so a test can assert on UPDATE values without depending on the
// column order Gorm picks.
type argRecorder struct{ seen *[]driver.Value }

func (a argRecorder) Match(v driver.Value) bool {
	*a.seen = append(*a.seen, v)
	return true
}

func anyArgs(n int, seen *[]driver.Value) []driver.Value {
	out := make([]driver.Value, n)
	for i := range out {
		out[i] = argRecorder{seen: seen}
	}
	return out
}

// Regression for drserver#139: the RC project's entitlement identifier is
// "Dead Reckoner Pro", not "pro". A trial INITIAL_PURCHASE carrying it must
// unlock Pro (plan=paid, status=trialing).
func TestApply_InitialPurchase_Trial_DeadReckonerProEntitlement(t *testing.T) {
	t.Setenv(ProEntitlementEnvVar, "")
	db, mock := newDB(t)
	expectPreflightRead(mock, time.Now().Add(-1*time.Hour))

	var seen []driver.Value
	mock.ExpectBegin()
	// 11 SET columns (incl. trial_reminder_sent_at) + updated_at + user_id.
	mock.ExpectExec(`UPDATE "entitlements" SET .*"plan"=.*"status"=`).
		WithArgs(anyArgs(13, &seen)...).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	evt := Event{
		ID:                    "2DFE268F-5615-4C4A-8957-83BD7E1DB86C",
		Type:                  EventTypeInitialPurchase,
		AppUserID:             testUserID,
		Store:                 StoreAppStore,
		Environment:           "SANDBOX",
		ProductID:             testProductID,
		PeriodType:            PeriodTypeTrial,
		EventTimestampMs:      time.Now().UnixMilli(),
		PurchasedAtMs:         time.Now().UnixMilli(),
		ExpirationAtMs:        time.Now().Add(7 * 24 * time.Hour).UnixMilli(),
		EntitlementIDs:        []string{"Dead Reckoner Pro"},
		OriginalTransactionID: testOrigTxnID,
	}

	status, err := Apply(db, evt)
	require.NoError(t, err)
	assert.Equal(t, ApplyStatusApplied, status)
	assert.Contains(t, seen, driver.Value(types.PlanPaid))
	assert.Contains(t, seen, driver.Value("trialing"))
}

func TestApply_UnrelatedEntitlement_StillNoop(t *testing.T) {
	t.Setenv(ProEntitlementEnvVar, "")
	db, _ := newDB(t) // no DB calls expected

	evt := Event{
		ID:             testEventID,
		Type:           EventTypeInitialPurchase,
		AppUserID:      testUserID,
		Store:          StoreAppStore,
		PeriodType:     PeriodTypeTrial,
		EntitlementIDs: []string{"Dead Reckoner Plus"},
	}
	status, err := Apply(db, evt)
	assert.NoError(t, err)
	assert.Equal(t, ApplyStatusNoopUnknown, status)
}

// Replay ignores entitlements.updated_at: by the time a dropped event is
// replayed, unrelated writes (AI usage counters, reminders) will have bumped it.
func TestReplay_SkipsUpdatedAtStaleCheck(t *testing.T) {
	db, mock := newDB(t)
	expectPreflightRead(mock, time.Now()) // newer than the event
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE "entitlements" SET`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	evt := Event{
		ID:               testEventID,
		Type:             EventTypeInitialPurchase,
		AppUserID:        testUserID,
		Store:            StoreAppStore,
		PeriodType:       PeriodTypeTrial,
		EventTimestampMs: time.Now().Add(-24 * time.Hour).UnixMilli(),
		ExpirationAtMs:   time.Now().Add(6 * 24 * time.Hour).UnixMilli(),
		EntitlementIDs:   []string{"Dead Reckoner Pro"},
	}
	status, err := Replay(db, evt)
	require.NoError(t, err)
	assert.Equal(t, ApplyStatusApplied, status)
}

func TestApply_Renewal(t *testing.T) {
	db, mock := newDB(t)
	expectPreflightRead(mock, time.Now().Add(-1*time.Hour))
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE "entitlements" SET`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	evt := Event{
		ID:                    testEventID,
		Type:                  EventTypeRenewal,
		AppUserID:             testUserID,
		Store:                 StorePlayStore,
		ProductID:             testProductID,
		PeriodType:            PeriodTypeNormal,
		EventTimestampMs:      time.Now().UnixMilli(),
		EntitlementIDs:        []string{"pro"},
		OriginalTransactionID: testOrigTxnID,
		IsTrialConversion:     true,
	}

	status, _ := Apply(db, evt)
	assert.Equal(t, ApplyStatusApplied, status)
}

func TestApply_Cancellation_KeepsAccessUntilPeriodEnd(t *testing.T) {
	db, mock := newDB(t)
	expectPreflightRead(mock, time.Now().Add(-1*time.Hour))
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE "entitlements" SET`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	evt := Event{
		ID:               testEventID,
		Type:             EventTypeCancellation,
		AppUserID:        testUserID,
		Store:            StoreAppStore,
		EventTimestampMs: time.Now().UnixMilli(),
		EntitlementIDs:   []string{"pro"},
	}
	status, _ := Apply(db, evt)
	assert.Equal(t, ApplyStatusApplied, status)
}

// entitlementsRowWithTrial is the pre-flight row of a subscription whose
// free trial ends at trialEndsAt (nil for none) and that the user cancelled.
func entitlementsRowWithTrial(updatedAt time.Time, trialEndsAt *time.Time) *sqlmock.Rows {
	cancelledAt := updatedAt
	return sqlmock.NewRows([]string{
		"user_id", "plan", "source", "status",
		"trial_ends_at", "cancelled_at", "updated_at",
	}).AddRow(
		testUserID, "paid", "apple", "cancelled",
		trialEndsAt, cancelledAt, updatedAt,
	)
}

// A trial that was cancelled and then turned back on must return to
// "trialing": the trial reminder job only looks at trialing rows, so "active"
// would mean the user is charged without the promised 2-day notice.
func TestApply_Uncancellation_DuringTrial_BackToTrialing(t *testing.T) {
	db, mock := newDB(t)
	trialEnds := time.Now().Add(5 * 24 * time.Hour)
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(entitlementsRowWithTrial(time.Now().Add(-1*time.Hour), &trialEnds))
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE "entitlements" SET "cancelled_at"=\$1,"status"=\$2,"updated_at"=\$3 WHERE user_id = \$4`).
		WithArgs(nil, "trialing", sqlmock.AnyArg(), testUserID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	status, err := Apply(db, Event{
		ID:               testEventID,
		Type:             EventTypeUncancellation,
		AppUserID:        testUserID,
		Store:            StoreAppStore,
		PeriodType:       PeriodTypeTrial,
		EventTimestampMs: time.Now().UnixMilli(),
		EntitlementIDs:   []string{"pro"},
	})
	assert.NoError(t, err)
	assert.Equal(t, ApplyStatusApplied, status)
}

func TestApply_Uncancellation_PaidPeriod_Active(t *testing.T) {
	db, mock := newDB(t)
	mock.ExpectQuery(`SELECT \* FROM "entitlements" WHERE user_id = \$1`).
		WithArgs(testUserID, 1).
		WillReturnRows(entitlementsRowWithTrial(time.Now().Add(-1*time.Hour), nil))
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE "entitlements" SET "cancelled_at"=\$1,"status"=\$2,"updated_at"=\$3 WHERE user_id = \$4`).
		WithArgs(nil, "active", sqlmock.AnyArg(), testUserID).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	status, err := Apply(db, Event{
		ID:               testEventID,
		Type:             EventTypeUncancellation,
		AppUserID:        testUserID,
		Store:            StoreAppStore,
		PeriodType:       PeriodTypeNormal,
		EventTimestampMs: time.Now().UnixMilli(),
		EntitlementIDs:   []string{"pro"},
	})
	assert.NoError(t, err)
	assert.Equal(t, ApplyStatusApplied, status)
}

func TestUncancelledStatus(t *testing.T) {
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	evt := Event{EventTimestampMs: at.UnixMilli()}
	future := at.Add(48 * time.Hour)
	past := at.Add(-time.Minute)

	assert.Equal(t, "trialing", uncancelledStatus(types.Entitlement{TrialEndsAt: &future}, evt),
		"trial still running")
	assert.Equal(t, "active", uncancelledStatus(types.Entitlement{TrialEndsAt: &past}, evt),
		"a trial end already behind the event is not a trial any more")
	assert.Equal(t, "active", uncancelledStatus(types.Entitlement{}, evt),
		"no trial on record")
}

func TestApply_Expiration_DowngradesToFree(t *testing.T) {
	db, mock := newDB(t)
	expectPreflightRead(mock, time.Now().Add(-1*time.Hour))
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE "entitlements" SET`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	evt := Event{
		ID:               testEventID,
		Type:             EventTypeExpiration,
		AppUserID:        testUserID,
		Store:            StoreAppStore,
		EventTimestampMs: time.Now().UnixMilli(),
		EntitlementIDs:   []string{"pro"},
	}
	status, _ := Apply(db, evt)
	assert.Equal(t, ApplyStatusApplied, status)
}

func TestApply_Refund_ImmediateDowngrade(t *testing.T) {
	db, mock := newDB(t)
	expectPreflightRead(mock, time.Now().Add(-1*time.Hour))
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE "entitlements" SET`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	evt := Event{
		ID:               testEventID,
		Type:             EventTypeRefund,
		AppUserID:        testUserID,
		Store:            StoreAppStore,
		EventTimestampMs: time.Now().UnixMilli(),
		EntitlementIDs:   []string{"pro"},
	}
	status, _ := Apply(db, evt)
	assert.Equal(t, ApplyStatusApplied, status)
}

func TestApply_BillingIssue_StaysPaid_Grace(t *testing.T) {
	db, mock := newDB(t)
	expectPreflightRead(mock, time.Now().Add(-1*time.Hour))
	mock.ExpectBegin()
	mock.ExpectExec(`UPDATE "entitlements" SET`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	evt := Event{
		ID:               testEventID,
		Type:             EventTypeBillingIssue,
		AppUserID:        testUserID,
		Store:            StoreAppStore,
		EventTimestampMs: time.Now().UnixMilli(),
		EntitlementIDs:   []string{"pro"},
	}
	status, _ := Apply(db, evt)
	assert.Equal(t, ApplyStatusApplied, status)
}

func TestApply_StaleEvent_Skipped(t *testing.T) {
	db, mock := newDB(t)
	// updated_at is in the future relative to the event.
	expectPreflightRead(mock, time.Now().Add(1*time.Hour))

	evt := Event{
		ID:               testEventID,
		Type:             EventTypeExpiration,
		AppUserID:        testUserID,
		Store:            StoreAppStore,
		EventTimestampMs: time.Now().UnixMilli(), // older than the row
		EntitlementIDs:   []string{"pro"},
	}
	status, _ := Apply(db, evt)
	assert.Equal(t, ApplyStatusNoopStale, status)
}

func TestApply_UnmappedUser(t *testing.T) {
	db, _ := newDB(t)
	evt := Event{
		ID:             testEventID,
		Type:           EventTypeInitialPurchase,
		AppUserID:      "$RCAnonymousID:abc",
		Store:          StoreAppStore,
		EntitlementIDs: []string{"pro"},
	}
	status, _ := Apply(db, evt)
	assert.Equal(t, ApplyStatusNoopUnmapped, status)
}

func TestApply_UnknownEventType_Noop(t *testing.T) {
	db, mock := newDB(t)
	expectPreflightRead(mock, time.Now().Add(-1*time.Hour))

	evt := Event{
		ID:               testEventID,
		Type:             "SOME_BRAND_NEW_TYPE",
		AppUserID:        testUserID,
		Store:            StoreAppStore,
		EventTimestampMs: time.Now().UnixMilli(),
		EntitlementIDs:   []string{"pro"},
	}
	status, _ := Apply(db, evt)
	assert.Equal(t, ApplyStatusNoopUnknown, status)
}

func TestApply_NonProEntitlement_Noop(t *testing.T) {
	db, _ := newDB(t)

	evt := Event{
		ID:             testEventID,
		Type:           EventTypeInitialPurchase,
		AppUserID:      testUserID,
		Store:          StoreAppStore,
		EntitlementIDs: []string{"beta_program"},
	}
	status, _ := Apply(db, evt)
	assert.Equal(t, ApplyStatusNoopUnknown, status)
}

func TestApply_UnknownStore_Error(t *testing.T) {
	db, _ := newDB(t)

	evt := Event{
		ID:             testEventID,
		Type:           EventTypeInitialPurchase,
		AppUserID:      testUserID,
		Store:          "MYSTERY_STORE",
		EntitlementIDs: []string{"pro"},
	}
	status, applyErr := Apply(db, evt)
	assert.Equal(t, ApplyStatusNoopUnknown, status)
	assert.Error(t, applyErr, "unknown store should bubble an error for logging")
}
