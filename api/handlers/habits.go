package handlers

import (
	"context"
	"dr/server/analytics"
	"dr/server/api/utils"
	"dr/server/database"
	"dr/server/log"
	"dr/server/notifications"
	"dr/server/types"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type HabitHandler struct {
	service HabitService
}

// NewHabitHandler builds a handler backed by the live database adapter.
// Tests use NewHabitHandlerWithService to inject a fake.
func NewHabitHandler(db *gorm.DB) *HabitHandler {
	return &HabitHandler{service: DBHabitService{}}
}

// NewHabitHandlerWithService is the test-friendly constructor; production
// code should use NewHabitHandler.
func NewHabitHandlerWithService(service HabitService) *HabitHandler {
	return &HabitHandler{service: service}
}

// =============================================================================
// HABIT CRUD HANDLERS
// =============================================================================

// CreateHabit creates a new habit
// POST /api/v1/habits
func (h *HabitHandler) CreateHabit(c *gin.Context) {
	ctx := c.Request.Context()

	var req types.CreateHabitRequest
	if !utils.BindJSONOrAbort(c, &req) {
		log.Warn(ctx, "CreateHabit: failed to bind JSON request")
		return
	}

	// Validate the request
	if err := req.Validate(); err != nil {
		log.Warn(ctx, "CreateHabit: validation failed", err.Error())
		utils.BadRequestResponse(c, err.Error())
		return
	}

	steps, err := types.ValidateHabitStepInputs(req.Steps)
	if err != nil {
		log.Warn(ctx, "CreateHabit: invalid steps", err.Error())
		utils.BadRequestResponse(c, err.Error())
		return
	}
	// A new habit has no steps yet, so any step_id must belong to another
	// habit.
	for _, s := range steps {
		if s.StepID != "" {
			utils.BadRequestResponse(c, types.ErrInvalidHabitStep.Error())
			return
		}
	}

	// Steps are part of the one habit: they are not counted against the
	// free-plan habit limit.
	userID := c.GetString("user_id")
	if !utils.EnforceLimit(c, func() (*types.PlanLimitError, error) {
		return database.CheckCreateHabit(userID)
	}) {
		return
	}

	// Set default start date if not provided
	startDate := time.Now()
	if req.StartDate != nil {
		startDate = *req.StartDate
	}

	// Build habit from request
	habit := types.Habit{
		Title:          req.Title,
		Description:    req.Description,
		RecurrenceType: req.RecurrenceType,
		DaysOfWeek:     req.DaysOfWeek,
		DayOfMonth:     req.DayOfMonth,
		DueDate:        req.DueDate,
		StartDate:      startDate,
		EndDate:        req.EndDate,
		Steps:          steps,
	}

	log.Info(ctx, "CreateHabit: creating habit", req.Title)

	// Create habit in database
	createdHabit, err := h.service.Create(c, habit)
	if err != nil {
		if isHabitStepValidationError(err) {
			utils.BadRequestResponse(c, err.Error())
			return
		}
		log.Error(ctx, "CreateHabit: failed to create habit", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	analytics.Emit(ctx, analytics.EventWorkItemCreated, analytics.Props(
		"work_item_id", createdHabit.HabitID,
		"item_type", analytics.ItemTypeHabit,
	))

	utils.DataResponse(c, http.StatusCreated, createdHabit)
	log.Info(ctx, "CreateHabit: habit created successfully", createdHabit.HabitID)
}

// GetHabit retrieves a single habit by ID
// GET /api/v1/habits/:habitid
func (h *HabitHandler) GetHabit(c *gin.Context) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")

	log.Info(ctx, "GetHabit: retrieving habit", habitID)

	habit := h.service.Get(c, habitID)

	// Check if habit was found (empty HabitID indicates not found)
	if habit.HabitID == "" {
		log.Warn(ctx, "GetHabit: habit not found", habitID)
		utils.NotFoundResponse(c, "Habit")
		return
	}

	utils.DataResponse(c, http.StatusOK, habit)
	log.Info(ctx, "GetHabit: habit retrieved successfully", habitID)
}

// GetHabits retrieves all habits for the user
// GET /api/v1/habits?include_archived=true
func (h *HabitHandler) GetHabits(c *gin.Context) {
	ctx := c.Request.Context()

	// Parse query parameter for including archived habits
	includeArchived := c.Query("include_archived") == "true"

	log.Info(ctx, "GetHabits: retrieving all habits", "include_archived:", includeArchived)

	habits, err := h.service.List(c, includeArchived)
	if err != nil {
		log.Error(ctx, "GetHabits: failed to retrieve habits", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	utils.DataResponse(c, http.StatusOK, habits)
	log.Info(ctx, "GetHabits: retrieved habits successfully", len(habits))
}

// GetTodaysHabits retrieves habits due today with completion status
// GET /api/v1/habits/today
func (h *HabitHandler) GetTodaysHabits(c *gin.Context) {
	ctx := c.Request.Context()

	log.Info(ctx, "GetTodaysHabits: retrieving habits for today")

	// "Today" is the user's calendar day, not the server's UTC one: a user in
	// New York at 9pm is still on today, while UTC has already rolled over and
	// would hand them tomorrow's habits (a monthly "15th" habit showed up on
	// the 14th). The mobile client now asks /habits/date/:date with its local
	// date; this keeps older builds that still call /today correct.
	//
	// ForDate takes the day as a UTC-midnight value, the same shape
	// GetHabitsForDate parses its YYYY-MM-DD param into.
	y, m, d := types.Now().In(h.service.Location(c)).Date()
	todayStart := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)

	habits, err := h.service.ForDate(c, todayStart)
	if err != nil {
		log.Error(ctx, "GetTodaysHabits: failed to retrieve habits", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	utils.DataResponse(c, http.StatusOK, habits)
	log.Info(ctx, "GetTodaysHabits: retrieved habits successfully", len(habits))
}

// GetHabitsForDate retrieves habits for a specific date
// GET /api/v1/habits/date/:date
func (h *HabitHandler) GetHabitsForDate(c *gin.Context) {
	ctx := c.Request.Context()
	dateStr := c.Param("date")

	// Parse the date parameter (expected format: YYYY-MM-DD)
	date, err := time.Parse("2006-01-02", dateStr)
	if err != nil {
		log.Warn(ctx, "GetHabitsForDate: invalid date format", dateStr)
		utils.BadRequestResponse(c, "invalid date format, use YYYY-MM-DD")
		return
	}

	log.Info(ctx, "GetHabitsForDate: retrieving habits for date", dateStr)

	habits, err := h.service.ForDate(c, date)
	if err != nil {
		log.Error(ctx, "GetHabitsForDate: failed to retrieve habits", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	utils.DataResponse(c, http.StatusOK, habits)
	log.Info(ctx, "GetHabitsForDate: retrieved habits successfully", len(habits))
}

// GetHabitsForRange retrieves habits for a date range (calendar view)
// GET /api/v1/habits/range?start=2024-01-01&end=2024-01-31
func (h *HabitHandler) GetHabitsForRange(c *gin.Context) {
	ctx := c.Request.Context()

	startStr := c.Query("start")
	endStr := c.Query("end")

	// Validate that both parameters are provided
	if startStr == "" || endStr == "" {
		log.Warn(ctx, "GetHabitsForRange: missing start or end date")
		utils.BadRequestResponse(c, "start and end dates required")
		return
	}

	// Parse start date
	startDate, err := time.Parse("2006-01-02", startStr)
	if err != nil {
		log.Warn(ctx, "GetHabitsForRange: invalid start date format", startStr)
		utils.BadRequestResponse(c, "invalid start date format, use YYYY-MM-DD")
		return
	}

	// Parse end date
	endDate, err := time.Parse("2006-01-02", endStr)
	if err != nil {
		log.Warn(ctx, "GetHabitsForRange: invalid end date format", endStr)
		utils.BadRequestResponse(c, "invalid end date format, use YYYY-MM-DD")
		return
	}

	// Limit range to 90 days to prevent excessive queries
	if endDate.Sub(startDate).Hours()/24 > 90 {
		log.Warn(ctx, "GetHabitsForRange: date range exceeds 90 days")
		utils.BadRequestResponse(c, "date range cannot exceed 90 days")
		return
	}

	log.Info(ctx, "GetHabitsForRange: retrieving habits for range", startStr, "to", endStr)

	habits, err := h.service.ForDateRange(c, startDate, endDate)
	if err != nil {
		log.Error(ctx, "GetHabitsForRange: failed to retrieve habits", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	utils.DataResponse(c, http.StatusOK, habits)
	log.Info(ctx, "GetHabitsForRange: retrieved habits successfully", len(habits), "days")
}

// UpdateHabit updates an existing habit
// PATCH /api/v1/habits/:habitid
func (h *HabitHandler) UpdateHabit(c *gin.Context) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")

	var req types.UpdateHabitRequest
	if !utils.BindJSONOrAbort(c, &req) {
		log.Warn(ctx, "UpdateHabit: failed to bind JSON request")
		return
	}

	var steps types.HabitSteps
	if req.Steps != nil {
		var err error
		if steps, err = types.ValidateHabitStepInputs(*req.Steps); err != nil {
			log.Warn(ctx, "UpdateHabit: invalid steps", err.Error())
			utils.BadRequestResponse(c, err.Error())
			return
		}
	}

	log.Info(ctx, "UpdateHabit: updating habit", habitID)

	// First, get the existing habit to preserve fields not being updated
	existingHabit := h.service.Get(c, habitID)
	if existingHabit.HabitID == "" {
		log.Warn(ctx, "UpdateHabit: habit not found", habitID)
		utils.NotFoundResponse(c, "Habit")
		return
	}

	// Apply updates (only non-nil fields)
	if req.Title != nil {
		existingHabit.Title = *req.Title
	}
	if req.Description != nil {
		existingHabit.Description = *req.Description
	}
	if req.RecurrenceType != nil {
		existingHabit.RecurrenceType = *req.RecurrenceType
	}
	if req.DaysOfWeek != nil {
		existingHabit.DaysOfWeek = *req.DaysOfWeek
	}
	if req.DayOfMonth != nil {
		existingHabit.DayOfMonth = req.DayOfMonth
	}
	if req.DueDate != nil {
		existingHabit.DueDate = req.DueDate
	}
	if req.StartDate != nil {
		existingHabit.StartDate = *req.StartDate
	}
	if req.EndDate != nil {
		existingHabit.EndDate = req.EndDate
	}
	if req.Archived != nil {
		existingHabit.Archived = *req.Archived
	}

	// A present "steps" replaces the whole list. Done before the field update
	// so an invalid step_id is rejected before anything else changes.
	// Existing habit_completions rows are left alone.
	if req.Steps != nil {
		if _, err := h.service.ReplaceSteps(c, habitID, steps); err != nil {
			if isHabitStepValidationError(err) {
				utils.BadRequestResponse(c, err.Error())
				return
			}
			if errors.Is(err, types.ErrHabitNotFound) {
				utils.NotFoundResponse(c, "Habit")
				return
			}
			log.Error(ctx, "UpdateHabit: failed to save steps", err)
			utils.InternalErrorResponse(c, err)
			return
		}
	}

	// Update habit in database
	updatedHabit, err := h.service.Update(c, habitID, existingHabit)
	if err != nil {
		log.Error(ctx, "UpdateHabit: failed to update habit", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	// Removing the only unchecked step leaves every remaining step checked
	// without anyone checking a step, so nothing else would complete the
	// habit, and the app has no manual complete button for a habit with
	// steps. Bring today in line. Other days and existing completions are
	// left alone. A failure here must not fail the edit, which has already
	// been saved.
	if req.Steps != nil {
		y, m, d := types.Now().In(h.service.Location(c)).Date()
		today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		completion, err := h.service.CompleteIfAllStepsChecked(c, habitID, today)
		if err != nil {
			log.Error(ctx, "UpdateHabit: failed to sync completion after step edit", err)
		} else if completion != nil {
			emitHabitCompleted(c, habitID, today)
		}
	}

	utils.DataResponse(c, http.StatusOK, updatedHabit)
	log.Info(ctx, "UpdateHabit: habit updated successfully", habitID)
}

// DeleteHabit deletes a habit
// DELETE /api/v1/habits/:habitid
func (h *HabitHandler) DeleteHabit(c *gin.Context) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")

	log.Info(ctx, "DeleteHabit: deleting habit", habitID)

	err := h.service.Delete(c, habitID)
	if err != nil {
		if err == types.ErrHabitNotFound {
			log.Warn(ctx, "DeleteHabit: habit not found", habitID)
			utils.NotFoundResponse(c, "Habit")
			return
		}
		log.Error(ctx, "DeleteHabit: failed to delete habit", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	utils.MessageResponse(c, http.StatusOK, "Habit deleted successfully")
	log.Info(ctx, "DeleteHabit: habit deleted successfully", habitID)
}

// ArchiveHabit archives a habit
// POST /api/v1/habits/:habitid/archive
func (h *HabitHandler) ArchiveHabit(c *gin.Context) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")

	log.Info(ctx, "ArchiveHabit: archiving habit", habitID)

	err := h.service.Archive(c, habitID)
	if err != nil {
		if err == types.ErrHabitNotFound {
			log.Warn(ctx, "ArchiveHabit: habit not found", habitID)
			utils.NotFoundResponse(c, "Habit")
			return
		}
		log.Error(ctx, "ArchiveHabit: failed to archive habit", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	utils.MessageResponse(c, http.StatusOK, "Habit archived successfully")
	log.Info(ctx, "ArchiveHabit: habit archived successfully", habitID)
}

// =============================================================================
// COMPLETION HANDLERS
// =============================================================================

// CompleteHabit marks a habit as complete
// POST /api/v1/habits/:habitid/complete
func (h *HabitHandler) CompleteHabit(c *gin.Context) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")

	var req types.CompleteHabitRequest
	// Allow empty body - will use defaults
	if err := c.ShouldBindJSON(&req); err != nil {
		req = types.CompleteHabitRequest{}
	}

	// Default to today if no date provided
	date := time.Now()
	if req.Date != nil {
		date = *req.Date
	}

	log.Info(ctx, "CompleteHabit: marking habit complete", habitID, "for date", date.Format("2006-01-02"))

	completion, err := h.completeOccurrence(c, habitID, date, req.Notes)
	if err != nil {
		if err == types.ErrAlreadyCompleted {
			log.Warn(ctx, "CompleteHabit: habit already completed", habitID)
			utils.BadRequestResponse(c, "habit already completed for this date")
			return
		}
		log.Error(ctx, "CompleteHabit: failed to complete habit", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	// A habit with steps is complete exactly when every step is checked, so
	// completing it directly (older app builds, other devices) checks them
	// all. No-op for habits without steps.
	if err := h.service.CheckAllSteps(c, habitID, date); err != nil {
		log.Error(ctx, "CompleteHabit: failed to check habit steps", err)
	}

	utils.DataResponse(c, http.StatusCreated, completion)
	log.Info(ctx, "CompleteHabit: habit completed successfully", habitID)
}

// completeOccurrence creates the habit_completions row for one date and emits
// work_item_completed. Used by POST /complete.
func (h *HabitHandler) completeOccurrence(c *gin.Context, habitID string, date time.Time, notes string) (*types.HabitCompletion, error) {
	completion, err := h.service.Complete(c, habitID, date, notes)
	if err != nil {
		return nil, err
	}
	emitHabitCompleted(c, habitID, date)
	return completion, nil
}

// emitHabitCompleted reports that one occurrence of a habit was completed.
// Call it only when a habit_completions row was actually created.
func emitHabitCompleted(c *gin.Context, habitID string, date time.Time) {
	// occurrence_id, not just habit_id: what was completed is one scheduled day
	// of this habit, and the completion rate needs that granularity to mean
	// anything. See analytics.OccurrenceID.
	analytics.Emit(c.Request.Context(), analytics.EventWorkItemCompleted, analytics.Props(
		"work_item_id", habitID,
		"occurrence_id", analytics.OccurrenceID(habitID, date),
		"item_type", analytics.ItemTypeHabit,
		"scheduled_date", date.Format("2006-01-02"),
	))
}

// uncompleteOccurrence removes the completion for one date and, if there was
// one to remove, emits work_item_skipped (reason: uncompleted). Used by
// DELETE /complete.
func (h *HabitHandler) uncompleteOccurrence(c *gin.Context, habitID string, date time.Time) error {
	removed, err := h.service.Uncomplete(c, habitID, date)
	if err != nil {
		return err
	}
	if removed {
		emitHabitUncompleted(c, habitID, date)
	}
	return nil
}

// emitHabitUncompleted reports that a completion was undone. Call it only when
// a habit_completions row was actually removed: queries net completed against
// skipped by occurrence_id, so a skipped event with no completion behind it
// (two requests racing to undo the same day, or an undo of a day that was
// never completed) would push that occurrence below zero.
func emitHabitUncompleted(c *gin.Context, habitID string, date time.Time) {
	// Undo is emitted as skipped rather than left silent: without it the
	// completion event stands forever and the rate drifts permanently above
	// reality.
	analytics.Emit(c.Request.Context(), analytics.EventWorkItemSkipped, analytics.Props(
		"work_item_id", habitID,
		"occurrence_id", analytics.OccurrenceID(habitID, date),
		"item_type", analytics.ItemTypeHabit,
		"scheduled_date", date.Format("2006-01-02"),
		"reason", "uncompleted",
	))
}

// UncompleteHabit removes a completion
// DELETE /api/v1/habits/:habitid/complete?date=2024-01-15
func (h *HabitHandler) UncompleteHabit(c *gin.Context) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")

	// Default to today
	date := time.Now()
	if dateStr := c.Query("date"); dateStr != "" {
		var err error
		date, err = time.Parse("2006-01-02", dateStr)
		if err != nil {
			log.Warn(ctx, "UncompleteHabit: invalid date format", dateStr)
			utils.BadRequestResponse(c, "invalid date format, use YYYY-MM-DD")
			return
		}
	}

	log.Info(ctx, "UncompleteHabit: removing completion", habitID, "for date", date.Format("2006-01-02"))

	if err := h.uncompleteOccurrence(c, habitID, date); err != nil {
		log.Error(ctx, "UncompleteHabit: failed to uncomplete habit", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	// A habit can't be complete while a step is unchecked, and can't be
	// incomplete with every step checked: clear the day's checks. No-op for
	// habits without steps.
	if err := h.service.ClearStepChecks(c, habitID, date); err != nil {
		log.Error(ctx, "UncompleteHabit: failed to clear habit step checks", err)
	}

	utils.MessageResponse(c, http.StatusOK, "Completion removed successfully")
	log.Info(ctx, "UncompleteHabit: completion removed successfully", habitID)
}

// =============================================================================
// STEP HANDLERS
// =============================================================================

// isHabitStepValidationError reports errors that mean the steps in a request
// were invalid (400), as opposed to a server failure.
func isHabitStepValidationError(err error) bool {
	return errors.Is(err, types.ErrInvalidHabitStep) ||
		errors.Is(err, types.ErrTooManyHabitSteps) ||
		errors.Is(err, types.ErrInvalidHabitStepTitle) ||
		errors.Is(err, types.ErrDuplicateHabitStep)
}

// stepCheckDate reads ?date=YYYY-MM-DD, defaulting to today in the user's
// timezone (the same day GetTodaysHabits uses). Writes a 400 and returns
// false on a malformed date.
func (h *HabitHandler) stepCheckDate(c *gin.Context) (time.Time, bool) {
	if dateStr := c.Query("date"); dateStr != "" {
		date, err := time.Parse("2006-01-02", dateStr)
		if err != nil {
			utils.BadRequestResponse(c, "invalid date format, use YYYY-MM-DD")
			return time.Time{}, false
		}
		return date, true
	}
	y, m, d := types.Now().In(h.service.Location(c)).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC), true
}

// stepNotFound writes the 404 for an unknown or foreign habit/step and
// reports whether err was one.
func stepNotFound(c *gin.Context, err error) bool {
	switch {
	case errors.Is(err, types.ErrHabitNotFound):
		utils.NotFoundResponse(c, "Habit")
		return true
	case errors.Is(err, types.ErrHabitStepNotFound):
		utils.NotFoundResponse(c, "Habit step")
		return true
	}
	return false
}

// CheckHabitStep checks one step of a habit for a date. Checking the last
// unchecked step completes the habit; a partial check never does.
// POST /api/v1/habits/:habitid/steps/:stepid/check?date=2024-01-15
func (h *HabitHandler) CheckHabitStep(c *gin.Context) {
	h.toggleHabitStep(c, true)
}

// UncheckHabitStep unchecks one step of a habit for a date. If the habit was
// completed for that date, the completion is removed.
// DELETE /api/v1/habits/:habitid/steps/:stepid/check?date=2024-01-15
func (h *HabitHandler) UncheckHabitStep(c *gin.Context) {
	h.toggleHabitStep(c, false)
}

// toggleHabitStep is the body of both step endpoints. The check and any change
// to the day's completion happen together inside the service, under one lock;
// this only reports what happened, emitting each analytics event when, and
// only when, the completion row was really created or removed.
func (h *HabitHandler) toggleHabitStep(c *gin.Context, checked bool) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")
	stepID := c.Param("stepid")

	date, ok := h.stepCheckDate(c)
	if !ok {
		return
	}

	result, err := h.service.ToggleStep(c, habitID, stepID, date, checked)
	if err != nil {
		if stepNotFound(c, err) {
			return
		}
		log.Error(ctx, "toggleHabitStep: failed to set step check", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	if result.CompletionCreated != nil {
		emitHabitCompleted(c, habitID, date)
	}
	if result.CompletionRemoved {
		emitHabitUncompleted(c, habitID, date)
	}

	utils.DataResponse(c, http.StatusOK, result.State)
}

// GetCompletions retrieves completion history for a habit
// GET /api/v1/habits/:habitid/completions?limit=30
func (h *HabitHandler) GetCompletions(c *gin.Context) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")

	// Parse limit query parameter (default to 30)
	limit := 30
	if limitStr := c.Query("limit"); limitStr != "" {
		parsedLimit, err := strconv.Atoi(limitStr)
		if err == nil && parsedLimit > 0 {
			limit = parsedLimit
		}
	}

	log.Info(ctx, "GetCompletions: retrieving completions", habitID, "limit:", limit)

	completions, err := h.service.Completions(c, habitID, limit)
	if err != nil {
		log.Error(ctx, "GetCompletions: failed to retrieve completions", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	utils.DataResponse(c, http.StatusOK, completions)
	log.Info(ctx, "GetCompletions: retrieved completions successfully", len(completions))
}

// =============================================================================
// STATISTICS HANDLERS
// =============================================================================

// GetHabitStats retrieves statistics for a habit
// GET /api/v1/habits/:habitid/stats
func (h *HabitHandler) GetHabitStats(c *gin.Context) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")

	log.Info(ctx, "GetHabitStats: calculating statistics", habitID)

	// Calculate streak
	streak, err := h.service.Streak(c, habitID)
	if err != nil {
		if err == types.ErrHabitNotFound {
			log.Warn(ctx, "GetHabitStats: habit not found", habitID)
			utils.NotFoundResponse(c, "Habit")
			return
		}
		log.Error(ctx, "GetHabitStats: failed to calculate streak", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	// Calculate 7-day completion rate
	rate7, err := h.service.CompletionRate(c, habitID, 7)
	if err != nil {
		log.Warn(ctx, "GetHabitStats: failed to calculate 7-day rate", err)
		rate7 = 0
	}

	// Calculate 30-day completion rate
	rate30, err := h.service.CompletionRate(c, habitID, 30)
	if err != nil {
		log.Warn(ctx, "GetHabitStats: failed to calculate 30-day rate", err)
		rate30 = 0
	}

	// Get total completions
	totalCompletions, err := h.service.TotalCompletions(c, habitID)
	if err != nil {
		log.Warn(ctx, "GetHabitStats: failed to get total completions", err)
		totalCompletions = 0
	}

	stats := types.HabitStatsResponse{
		CurrentStreak:     streak,
		CompletionRate7d:  rate7,
		CompletionRate30d: rate30,
		TotalCompletions:  int(totalCompletions),
	}

	utils.DataResponse(c, http.StatusOK, stats)
	log.Info(ctx, "GetHabitStats: statistics calculated successfully", habitID)
}

// =============================================================================
// ANCHOR HANDLERS
// =============================================================================

// CreateHabitAnchorRequest creates an anchor request for a habit
// POST /api/v1/habits/:habitid/anchor-request
func (h *HabitHandler) CreateHabitAnchorRequest(c *gin.Context) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")

	var requestBody struct {
		AnchorID string `json:"anchor_id" binding:"required"`
	}

	if !utils.BindJSONOrAbort(c, &requestBody) {
		return
	}

	userID := c.GetString("user_id")
	if !utils.EnforceLimit(c, func() (*types.PlanLimitError, error) {
		return database.CheckCreateHabitAnchor(userID)
	}) {
		return
	}

	log.Info(ctx, "CreateHabitAnchorRequest: creating anchor request for habit", habitID)

	anchorRequest, err := database.CreateHabitAnchorRequest(c, habitID, requestBody.AnchorID)
	if err != nil {
		errMsg := err.Error()
		if errMsg == "habit not found or you don't have permission" {
			utils.NotFoundResponse(c, "Habit")
			return
		}
		if errMsg == "you are not friends with this user" {
			utils.ErrorResponse(c, http.StatusForbidden, errMsg)
			return
		}
		if errMsg == "anchor request already exists for this habit" || errMsg == "this user is already an anchor for this habit" {
			utils.ConflictResponse(c, errMsg)
			return
		}
		utils.InternalErrorResponse(c, err)
		return
	}

	analytics.Emit(ctx, analytics.EventAnchorInviteSent, analytics.Props(
		"anchor_relationship_id", anchorRequest.RequestID,
		"work_item_id", habitID,
		"item_type", analytics.ItemTypeHabit,
	))

	utils.DataResponse(c, http.StatusCreated, anchorRequest)
	log.Info(ctx, "CreateHabitAnchorRequest: anchor request created successfully")

	// Send push notification to the anchor
	go sendHabitAnchorRequestNotification(anchorRequest)
}

// RemoveHabitAnchor ends the anchor relationship on a habit. The habit owner
// or the anchor themselves may call it (drserver#93); both parties are
// notified.
// DELETE /api/v1/habits/:habitid/anchor
func (h *HabitHandler) RemoveHabitAnchor(c *gin.Context) {
	ctx := c.Request.Context()
	habitID := c.Param("habitid")

	log.Info(ctx, "RemoveHabitAnchor: removing anchor from habit", habitID)

	habit, err := database.RemoveHabitAnchor(c, habitID)
	if err != nil {
		errMsg := err.Error()
		if errMsg == "habit not found or you don't have permission" {
			utils.NotFoundResponse(c, "Habit")
			return
		}
		if errMsg == "no anchor assigned to this habit" {
			utils.BadRequestResponse(c, errMsg)
			return
		}
		utils.InternalErrorResponse(c, err)
		return
	}

	analytics.Emit(ctx, analytics.EventAnchorRelationshipEnded, analytics.Props(
		"work_item_id", habitID,
		"item_type", analytics.ItemTypeHabit,
		"anchor_active", false,
	))

	utils.MessageResponse(c, http.StatusOK, "Anchor removed successfully")
	log.Info(ctx, "RemoveHabitAnchor: anchor removed successfully")

	go sendAnchorRemovedNotifications(
		c.GetString("user_id"),
		habit.UserID, *habit.AnchorID,
		types.TargetTypeHabit, habit.HabitID, habit.Title,
	)
}

// sendHabitAnchorRequestNotification sends a notification when a habit anchor request is created
func sendHabitAnchorRequestNotification(anchorRequest types.AnchorRequest) {
	ctx := context.Background()
	// Get requester's name
	requester, err := database.GetUserByID(anchorRequest.RequesterID)
	if err != nil {
		log.Info(ctx, "Failed to get requester info for notification:", err)
		return
	}

	requesterName := requester.FirstName + " " + requester.LastName

	// Rides the anchor_request toggle (mapped in FAndAPrefs.Lookup). FriendID is
	// the requester so a per-friend mute applies from the recipient's side.
	notifications.Dispatch(notifications.DispatchOptions{
		UserID:           anchorRequest.AnchorID,
		Category:         notifications.CategoryFAndA,
		NotificationType: "habit_anchor_request",
		DedupKey:         anchorRequest.RequestID,
		FriendID:         anchorRequest.RequesterID,
		Title:            "New Habit Anchor Request",
		Body:             requesterName + " wants you to be their habit anchor",
		Data: map[string]any{
			"request_id": anchorRequest.RequestID,
			"habit_id":   anchorRequest.HabitID,
		},
	})
}
