package database

import (
	"errors"

	"dr/server/types"

	"gorm.io/gorm"
)

// Plan gating helpers. Each Check* function returns nil if the user is
// allowed to perform the action, or a *types.PlanLimitError describing the
// block.
//
// Callers should already have validated user_id and the existence of any
// resource being acted upon; plan checks run AFTER auth and BEFORE business
// logic. These functions use the package-global *gorm.DB; tests swap it via
// SetDBForTest.
//
// All helpers tolerate a missing entitlement row by treating the user as free
// (GetEntitlement lazily creates one).

// CheckCreateRoadmap blocks free users at the active-roadmap cap. Only
// self-built (custom_made) roadmaps count toward it; AI roadmaps are gated
// when they're started (CheckRunAIRoadmap).
func CheckCreateRoadmap(userID string) (*types.PlanLimitError, error) {
	ctx, err := GetUserPlanContext(userID)
	if err != nil {
		return nil, err
	}
	if ctx.Entitlement.IsPaid() {
		return nil, nil
	}
	limit := types.FreeLimits.ActiveRoadmaps
	if ctx.ActiveRoadmapCount >= limit {
		return &types.PlanLimitError{
			Code:    "plan_limit",
			Feature: "active_roadmaps",
			Limit:   limit,
			Current: ctx.ActiveRoadmapCount,
			Message: "Free users can have 1 roadmap they build themselves. Upgrade for unlimited roadmaps and AI roadmaps.",
		}, nil
	}
	return nil, nil
}

// CheckCreateHabit blocks free users at the active-habit cap.
func CheckCreateHabit(userID string) (*types.PlanLimitError, error) {
	ctx, err := GetUserPlanContext(userID)
	if err != nil {
		return nil, err
	}
	if ctx.Entitlement.IsPaid() {
		return nil, nil
	}
	limit := types.FreeLimits.ActiveHabits
	if ctx.ActiveHabitCount >= limit {
		return &types.PlanLimitError{
			Code:    "plan_limit",
			Feature: "active_habits",
			Limit:   limit,
			Current: ctx.ActiveHabitCount,
			Message: "Free users can track up to 2 active habits. Upgrade for unlimited habits.",
		}, nil
	}
	return nil, nil
}

// CheckCreateRoadmapAnchor blocks free users from adding an Anchor to their
// own roadmap: roadmap Anchors are Pro-only (drserver#130). Being an Anchor
// for someone else stays free, and roadmaps that already had an Anchor before
// the release are covered by legacy_free (see RoadmapOwnerHasAnchorAccess).
func CheckCreateRoadmapAnchor(userID string) (*types.PlanLimitError, error) {
	ent, err := GetEntitlement(userID)
	if err != nil {
		return nil, err
	}
	if ent.IsPaid() {
		return nil, nil
	}
	return &types.PlanLimitError{
		Code:    "plan_limit",
		Feature: "roadmap_anchors",
		Limit:   types.FreeLimits.AnchorsPerRoadmap,
		Current: 0,
		Message: "Anchors are a Pro feature. Start your free trial to add an Anchor.",
	}, nil
}

// CheckCreateHabitAnchor blocks free users entirely from habit anchors -
// the free tier only allows anchors on roadmaps, not habits.
func CheckCreateHabitAnchor(userID string) (*types.PlanLimitError, error) {
	ent, err := GetEntitlement(userID)
	if err != nil {
		return nil, err
	}
	if ent.IsPaid() {
		return nil, nil
	}
	return &types.PlanLimitError{
		Code:    "plan_limit",
		Feature: "habit_anchors",
		Limit:   0,
		Current: 0,
		Message: "Habit anchors are available with Pro. Upgrade to add anchors to your habits.",
	}, nil
}

// CheckAIGeneration blocks free users at the daily AI generation cap
// (drmobile#183: 3/day instead of a monthly allowance, so a free user is
// never locked out for weeks). Does NOT increment the counter - call
// IncrementAIGenerations after the generation actually succeeds.
func CheckAIGeneration(userID string) (*types.PlanLimitError, error) {
	ctx, err := GetUserPlanContext(userID)
	if err != nil {
		return nil, err
	}
	if ctx.Entitlement.IsPaid() {
		return nil, nil
	}
	limit := types.FreeLimits.AIGenerationsPerDay
	if ctx.Entitlement.AIGenerationsUsed >= limit {
		return &types.PlanLimitError{
			Code:    "plan_limit",
			Feature: "ai_generations_per_day",
			Limit:   limit,
			Current: ctx.Entitlement.AIGenerationsUsed,
			Message: "You've used your free AI generations for today. Upgrade for unlimited AI roadmaps, or try again tomorrow.",
		}, nil
	}
	return nil, nil
}

// CheckPaidFeature blocks free users from a boolean-gated paid feature. Use
// this for features that have no numeric limit (custom reminders, archive,
// weekly review, etc).
func CheckPaidFeature(userID string, feature types.FeatureKey, message string) (*types.PlanLimitError, error) {
	ent, err := GetEntitlement(userID)
	if err != nil {
		return nil, err
	}
	if ent.CanUseFeature(feature) {
		return nil, nil
	}
	if message == "" {
		message = "This feature is available with Pro."
	}
	return &types.PlanLimitError{
		Code:    "plan_limit",
		Feature: string(feature),
		Limit:   0,
		Current: 0,
		Message: message,
	}, nil
}

// aiRoadmapsMessage is the 402 copy for running an AI roadmap without Pro.
const aiRoadmapsMessage = "Start your AI roadmap with Pro. Try it free for 14 days."

// CheckRunAIRoadmap blocks a free owner from RUNNING an AI-generated roadmap
// (drserver#130). Generating and previewing one stays free. Allowed when the
// owner is paid (trial users are paid), when the roadmap is self-built, or
// when it is a legacy_free roadmap started before the release.
//
// userID must be the roadmap OWNER's id.
func CheckRunAIRoadmap(userID string, roadmap types.Roadmap) (*types.PlanLimitError, error) {
	// Cheap roadmap-only checks first so self-built and legacy roadmaps never
	// pay for the entitlement lookup.
	if roadmap.Type != string(types.RoadmapTypeAIGenerated) || roadmap.LegacyFree {
		return nil, nil
	}
	ent, err := GetEntitlement(userID)
	if err != nil {
		return nil, err
	}
	if ent.IsPaid() {
		return nil, nil
	}
	return &types.PlanLimitError{
		Code:    "plan_limit",
		Feature: string(types.FeatureAIRoadmaps),
		Limit:   0,
		Current: 0,
		Message: aiRoadmapsMessage,
	}, nil
}

// roadmapGateColumns is the narrow column set the run gate needs.
const roadmapGateColumns = "roadmaps.roadmap_id, roadmaps.user_id, roadmaps.type, roadmaps.legacy_free, roadmaps.start_date"

// checkRunAIRoadmapRow applies CheckRunAIRoadmap to a roadmap row loaded by
// one of the lookups below. A missing row is allowed through: the handler's
// own lookup will produce the usual 404 (or treat the target as standalone).
func checkRunAIRoadmapRow(userID string, q *gorm.DB, onlyIfStarted bool) (*types.PlanLimitError, error) {
	var rm types.Roadmap
	err := q.Select(roadmapGateColumns).Take(&rm).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if onlyIfStarted && rm.StartDate == nil {
		return nil, nil
	}
	return CheckRunAIRoadmap(userID, rm)
}

// CheckRunAIRoadmapByID loads the caller's roadmap and applies
// CheckRunAIRoadmap. With onlyIfStarted, unstarted roadmaps are allowed
// (editing a preview is free; running it is not).
func CheckRunAIRoadmapByID(userID, roadmapID string, onlyIfStarted bool) (*types.PlanLimitError, error) {
	q := db.Model(&types.Roadmap{}).
		Where("roadmaps.roadmap_id = ? AND roadmaps.user_id = ?", roadmapID, userID)
	return checkRunAIRoadmapRow(userID, q, onlyIfStarted)
}

// CheckRunAIRoadmapForMilestone applies CheckRunAIRoadmap to the roadmap that
// owns the given milestone.
func CheckRunAIRoadmapForMilestone(userID, milestoneID string, onlyIfStarted bool) (*types.PlanLimitError, error) {
	if milestoneID == "" {
		return nil, nil
	}
	q := db.Model(&types.Roadmap{}).
		Joins("JOIN milestones ON milestones.roadmap_id = roadmaps.roadmap_id").
		Where("milestones.milestone_id = ? AND roadmaps.user_id = ?", milestoneID, userID)
	return checkRunAIRoadmapRow(userID, q, onlyIfStarted)
}

// CheckRunAIRoadmapForTask applies CheckRunAIRoadmap to the roadmap that owns
// the given task through its milestone. Standalone tasks (no milestone) and
// habit tasks never match the join, so they are never gated.
func CheckRunAIRoadmapForTask(userID, taskID string) (*types.PlanLimitError, error) {
	if taskID == "" {
		return nil, nil
	}
	q := db.Model(&types.Roadmap{}).
		Joins("JOIN milestones ON milestones.roadmap_id = roadmaps.roadmap_id").
		Joins("JOIN tasks ON tasks.milestone_id = milestones.milestone_id").
		Where("tasks.task_id = ? AND roadmaps.user_id = ?", taskID, userID)
	return checkRunAIRoadmapRow(userID, q, false)
}

// CheckRunAIRoadmapForUpdate guards the generic roadmap update
// (PATCH /roadmaps/:id), which writes start_date and completed straight from
// the request body. Starting, re-dating or completing an AI roadmap that way
// is running it, so it goes through CheckRunAIRoadmap exactly like
// PUT /start. Edits that leave both fields alone (goal, description, days)
// are never gated, whatever the plan.
//
// The comparison mirrors UpdateRoadmap: start_date is only written when the
// patch carries a value that differs from the stored one. Un-completing is
// not gated; it is not a run, and the app's edit form omits "completed".
func CheckRunAIRoadmapForUpdate(userID, roadmapID string, patch types.Roadmap) (*types.PlanLimitError, error) {
	if patch.StartDate == nil && !patch.Completed {
		return nil, nil
	}
	var rm types.Roadmap
	err := db.Model(&types.Roadmap{}).
		Select(roadmapGateColumns+", roadmaps.completed").
		Where("roadmaps.roadmap_id = ? AND roadmaps.user_id = ?", roadmapID, userID).
		Take(&rm).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	setsStart := patch.StartDate != nil &&
		(rm.StartDate == nil || !patch.StartDate.Equal(*rm.StartDate))
	completes := patch.Completed && !rm.Completed
	if !setsStart && !completes {
		return nil, nil
	}
	return CheckRunAIRoadmap(userID, rm)
}

// CheckCreateStartedAIRoadmap guards POST /roadmaps against saving an AI
// roadmap that is already started or completed: the create body is stored as
// sent, so without this a free user could skip PUT /start altogether. The app
// never sends either field on create. legacy_free is server-owned, so it is
// ignored here whatever the body says.
func CheckCreateStartedAIRoadmap(userID string, body types.Roadmap) (*types.PlanLimitError, error) {
	if body.StartDate == nil && !body.Completed {
		return nil, nil
	}
	body.LegacyFree = false
	return CheckRunAIRoadmap(userID, body)
}

// CheckCopySharedRoadmap is the plan check for copying a shared roadmap into
// the caller's account. The copy keeps the original's type, so it follows the
// same rule as POST /roadmaps: a self-built copy counts toward the free cap
// (CheckCreateRoadmap), while an AI copy is free to save and gated when it is
// started. An unknown token is allowed through so the handler returns its
// usual 404.
func CheckCopySharedRoadmap(userID, shareToken string) (*types.PlanLimitError, error) {
	var rm types.Roadmap
	err := db.Model(&types.Roadmap{}).
		Select("roadmap_id, type").
		Where("share_token = ?", shareToken).
		Take(&rm).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if rm.Type == string(types.RoadmapTypeAIGenerated) {
		return nil, nil
	}
	return CheckCreateRoadmap(userID)
}

// CheckRestoreRoadmap is the plan check for restoring an archived roadmap.
// AI roadmaps skip the self-built cap (running them is gated separately);
// everything else goes through CheckCreateRoadmap.
func CheckRestoreRoadmap(userID, roadmapID string) (*types.PlanLimitError, error) {
	var rm types.Roadmap
	err := db.Model(&types.Roadmap{}).
		Select("roadmap_id, type").
		Where("roadmap_id = ? AND user_id = ?", roadmapID, userID).
		Take(&rm).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if err == nil && rm.Type == string(types.RoadmapTypeAIGenerated) {
		return nil, nil
	}
	return CheckCreateRoadmap(userID)
}

// RoadmapOwnerHasAnchorAccess reports whether Anchor features on a roadmap are
// active: the roadmap is legacy_free, or its owner is paid (trial included).
// Used to refuse anchor-request acceptance and nudges for lapsed owners and
// to skip anchor notifications about their roadmaps. The anchor_id itself is
// kept so the Anchor comes back when the owner resubscribes.
//
// A missing roadmap returns true so callers fall through to their own 404.
func RoadmapOwnerHasAnchorAccess(roadmapID string) (bool, error) {
	var rm types.Roadmap
	err := db.Model(&types.Roadmap{}).
		Select("roadmap_id, user_id, legacy_free").
		Where("roadmap_id = ?", roadmapID).
		Take(&rm).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if rm.LegacyFree {
		return true, nil
	}
	ent, err := GetEntitlement(rm.UserID)
	if err != nil {
		return false, err
	}
	return ent.IsPaid(), nil
}

// AnchorRequestOwnerNeedsPro reports whether accepting the given anchor
// request must be refused because the roadmap's owner is no longer Pro (e.g.
// the request was sent during a trial that has since ended). Only roadmap
// requests that the caller could otherwise accept are considered; anything
// else returns false so AcceptAnchorRequest produces its usual error.
func AnchorRequestOwnerNeedsPro(requestID, callerID string) (bool, error) {
	var req types.AnchorRequest
	err := db.Where("request_id = ?", requestID).Take(&req).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if req.AnchorID != callerID || req.Status != "pending" ||
		req.TargetType == types.TargetTypeHabit || req.RoadmapID == nil {
		return false, nil
	}
	ok, err := RoadmapOwnerHasAnchorAccess(*req.RoadmapID)
	if err != nil {
		return false, err
	}
	return !ok, nil
}

// AnchorOwnerActiveSQL returns a SQL boolean expression, over the roadmaps
// alias given, that is true when Anchor features on that roadmap are active:
// the roadmap is legacy_free, or its owner is paid. It mirrors
// RoadmapOwnerHasAnchorAccess for set-based notification queries, including
// the Pro email-domain whitelist overlay (which lives outside the
// entitlements table). Pass the returned args alongside the query.
func AnchorOwnerActiveSQL(alias string) (string, []any) {
	expr := "(" + alias + ".legacy_free" +
		" OR EXISTS (SELECT 1 FROM entitlements ent WHERE ent.user_id = " + alias + ".user_id AND ent.plan = '" + types.PlanPaid + "')" +
		" OR EXISTS (SELECT 1 FROM users owner_u WHERE owner_u.user_id = " + alias + ".user_id" +
		" AND lower(split_part(owner_u.email, '@', 2)) IN (?)))"
	return expr, []any{types.ProWhitelistDomains()}
}
