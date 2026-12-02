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
// nothing checked. Partial checks never touch habit_completions:
// SetHabitStepCheck turns "every step checked" into a completion, in the same
// transaction as the check itself.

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

// lockHabitForSteps takes a row lock on the caller's habit for the rest of the
// transaction. Every operation that reads the habit's step checks and then
// writes habit_completions takes it first, so those operations run one at a
// time per habit, on whichever machine they land: step toggles, edits to the
// step list, and POST/DELETE /complete. A habit that is missing or belongs to
// someone else is reported as not-found.
func lockHabitForSteps(tx *gorm.DB, userID, habitID string) error {
	var habit types.Habit
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("habit_id").
		Where("habit_id = ? AND user_id = ?", habitID, userID).
		First(&habit).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return types.ErrHabitNotFound
	}
	return err
}

// habitStepState reports, for one habit and date, which of its current steps
// are checked and whether a habit_completions row exists. allChecked is true
// only when the habit has at least one step and every one is checked. q is
// the transaction to read through.
func habitStepState(q *gorm.DB, userID, habitID string, dateOnly time.Time) (types.HabitStepCheckResponse, bool, error) {
	resp := types.HabitStepCheckResponse{
		HabitID:        habitID,
		Date:           dateOnly.Format("2006-01-02"),
		CheckedStepIDs: types.StepIDs{},
	}

	var steps []types.HabitStep
	if err := q.Where("habit_id = ?", habitID).
		Order("position ASC, created_at ASC").
		Find(&steps).Error; err != nil {
		return resp, false, err
	}

	var checkedIDs []string
	if len(steps) > 0 {
		if err := q.Model(&types.HabitStepCheck{}).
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
	if err := q.Model(&types.HabitCompletion{}).
		Where("habit_id = ? AND user_id = ? AND date = ?", habitID, userID, dateOnly).
		Count(&n).Error; err != nil {
		return resp, false, err
	}
	resp.IsCompleted = n > 0

	allChecked := len(steps) > 0 && len(resp.CheckedStepIDs) == len(steps)
	return resp, allChecked, nil
}

// createHabitCompletion inserts the habit_completions row for a date, with the
// same fields CompleteHabit writes. It returns nil without an error when a row
// for that habit and date already exists, so the caller can tell "I completed
// it" from "it was already complete".
func createHabitCompletion(tx *gorm.DB, userID, habitID string, dateOnly time.Time, notes string) (*types.HabitCompletion, error) {
	completion := types.HabitCompletion{
		HabitID:     habitID,
		UserID:      userID,
		CompletedAt: time.Now(),
		Date:        dateOnly,
		Notes:       notes,
	}
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&completion)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, nil
	}
	return &completion, nil
}

// SetHabitStepCheck checks or unchecks one step of the caller's habit for a
// date and keeps habit_completions in step with the result, all in one
// transaction under the habit's row lock:
//
//   - checking the last unchecked step creates the completion;
//   - unchecking any step of a completed habit removes it;
//   - a partial check never creates one.
//
// Doing these together is what guarantees a habit is never left completed
// with a step unchecked. As separate statements, a check and an uncheck
// arriving together (on two machines, say) could each act on a state the
// other had already changed.
//
// The result says whether this call created or removed the completion, so the
// caller emits the matching analytics event exactly once however many
// requests race. Both directions are idempotent. An unknown or foreign habit
// or step is reported as not-found.
func SetHabitStepCheck(c *gin.Context, habitID, stepID string, date time.Time, checked bool) (types.HabitStepToggle, error) {
	ctx := c.Request.Context()
	userID, ok := habitStepUserID(c)
	if !ok {
		log.Error(ctx, "SetHabitStepCheck: missing or invalid user_id")
		return types.HabitStepToggle{}, types.ErrHabitNotFound
	}
	dateOnly := habitStepDate(date)

	var out types.HabitStepToggle
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockHabitForSteps(tx, userID, habitID); err != nil {
			return err
		}

		var n int64
		if err := tx.Model(&types.HabitStep{}).
			Where("step_id = ? AND habit_id = ?", stepID, habitID).
			Count(&n).Error; err != nil {
			return err
		}
		if n == 0 {
			return types.ErrHabitStepNotFound
		}

		if checked {
			check := types.HabitStepCheck{
				HabitID:   habitID,
				StepID:    stepID,
				UserID:    userID,
				Date:      dateOnly,
				CheckedAt: time.Now(),
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&check).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Where("step_id = ? AND user_id = ? AND date = ?", stepID, userID, dateOnly).
				Delete(&types.HabitStepCheck{}).Error; err != nil {
				return err
			}
		}

		state, allChecked, err := habitStepState(tx, userID, habitID, dateOnly)
		if err != nil {
			return err
		}

		var created *types.HabitCompletion
		removed := false
		switch {
		case checked && allChecked && !state.IsCompleted:
			if created, err = createHabitCompletion(tx, userID, habitID, dateOnly, ""); err != nil {
				return err
			}
			state.IsCompleted = true
		case !checked && state.IsCompleted:
			res := tx.Where("habit_id = ? AND user_id = ? AND date = ?", habitID, userID, dateOnly).
				Delete(&types.HabitCompletion{})
			if res.Error != nil {
				return res.Error
			}
			removed = res.RowsAffected > 0
			state.IsCompleted = false
		}

		out = types.HabitStepToggle{State: state, CompletionCreated: created, CompletionRemoved: removed}
		return nil
	})
	if err != nil {
		var herr types.HabitError
		if !errors.As(err, &herr) {
			log.Error(ctx, "SetHabitStepCheck: failed", err)
		}
		return types.HabitStepToggle{}, err
	}
	return out, nil
}

// CompleteHabitIfAllStepsChecked creates the completion for a date when the
// caller's habit has steps, every one of them is checked for that date, and
// no completion exists yet. It returns the new completion, or nil when it did
// nothing.
//
// This is for edits to the step list. Removing the only unchecked step leaves
// every remaining step checked without anyone checking a step, and nothing
// else would then complete the habit.
func CompleteHabitIfAllStepsChecked(c *gin.Context, habitID string, date time.Time) (*types.HabitCompletion, error) {
	ctx := c.Request.Context()
	userID, ok := habitStepUserID(c)
	if !ok {
		log.Error(ctx, "CompleteHabitIfAllStepsChecked: missing or invalid user_id")
		return nil, types.ErrHabitNotFound
	}
	dateOnly := habitStepDate(date)

	var created *types.HabitCompletion
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockHabitForSteps(tx, userID, habitID); err != nil {
			return err
		}
		state, allChecked, err := habitStepState(tx, userID, habitID, dateOnly)
		if err != nil {
			return err
		}
		if !allChecked || state.IsCompleted {
			return nil
		}
		created, err = createHabitCompletion(tx, userID, habitID, dateOnly, "")
		return err
	})
	if err != nil {
		var herr types.HabitError
		if !errors.As(err, &herr) {
			log.Error(ctx, "CompleteHabitIfAllStepsChecked: failed", err)
		}
		return nil, err
	}
	return created, nil
}

// CompleteHabitWithSteps is POST /habits/:habitid/complete: it creates the
// completion for a date and checks every step of the habit for that date, in
// one transaction under the habit's row lock. A habit with steps is complete
// exactly when every step is checked, so the two must change together; as
// separate statements a step toggle arriving in between could leave every
// step checked with no completion, and a failure of the second statement
// would leave a completion with nothing checked.
//
// Returns ErrAlreadyCompleted when the date is already completed, and
// ErrHabitNotFound when the habit is missing or belongs to someone else.
func CompleteHabitWithSteps(c *gin.Context, habitID string, date time.Time, notes string) (*types.HabitCompletion, error) {
	ctx := c.Request.Context()
	userID, ok := habitStepUserID(c)
	if !ok {
		log.Error(ctx, "CompleteHabitWithSteps: missing or invalid user_id")
		return nil, types.ErrHabitNotFound
	}
	dateOnly := habitStepDate(date)

	var completion *types.HabitCompletion
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockHabitForSteps(tx, userID, habitID); err != nil {
			return err
		}
		created, err := createHabitCompletion(tx, userID, habitID, dateOnly, notes)
		if err != nil {
			return err
		}
		if created == nil {
			return types.ErrAlreadyCompleted
		}
		completion = created
		return tx.Exec(`
			INSERT INTO habit_step_checks (habit_id, step_id, user_id, date, checked_at)
			SELECT s.habit_id, s.step_id, ?::uuid, ?::date, now()
			FROM habit_steps s
			WHERE s.habit_id = ?
			ON CONFLICT (step_id, date) DO NOTHING`,
			userID, dateOnly.Format("2006-01-02"), habitID).Error
	})
	if err != nil {
		var herr types.HabitError
		if !errors.As(err, &herr) {
			log.Error(ctx, "CompleteHabitWithSteps: failed", err)
		}
		return nil, err
	}
	log.Info(ctx, "Habit completion created successfully", completion.CompletionID)
	return completion, nil
}

// UncompleteHabitWithSteps is DELETE /habits/:habitid/complete: it removes the
// completion for a date and clears that date's step checks, in one
// transaction under the habit's row lock, for the same reason
// CompleteHabitWithSteps changes both together. It reports whether a
// completion was actually removed. A habit that is missing or belongs to
// someone else is a no-op, as it always has been for this endpoint.
func UncompleteHabitWithSteps(c *gin.Context, habitID string, date time.Time) (bool, error) {
	ctx := c.Request.Context()
	userID, ok := habitStepUserID(c)
	if !ok {
		log.Error(ctx, "UncompleteHabitWithSteps: missing or invalid user_id")
		return false, types.ErrHabitNotFound
	}
	dateOnly := habitStepDate(date)

	removed := false
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := lockHabitForSteps(tx, userID, habitID); err != nil {
			if errors.Is(err, types.ErrHabitNotFound) {
				return nil
			}
			return err
		}
		res := tx.Where("habit_id = ? AND user_id = ? AND date = ?", habitID, userID, dateOnly).
			Delete(&types.HabitCompletion{})
		if res.Error != nil {
			return res.Error
		}
		removed = res.RowsAffected > 0
		return tx.Where("habit_id = ? AND user_id = ? AND date = ?", habitID, userID, dateOnly).
			Delete(&types.HabitStepCheck{}).Error
	})
	if err != nil {
		log.Error(ctx, "UncompleteHabitWithSteps: failed", err)
		return false, err
	}
	return removed, nil
}
