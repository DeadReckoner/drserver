package handlers

import (
	"time"

	"dr/server/database"
	"dr/server/log"
	"dr/server/types"

	"github.com/gin-gonic/gin"
)

// RoadmapService is the seam between RoadmapHandler and the persistence
// layer. Only methods exercised by handler-level tests live here; untested
// code paths (anchor, share, realign) continue to call the database package
// directly and can be migrated as they gain test coverage.
//
// The signatures intentionally match the existing database.X(...) functions
// so DBRoadmapService is a trivial 1:1 adapter.
type RoadmapService interface {
	// CRUD
	Create(c *gin.Context, r types.Roadmap) (types.Roadmap, error)
	Get(c *gin.Context, roadmapID string) types.Roadmap
	GetFull(c *gin.Context, roadmapID string) types.Roadmap
	GetStrategic(c *gin.Context, roadmapID string) types.Roadmap
	ListByUser(c *gin.Context) []types.Roadmap
	Update(c *gin.Context, roadmapID string, r types.Roadmap) types.Roadmap
	Delete(c *gin.Context, roadmapID string) error

	// Lifecycle
	Restart(c *gin.Context, roadmapID string) (types.Roadmap, error)
	ShiftDates(c *gin.Context, roadmapID string, days int) (types.Roadmap, error)
	Pause(c *gin.Context, roadmapID string) error
	Resume(c *gin.Context, roadmapID string) (types.Roadmap, error)
	Archive(c *gin.Context, roadmapID string) error
	Restore(c *gin.Context, roadmapID string, startFromToday bool) (types.Roadmap, error)
}

// DBRoadmapService is the production implementation: a stateless adapter
// that delegates to the package-level database functions (which use the
// package-global *gorm.DB).
type DBRoadmapService struct{}

func (DBRoadmapService) Create(c *gin.Context, r types.Roadmap) (types.Roadmap, error) {
	return database.CreateRoadmap(c, r)
}
func (DBRoadmapService) Get(c *gin.Context, id string) types.Roadmap {
	return database.GetRoadmap(c, id)
}
func (DBRoadmapService) GetFull(c *gin.Context, id string) types.Roadmap {
	return database.GetRoadmapFull(c, id)
}
func (DBRoadmapService) GetStrategic(c *gin.Context, id string) types.Roadmap {
	return database.GetRoadmapWithStrategicView(c, id)
}
func (DBRoadmapService) ListByUser(c *gin.Context) []types.Roadmap {
	return database.GetRoadmapsByUser(c)
}
func (DBRoadmapService) Update(c *gin.Context, id string, r types.Roadmap) types.Roadmap {
	return database.UpdateRoadmap(c, id, r)
}
func (DBRoadmapService) Delete(c *gin.Context, id string) error {
	return database.DeleteRoadmap(c, id)
}
func (DBRoadmapService) Restart(c *gin.Context, id string) (types.Roadmap, error) {
	return database.RestartRoadmap(c, id)
}
func (DBRoadmapService) ShiftDates(c *gin.Context, id string, days int) (types.Roadmap, error) {
	return database.ShiftRoadmapDates(c, id, days)
}
func (DBRoadmapService) Pause(c *gin.Context, id string) error {
	return database.PauseRoadmap(c, id)
}
func (DBRoadmapService) Resume(c *gin.Context, id string) (types.Roadmap, error) {
	return database.ResumeRoadmap(c, id)
}
func (DBRoadmapService) Archive(c *gin.Context, id string) error {
	return database.ArchiveRoadmap(c, id)
}
func (DBRoadmapService) Restore(c *gin.Context, id string, startFromToday bool) (types.Roadmap, error) {
	return database.RestoreRoadmap(c, id, startFromToday)
}

// TaskService is the seam between TaskHandler and the persistence layer.
// See RoadmapService for the rationale on scope.
type TaskService interface {
	Create(c *gin.Context, t types.Task) (types.Task, error)
	Get(c *gin.Context, taskID string) types.Task
	List(c *gin.Context, startDate, endDate, roadmapID string) []types.Task
	Update(c *gin.Context, taskID string, t types.Task) types.Task
	Delete(c *gin.Context, taskID string) error

	UpdateStep(c *gin.Context, taskID, stepID string, s types.Step) types.Step
	CompleteAllSteps(c *gin.Context, taskID string) (int64, error)
}

// DBTaskService is the production implementation: a stateless adapter.
type DBTaskService struct{}

func (DBTaskService) Create(c *gin.Context, t types.Task) (types.Task, error) {
	return database.CreateTask(c, t)
}
func (DBTaskService) Get(c *gin.Context, id string) types.Task {
	return database.GetTask(c, id)
}
func (DBTaskService) List(c *gin.Context, start, end, roadmapID string) []types.Task {
	return database.GetTasks(c, start, end, roadmapID)
}
func (DBTaskService) Update(c *gin.Context, id string, t types.Task) types.Task {
	return database.UpdateTask(c, id, t)
}
func (DBTaskService) Delete(c *gin.Context, id string) error {
	return database.DeleteTask(c, id)
}
func (DBTaskService) UpdateStep(c *gin.Context, taskID, stepID string, s types.Step) types.Step {
	return database.UpdateStep(c, taskID, stepID, s)
}
func (DBTaskService) CompleteAllSteps(c *gin.Context, taskID string) (int64, error) {
	return database.CompleteAllSteps(c, taskID)
}

// HabitService is the seam between HabitHandler and the persistence layer.
// Anchor endpoints keep direct database calls until they gain coverage
// (queued with the rest of the anchor surface).
type HabitService interface {
	Create(c *gin.Context, h types.Habit) (types.Habit, error)
	Get(c *gin.Context, habitID string) types.Habit
	List(c *gin.Context, includeArchived bool) ([]types.Habit, error)
	Update(c *gin.Context, habitID string, h types.Habit) (types.Habit, error)
	Delete(c *gin.Context, habitID string) error
	Archive(c *gin.Context, habitID string) error

	// Location is the calling user's timezone, used to decide which calendar
	// day "today" is for them.
	Location(c *gin.Context) *time.Location
	ForDate(c *gin.Context, date time.Time) ([]types.HabitWithStatus, error)
	ForDateRange(c *gin.Context, start, end time.Time) (map[string][]types.HabitWithStatus, error)

	Complete(c *gin.Context, habitID string, date time.Time, notes string) (*types.HabitCompletion, error)
	// Uncomplete removes the completion for a date and reports whether there
	// was one to remove.
	Uncomplete(c *gin.Context, habitID string, date time.Time) (removed bool, err error)
	Completions(c *gin.Context, habitID string, limit int) ([]types.HabitCompletion, error)

	Streak(c *gin.Context, habitID string) (int, error)
	CompletionRate(c *gin.Context, habitID string, days int) (float64, error)
	TotalCompletions(c *gin.Context, habitID string) (int64, error)

	// Steps (optional per-habit checklist).
	ReplaceSteps(c *gin.Context, habitID string, steps types.HabitSteps) (types.HabitSteps, error)
	// ToggleStep checks or unchecks one step for a date and, in the same
	// transaction, creates or removes that day's completion when the change
	// decides whether every step is checked. The result says which of those
	// happened.
	ToggleStep(c *gin.Context, habitID, stepID string, date time.Time, checked bool) (types.HabitStepToggle, error)
	// CompleteIfAllStepsChecked creates the completion for a date when the
	// habit has steps, all are checked and none exists yet. It returns nil
	// when it did nothing. Used after the step list is edited.
	CompleteIfAllStepsChecked(c *gin.Context, habitID string, date time.Time) (*types.HabitCompletion, error)
	CheckAllSteps(c *gin.Context, habitID string, date time.Time) error
	ClearStepChecks(c *gin.Context, habitID string, date time.Time) error
}

// DBHabitService is the production implementation: a stateless adapter.
type DBHabitService struct{}

// Create inserts the habit and, if it has any, its steps. Should the steps
// fail to save, the new habit is deleted again so the caller never ends up
// with a half-created habit.
func (DBHabitService) Create(c *gin.Context, h types.Habit) (types.Habit, error) {
	steps := h.Steps
	h.Steps = nil
	created, err := database.CreateHabit(c, h)
	if err != nil {
		return created, err
	}
	created.Steps = types.HabitSteps{}
	if len(steps) > 0 {
		saved, err := database.ReplaceHabitSteps(c, created.HabitID, steps)
		if err != nil {
			if delErr := database.DeleteHabit(c, created.HabitID); delErr != nil {
				log.Error(c.Request.Context(), "CreateHabit: failed to roll back habit after step error", delErr)
			}
			return types.Habit{}, err
		}
		created.Steps = saved
	}
	return created, nil
}
func (DBHabitService) Get(c *gin.Context, id string) types.Habit {
	h := database.GetHabit(c, id)
	if h.HabitID != "" {
		list := []types.Habit{h}
		if err := database.AttachHabitSteps(list); err != nil {
			log.Error(c.Request.Context(), "GetHabit: failed to load steps", err)
		}
		h = list[0]
	}
	return h
}
func (DBHabitService) List(c *gin.Context, includeArchived bool) ([]types.Habit, error) {
	habits, err := database.GetAllHabits(c, includeArchived)
	if err != nil {
		return habits, err
	}
	if err := database.AttachHabitSteps(habits); err != nil {
		return nil, err
	}
	return habits, nil
}
func (DBHabitService) Update(c *gin.Context, id string, h types.Habit) (types.Habit, error) {
	h.Steps = nil
	updated, err := database.UpdateHabit(c, id, h)
	if err != nil {
		return updated, err
	}
	list := []types.Habit{updated}
	if err := database.AttachHabitSteps(list); err != nil {
		return types.Habit{}, err
	}
	return list[0], nil
}
func (DBHabitService) Delete(c *gin.Context, id string) error {
	return database.DeleteHabit(c, id)
}
func (DBHabitService) Archive(c *gin.Context, id string) error {
	return database.ArchiveHabit(c, id)
}
func (DBHabitService) Location(c *gin.Context) *time.Location {
	return database.UserLocation(c.GetString("user_id"))
}
func (DBHabitService) ForDate(c *gin.Context, date time.Time) ([]types.HabitWithStatus, error) {
	habits, err := database.GetHabitsForDate(c, date)
	if err != nil || len(habits) == 0 {
		return habits, err
	}
	key := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	if err := database.AttachHabitStepStatus(c.GetString("user_id"), map[string][]types.HabitWithStatus{key: habits}); err != nil {
		return nil, err
	}
	return habits, nil
}
func (DBHabitService) ForDateRange(c *gin.Context, start, end time.Time) (map[string][]types.HabitWithStatus, error) {
	byDate, err := database.GetHabitsForDateRange(c, start, end)
	if err != nil {
		return byDate, err
	}
	if err := database.AttachHabitStepStatus(c.GetString("user_id"), byDate); err != nil {
		return nil, err
	}
	return byDate, nil
}
func (DBHabitService) Complete(c *gin.Context, id string, date time.Time, notes string) (*types.HabitCompletion, error) {
	return database.CompleteHabit(c, id, date, notes)
}
func (DBHabitService) Uncomplete(c *gin.Context, id string, date time.Time) (bool, error) {
	return database.UncompleteHabit(c, id, date)
}
func (DBHabitService) Completions(c *gin.Context, id string, limit int) ([]types.HabitCompletion, error) {
	return database.GetCompletions(c, id, limit)
}
func (DBHabitService) Streak(c *gin.Context, id string) (int, error) {
	return database.GetStreak(c, id)
}
func (DBHabitService) CompletionRate(c *gin.Context, id string, days int) (float64, error) {
	return database.GetCompletionRate(c, id, days)
}
func (DBHabitService) TotalCompletions(c *gin.Context, id string) (int64, error) {
	return database.GetTotalCompletions(c, id)
}
func (DBHabitService) ReplaceSteps(c *gin.Context, id string, steps types.HabitSteps) (types.HabitSteps, error) {
	return database.ReplaceHabitSteps(c, id, steps)
}
func (DBHabitService) ToggleStep(c *gin.Context, id, stepID string, date time.Time, checked bool) (types.HabitStepToggle, error) {
	return database.SetHabitStepCheck(c, id, stepID, date, checked)
}
func (DBHabitService) CompleteIfAllStepsChecked(c *gin.Context, id string, date time.Time) (*types.HabitCompletion, error) {
	return database.CompleteHabitIfAllStepsChecked(c, id, date)
}
func (DBHabitService) CheckAllSteps(c *gin.Context, id string, date time.Time) error {
	return database.CheckAllHabitSteps(c, id, date)
}
func (DBHabitService) ClearStepChecks(c *gin.Context, id string, date time.Time) error {
	return database.ClearHabitStepChecks(c, id, date)
}
