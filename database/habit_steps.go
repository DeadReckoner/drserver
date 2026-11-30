package database

import (
	"dr/server/log"
	"dr/server/types"
	"errors"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Habit steps are an optional checklist on a habit. Check state is stored per
// occurrence date in habit_step_checks, so a new occurrence starts with
// nothing checked. Partial checks never touch habit_completions: only the
// handler layer turns "every step checked" into a completion, through the same
// path as POST /habits/:habitid/complete.

// habitStepDate normalizes a date to UTC midnight, the same key
// habit_completions.date uses (see CompleteHabit).
func habitStepDate(date time.Time) time.Time {
	return time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
}

// habitStepUserID reads the caller's id from the auth context.
func habitStepUserID(c *gin.Context) (string, bool) {
	v, ok := c.Get("user_id")
	if !ok {
		return "", false
	}
	id, _ := v.(string)
	return id, id != ""
}

// loadStepsByHabit returns the steps of the given habits keyed by habit id,
// each list ordered by position.
func loadStepsByHabit(habitIDs []string) (map[string]types.HabitSteps, error) {
	out := make(map[string]types.HabitSteps, len(habitIDs))
	if len(habitIDs) == 0 {
		return out, nil
	}
	var steps []types.HabitStep
	if err := db.Where("habit_id IN ?", habitIDs).
		Order("habit_id, position ASC, created_at ASC").
		Find(&steps).Error; err != nil {
		return nil, err
	}
	for _, s := range steps {
		out[s.HabitID] = append(out[s.HabitID], s)
	}
	return out, nil
}

// AttachHabitSteps fills Steps on each habit. Habits without steps get an
// empty (non-nil) list.
func AttachHabitSteps(habits []types.Habit) error {
	ids := make([]string, 0, len(habits))
	for _, h := range habits {
		if h.HabitID != "" {
			ids = append(ids, h.HabitID)
		}
	}
	byHabit, err := loadStepsByHabit(ids)
	if err != nil {
		return err
	}
	for i := range habits {
		habits[i].Steps = byHabit[habits[i].HabitID]
		if habits[i].Steps == nil {
			habits[i].Steps = types.HabitSteps{}
		}
	}
	return nil
}

// AttachHabitStepStatus fills Steps and CheckedStepIDs on every habit in a
// date-keyed (YYYY-MM-DD) map, as returned by GetHabitsForDateRange. Steps and
// checks are loaded with one query each, whatever the size of the range.
func AttachHabitStepStatus(userID string, byDate map[string][]types.HabitWithStatus) error {
	idSet := map[string]bool{}
	var minDate, maxDate time.Time
	for key, items := range byDate {
		d, err := time.Parse("2006-01-02", key)
		if err != nil {
			return err
		}
		if minDate.IsZero() || d.Before(minDate) {
			minDate = d
		}
		if maxDate.IsZero() || d.After(maxDate) {
			maxDate = d
		}
		for _, it := range items {
			idSet[it.HabitID] = true
		}
	}
	if len(idSet) == 0 {
		return nil
	}
	ids := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}

	stepsByHabit, err := loadStepsByHabit(ids)
	if err != nil {
		return err
	}

	// Only habits that have steps can have checks.
	withSteps := make([]string, 0, len(stepsByHabit))
	for id := range stepsByHabit {
		withSteps = append(withSteps, id)
	}
	checked := map[string]map[string]map[string]bool{} // date -> habit -> step
	if len(withSteps) > 0 {
		var checks []types.HabitStepCheck
		if err := db.Where("user_id = ? AND habit_id IN ? AND date >= ? AND date <= ?",
			userID, withSteps, minDate, maxDate).
			Find(&checks).Error; err != nil {
			return err
		}
		for _, ch := range checks {
			key := ch.Date.Format("2006-01-02")
			if checked[key] == nil {
				checked[key] = map[string]map[string]bool{}
			}
			if checked[key][ch.HabitID] == nil {
				checked[key][ch.HabitID] = map[string]bool{}
			}
			checked[key][ch.HabitID][ch.StepID] = true
		}
	}

	for key, items := range byDate {
		for i := range items {
			steps := stepsByHabit[items[i].HabitID]
			if steps == nil {
				steps = types.HabitSteps{}
			}
			items[i].Steps = steps
			ids := types.StepIDs{}
			for _, s := range steps { // position order
				if checked[key][items[i].HabitID][s.StepID] {
					ids = append(ids, s.StepID)
				}
			}
			items[i].CheckedStepIDs = ids
		}
	}
	return nil
}

// ReplaceHabitSteps makes steps the habit's full step list, in order. An entry
// whose StepID belongs to this habit keeps that id (and so keeps its checks);
// an entry without one is created; existing steps not in the list are deleted
// and their checks cascade. A StepID that is not one of this habit's steps
// returns ErrInvalidHabitStep and changes nothing. habit_completions is never
// touched. Returns the habit's steps after the change.
func ReplaceHabitSteps(c *gin.Context, habitID string, steps types.HabitSteps) (types.HabitSteps, error) {
	ctx := c.Request.Context()
	userID, ok := habitStepUserID(c)
	if !ok {
		log.Error(ctx, "ReplaceHabitSteps: missing or invalid user_id")
		return nil, types.ErrHabitNotFound
	}

	var result types.HabitSteps
	err := db.Transaction(func(tx *gorm.DB) error {
		// Lock the habit row so two concurrent edits of the same list
		// serialize instead of interleaving deletes and inserts.
		var habit types.Habit
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("habit_id").
			Where("habit_id = ? AND user_id = ?", habitID, userID).
			First(&habit).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return types.ErrHabitNotFound
			}
			return err
		}

		var existing []types.HabitStep
		if err := tx.Where("habit_id = ?", habitID).Find(&existing).Error; err != nil {
			return err
		}
		existingIDs := make(map[string]bool, len(existing))
		for _, s := range existing {
			existingIDs[s.StepID] = true
		}

		keep := make([]string, 0, len(steps))
		for _, s := range steps {
			if s.StepID == "" {
				continue
			}
			if !existingIDs[s.StepID] {
				return types.ErrInvalidHabitStep
			}
			keep = append(keep, s.StepID)
		}

		del := tx.Where("habit_id = ?", habitID)
		if len(keep) > 0 {
			del = del.Where("step_id NOT IN ?", keep)
		}
		if err := del.Delete(&types.HabitStep{}).Error; err != nil {
			return err
		}

		for i, s := range steps {
			if s.StepID != "" {
				if err := tx.Model(&types.HabitStep{}).
					Where("step_id = ? AND habit_id = ?", s.StepID, habitID).
					Updates(map[string]any{
						"title":      s.Title,
						"position":   i,
						"updated_at": time.Now(),
					}).Error; err != nil {
					return err
				}
				continue
			}
			step := types.HabitStep{HabitID: habitID, Title: s.Title, Position: i}
			if err := tx.Create(&step).Error; err != nil {
				return err
			}
		}

		var after []types.HabitStep
		if err := tx.Where("habit_id = ?", habitID).
			Order("position ASC, created_at ASC").
			Find(&after).Error; err != nil {
			return err
		}
		result = types.HabitSteps(after)
		if result == nil {
			result = types.HabitSteps{}
		}
		return nil
	})
	if err != nil {
		var herr types.HabitError
		if !errors.As(err, &herr) {
			log.Error(ctx, "ReplaceHabitSteps: failed", err)
		}
		return nil, err
	}
	log.Info(ctx, "ReplaceHabitSteps: steps saved", habitID, len(result))
	return result, nil
}

// verifyHabitStep checks that the habit belongs to the caller and the step
// belongs to the habit. Either miss is reported as not-found so another
// user's ids are indistinguishable from ids that do not exist.
func verifyHabitStep(userID, habitID, stepID string) error {
	var n int64
	if err := db.Model(&types.Habit{}).
		Where("habit_id = ? AND user_id = ?", habitID, userID).
		Count(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		return types.ErrHabitNotFound
	}
	if err := db.Model(&types.HabitStep{}).
		Where("step_id = ? AND habit_id = ?", stepID, habitID).
		Count(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		return types.ErrHabitStepNotFound
	}
	return nil
}

// CheckHabitStep marks one step checked for a date. Idempotent.
func CheckHabitStep(c *gin.Context, habitID, stepID string, date time.Time) error {
	ctx := c.Request.Context()
	userID, ok := habitStepUserID(c)
	if !ok {
		log.Error(ctx, "CheckHabitStep: missing or invalid user_id")
		return types.ErrHabitNotFound
	}
	if err := verifyHabitStep(userID, habitID, stepID); err != nil {
		return err
	}
	check := types.HabitStepCheck{
		HabitID:   habitID,
		StepID:    stepID,
		UserID:    userID,
		Date:      habitStepDate(date),
		CheckedAt: time.Now(),
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&check).Error; err != nil {
		log.Error(ctx, "CheckHabitStep: insert failed", err)
		return err
	}
	return nil
}

// UncheckHabitStep clears one step's check for a date. Idempotent.
func UncheckHabitStep(c *gin.Context, habitID, stepID string, date time.Time) error {
	ctx := c.Request.Context()
	userID, ok := habitStepUserID(c)
	if !ok {
		log.Error(ctx, "UncheckHabitStep: missing or invalid user_id")
		return types.ErrHabitNotFound
	}
	if err := verifyHabitStep(userID, habitID, stepID); err != nil {
		return err
	}
	if err := db.Where("step_id = ? AND date = ?", stepID, habitStepDate(date)).
		Delete(&types.HabitStepCheck{}).Error; err != nil {
		log.Error(ctx, "UncheckHabitStep: delete failed", err)
		return err
	}
	return nil
}

// GetHabitStepState reports, for one habit and date, which of its current
// steps are checked and whether a habit_completions row exists. allChecked is
// true only when the habit has at least one step and every one is checked.
func GetHabitStepState(c *gin.Context, habitID string, date time.Time) (types.HabitStepCheckResponse, bool, error) {
	ctx := c.Request.Context()
	dateOnly := habitStepDate(date)
	resp := types.HabitStepCheckResponse{
		HabitID:        habitID,
		Date:           dateOnly.Format("2006-01-02"),
		CheckedStepIDs: types.StepIDs{},
	}
	userID, ok := habitStepUserID(c)
	if !ok {
		log.Error(ctx, "GetHabitStepState: missing or invalid user_id")
		return resp, false, types.ErrHabitNotFound
	}

	var steps []types.HabitStep
	if err := db.Joins("JOIN habits ON habits.habit_id = habit_steps.habit_id").
		Where("habit_steps.habit_id = ? AND habits.user_id = ?", habitID, userID).
		Order("habit_steps.position ASC, habit_steps.created_at ASC").
		Find(&steps).Error; err != nil {
		return resp, false, err
	}

	var checkedIDs []string
	if len(steps) > 0 {
		if err := db.Model(&types.HabitStepCheck{}).
			Where("habit_id = ? AND user_id = ? AND date = ?", habitID, userID, dateOnly).
			Pluck("step_id", &checkedIDs).Error; err != nil {
			return resp, false, err
		}
	}
	checkedSet := make(map[string]bool, len(checkedIDs))
	for _, id := range checkedIDs {
		checkedSet[id] = true
	}
	for _, s := range steps {
		if checkedSet[s.StepID] {
			resp.CheckedStepIDs = append(resp.CheckedStepIDs, s.StepID)
		}
	}

	var n int64
	if err := db.Model(&types.HabitCompletion{}).
		Where("habit_id = ? AND user_id = ? AND date = ?", habitID, userID, dateOnly).
		Count(&n).Error; err != nil {
		return resp, false, err
	}
	resp.IsCompleted = n > 0

	allChecked := len(steps) > 0 && len(resp.CheckedStepIDs) == len(steps)
	return resp, allChecked, nil
}

// CheckAllHabitSteps checks every step of the caller's habit for a date. A
// habit without steps (or someone else's habit) is a no-op.
func CheckAllHabitSteps(c *gin.Context, habitID string, date time.Time) error {
	ctx := c.Request.Context()
	userID, ok := habitStepUserID(c)
	if !ok {
		log.Error(ctx, "CheckAllHabitSteps: missing or invalid user_id")
		return types.ErrHabitNotFound
	}
	err := db.Exec(`
		INSERT INTO habit_step_checks (habit_id, step_id, user_id, date, checked_at)
		SELECT s.habit_id, s.step_id, h.user_id, ?::date, now()
		FROM habit_steps s
		JOIN habits h ON h.habit_id = s.habit_id
		WHERE s.habit_id = ? AND h.user_id = ?
		ON CONFLICT (step_id, date) DO NOTHING`,
		habitStepDate(date).Format("2006-01-02"), habitID, userID).Error
	if err != nil {
		log.Error(ctx, "CheckAllHabitSteps: failed", err)
	}
	return err
}

// ClearHabitStepChecks removes every step check of the caller's habit for a
// date.
func ClearHabitStepChecks(c *gin.Context, habitID string, date time.Time) error {
	ctx := c.Request.Context()
	userID, ok := habitStepUserID(c)
	if !ok {
		log.Error(ctx, "ClearHabitStepChecks: missing or invalid user_id")
		return types.ErrHabitNotFound
	}
	err := db.Where("habit_id = ? AND user_id = ? AND date = ?", habitID, userID, habitStepDate(date)).
		Delete(&types.HabitStepCheck{}).Error
	if err != nil {
		log.Error(ctx, "ClearHabitStepChecks: failed", err)
	}
	return err
}
