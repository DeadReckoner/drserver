package database

import (
	"context"
	"errors"
	"log"
	"time"

	"dr/server/types"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// generateUUIDs generates UUIDs for all entities in the roadmap.
// The frontend sends empty strings for UUIDs, but GORM/PostgreSQL can't handle empty strings for UUID columns.
// We generate UUIDs in Go and set all foreign keys before inserting.
//
// New structure: Roadmap → Phases → Milestones → Spikes/Risks/Tasks → Steps
func generateUUIDs(rm *types.Roadmap) {
	rm.RoadmapID = uuid.NewString()

	// Generate UUIDs for Phases and their nested Milestones
	for i := range rm.Phases {
		rm.Phases[i].PhaseID = uuid.NewString()
		rm.Phases[i].RoadmapID = rm.RoadmapID

		for j := range rm.Phases[i].Milestones {
			milestoneID := uuid.NewString()
			rm.Phases[i].Milestones[j].MilestoneID = milestoneID
			rm.Phases[i].Milestones[j].RoadmapID = rm.RoadmapID
			phaseID := rm.Phases[i].PhaseID
			rm.Phases[i].Milestones[j].PhaseID = &phaseID

			// Generate UUIDs for Spikes
			for k := range rm.Phases[i].Milestones[j].Spikes {
				rm.Phases[i].Milestones[j].Spikes[k].SpikeID = uuid.NewString()
				rm.Phases[i].Milestones[j].Spikes[k].MilestoneID = milestoneID
			}

			// Generate UUIDs for Risks
			for k := range rm.Phases[i].Milestones[j].Risks {
				rm.Phases[i].Milestones[j].Risks[k].RiskID = uuid.NewString()
				rm.Phases[i].Milestones[j].Risks[k].MilestoneID = milestoneID
			}

			// Generate UUIDs for Tasks and Steps
			for k := range rm.Phases[i].Milestones[j].Tasks {
				rm.Phases[i].Milestones[j].Tasks[k].TaskID = uuid.NewString()
				rm.Phases[i].Milestones[j].Tasks[k].MilestoneID = milestoneID
				rm.Phases[i].Milestones[j].Tasks[k].RoadmapID = rm.RoadmapID

				for l := range rm.Phases[i].Milestones[j].Tasks[k].Steps {
					rm.Phases[i].Milestones[j].Tasks[k].Steps[l].StepID = uuid.NewString()
					rm.Phases[i].Milestones[j].Tasks[k].Steps[l].TaskID = rm.Phases[i].Milestones[j].Tasks[k].TaskID
				}
			}
		}
	}

	// Also handle top-level Milestones array (for backward compatibility)
	for i := range rm.Milestones {
		if rm.Milestones[i].MilestoneID == "" {
			rm.Milestones[i].MilestoneID = uuid.NewString()
		}
		rm.Milestones[i].RoadmapID = rm.RoadmapID

		// Generate UUIDs for Spikes attached directly to top-level milestones
		for k := range rm.Milestones[i].Spikes {
			rm.Milestones[i].Spikes[k].SpikeID = uuid.NewString()
			rm.Milestones[i].Spikes[k].MilestoneID = rm.Milestones[i].MilestoneID
		}

		// Generate UUIDs for Risks attached directly to top-level milestones
		for k := range rm.Milestones[i].Risks {
			rm.Milestones[i].Risks[k].RiskID = uuid.NewString()
			rm.Milestones[i].Risks[k].MilestoneID = rm.Milestones[i].MilestoneID
		}

		for j := range rm.Milestones[i].Tasks {
			rm.Milestones[i].Tasks[j].TaskID = uuid.NewString()
			rm.Milestones[i].Tasks[j].MilestoneID = rm.Milestones[i].MilestoneID
			rm.Milestones[i].Tasks[j].RoadmapID = rm.RoadmapID

			for k := range rm.Milestones[i].Tasks[j].Steps {
				rm.Milestones[i].Tasks[j].Steps[k].StepID = uuid.NewString()
				rm.Milestones[i].Tasks[j].Steps[k].TaskID = rm.Milestones[i].Tasks[j].TaskID
			}
		}
	}
}

func CreateRoadmap(c *gin.Context, rm types.Roadmap) (types.Roadmap, error) {
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		return types.Roadmap{}, errors.New("missing or invalid user_id")
	}

	userIDStr := user_id.(string)

	// Ensure user exists in database before creating roadmap
	var existingUser types.User
	userResult := db.Where("user_id = ?", userIDStr).First(&existingUser)
	if userResult.Error == gorm.ErrRecordNotFound {
		user := types.User{
			UserID:    userIDStr,
			CreatedAt: time.Now(),
		}
		if err := db.Create(&user).Error; err != nil {
			return types.Roadmap{}, errors.New("failed to create user: " + err.Error())
		}
	} else if userResult.Error != nil {
		return types.Roadmap{}, errors.New("failed to check user existence: " + userResult.Error.Error())
	}

	// Generate UUIDs for all entities and set foreign keys
	generateUUIDs(&rm)

	// Set user IDs for all nested entities
	rm.UserID = userIDStr

	// legacy_free is server-owned (set only by the drserver#130 migration);
	// never accept it from a client body.
	rm.LegacyFree = false

	// Set user IDs for milestones and tasks within phases
	for i := range rm.Phases {
		for j := range rm.Phases[i].Milestones {
			rm.Phases[i].Milestones[j].UserID = userIDStr
			for k := range rm.Phases[i].Milestones[j].Tasks {
				rm.Phases[i].Milestones[j].Tasks[k].UserID = userIDStr
			}
		}
	}

	// Set user IDs for top-level milestones (backward compatibility)
	for i := range rm.Milestones {
		rm.Milestones[i].UserID = userIDStr
		for j := range rm.Milestones[i].Tasks {
			rm.Milestones[i].Tasks[j].UserID = userIDStr
		}
	}

	tx := db.Create(&rm)
	if tx.Error != nil {
		return types.Roadmap{}, tx.Error
	}

	var createdRoadmap types.Roadmap
	query := db.Where("roadmap_id = ?", rm.RoadmapID).
		Preload("Phases", func(db *gorm.DB) *gorm.DB {
			return db.Order("order_index ASC")
		}).
		Preload("Phases.Milestones", func(db *gorm.DB) *gorm.DB {
			return db.Order("order_index ASC")
		}).
		Preload("Phases.Milestones.Spikes").
		Preload("Phases.Milestones.Risks").
		Preload("Phases.Milestones.Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Phases.Milestones.Tasks.Steps", func(db *gorm.DB) *gorm.DB {
			return db.Order("number ASC")
		}).
		Preload("Milestones", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Milestones.Spikes").
		Preload("Milestones.Risks").
		Preload("Milestones.Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Milestones.Tasks.Steps", func(db *gorm.DB) *gorm.DB {
			return db.Order("number ASC")
		})

	if err := query.First(&createdRoadmap).Error; err != nil {
		return types.Roadmap{}, err
	}

	return createdRoadmap, nil
}

func GetRoadmapsByUser(c *gin.Context) []types.Roadmap {
	var roadmaps []types.Roadmap
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		log.Println("missing or invalid user_id")
		return roadmaps
	}

	// Check if archived roadmaps should be included
	includeArchived := c.Query("include_archived") == "true"

	// Query the roadmap table for all roadmaps with this user_id
	query := db.Where("user_id = ?", user_id)

	// Filter out archived roadmaps by default
	if !includeArchived {
		query = query.Where("archived = ?", false)
	}

	result := query.
		Preload("Phases", func(db *gorm.DB) *gorm.DB {
			return db.Order("order_index ASC")
		}).
		Preload("Phases.Milestones", func(db *gorm.DB) *gorm.DB {
			return db.Order("order_index ASC")
		}).
		Preload("Phases.Milestones.Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Phases.Milestones.Tasks.Steps", func(db *gorm.DB) *gorm.DB {
			return db.Order("number ASC")
		}).
		Preload("Milestones", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Milestones.Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Milestones.Tasks.Steps", func(db *gorm.DB) *gorm.DB {
			return db.Order("number ASC")
		}).Find(&roadmaps)
	if result.Error != nil {
		log.Println("Error fetching roadmaps:", result.Error)
	}

	return roadmaps
}

// UpdatePhaseStatus updates the status of a phase by ID
func UpdatePhaseStatus(phaseID string, status string) error {
	result := db.Model(&types.Phase{}).Where("phase_id = ?", phaseID).Update("status", status)
	return result.Error
}

// UpdateMilestoneStatus updates the status of a milestone by ID
func UpdateMilestoneStatus(milestoneID string, status string) error {
	result := db.Model(&types.Milestone{}).Where("milestone_id = ?", milestoneID).Update("status", status)
	return result.Error
}

// GetRoadmapWithStrategicView loads the strategic overview (phases with milestones).
// Tasks are loaded (but not steps) since milestone status is computed from tasks.
func GetRoadmapWithStrategicView(c *gin.Context, roadmapID string) types.Roadmap {
	var roadmap types.Roadmap
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		log.Println("missing or invalid user_id")
		return roadmap
	}

	result := db.Where("user_id = ?", user_id).Where("roadmap_id = ?", roadmapID).
		Preload("Phases", func(db *gorm.DB) *gorm.DB {
			return db.Order("order_index ASC")
		}).
		Preload("Phases.Milestones", func(db *gorm.DB) *gorm.DB {
			return db.Order("order_index ASC")
		}).
		Preload("Phases.Milestones.Spikes").
		Preload("Phases.Milestones.Risks").
		Preload("Phases.Milestones.Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		First(&roadmap)

	if result.Error != nil {
		log.Println("Error fetching roadmap strategic view:", result.Error)
	}

	// Compute all statuses dynamically based on current date/state, judging
	// overdue against the owner's local day.
	roadmap.ComputeAllStatusesInLocation(resolveUserLocation(roadmap.UserID))

	return roadmap
}

// GetRoadmapFull loads the complete roadmap with phases, milestones, tasks, and steps
func GetRoadmapFull(c *gin.Context, roadmapID string) types.Roadmap {
	var roadmap types.Roadmap
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		log.Println("missing or invalid user_id")
		return roadmap
	}

	result := db.Where("user_id = ?", user_id).Where("roadmap_id = ?", roadmapID).
		Preload("Phases", func(db *gorm.DB) *gorm.DB {
			return db.Order("order_index ASC")
		}).
		Preload("Phases.Milestones", func(db *gorm.DB) *gorm.DB {
			return db.Order("order_index ASC")
		}).
		Preload("Phases.Milestones.Spikes").
		Preload("Phases.Milestones.Risks").
		Preload("Phases.Milestones.Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Phases.Milestones.Tasks.Steps", func(db *gorm.DB) *gorm.DB {
			return db.Order("number ASC")
		}).
		Preload("Milestones", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Milestones.Spikes").
		Preload("Milestones.Risks").
		Preload("Milestones.Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Milestones.Tasks.Steps", func(db *gorm.DB) *gorm.DB {
			return db.Order("number ASC")
		}).
		First(&roadmap)

	if result.Error != nil {
		log.Println("Error fetching full roadmap:", result.Error)
	}

	// Compute all statuses dynamically based on current date/state, judging
	// overdue against the owner's local day.
	roadmap.ComputeAllStatusesInLocation(resolveUserLocation(roadmap.UserID))

	return roadmap
}

func GetRoadmap(c *gin.Context, roadmapID string) types.Roadmap {
	var roadmap types.Roadmap
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		log.Println("missing or invalid user_id")
		return roadmap
	}

	// Query the roadmap table for all roadmaps with this user_id
	result := db.Where("user_id = ?", user_id).Where("roadmap_id = ?", roadmapID).
		Preload("Milestones", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Milestones.Spikes").
		Preload("Milestones.Risks").
		Preload("Milestones.Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Milestones.Tasks.Steps", func(db *gorm.DB) *gorm.DB {
			return db.Order("number ASC")
		}).Find(&roadmap)
	if result.Error != nil {
		log.Println("Error fetching roadmap:", result.Error)
	}

	// Compute all statuses dynamically based on current date/state, judging
	// overdue against the owner's local day.
	roadmap.ComputeAllStatusesInLocation(resolveUserLocation(roadmap.UserID))

	return roadmap
}

func UpdateRoadmap(c *gin.Context, roadmapID string, rm types.Roadmap) types.Roadmap {
	var roadmap types.Roadmap
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		log.Println("missing or invalid user_id")
		return roadmap
	}

	// Fetch the existing roadmap
	result := db.Where("user_id = ?", user_id).Where("roadmap_id = ?", roadmapID).
		Preload("Phases.Milestones.Tasks.Steps").
		Preload("Milestones.Tasks.Steps").
		First(&roadmap)
	if result.Error != nil {
		log.Println("Error fetching roadmap:", result.Error)
		return roadmap
	}

	// Use GORM's Updates method to only update non-zero fields
	updateMap := make(map[string]interface{})
	if rm.Goal != "" {
		updateMap["goal"] = rm.Goal
	}
	if rm.Description != "" {
		updateMap["description"] = rm.Description
	}
	if rm.Days != 0 {
		updateMap["days"] = rm.Days
	}
	// Handle boolean field explicitly since Updates ignores zero values
	if rm.Completed != roadmap.Completed {
		updateMap["completed"] = rm.Completed
	}
	// Compare pointer values, not addresses (nil check + time comparison)
	if (rm.StartDate != nil && roadmap.StartDate == nil) ||
		(rm.StartDate != nil && roadmap.StartDate != nil && !rm.StartDate.Equal(*roadmap.StartDate)) {
		updateMap["start_date"] = rm.StartDate
	}
	if rm.CurrentSkillLevel != "" {
		updateMap["current_skill_level"] = rm.CurrentSkillLevel
	}
	// if !rm.StartDate.IsZero() {
	// 	updateMap["start_date"] = rm.StartDate
	// }

	if len(updateMap) > 0 {
		updateResult := db.Model(&roadmap).Updates(updateMap)
		if updateResult.Error != nil {
			log.Println("Error updating roadmap:", updateResult.Error)
			return roadmap
		}
		// Update the roadmap struct with the new values
		for key, value := range updateMap {
			switch key {
			case "goal":
				roadmap.Goal = value.(string)
			case "description":
				roadmap.Description = value.(string)
			case "days":
				roadmap.Days = value.(int)
			case "completed":
				roadmap.Completed = value.(bool)
			case "start_date":
				roadmap.StartDate = value.(*time.Time)
			case "current_skill_level":
				roadmap.CurrentSkillLevel = value.(string)
			}
		}
	}

	// Check if all milestones are completed to auto-complete roadmap
	if shouldCompleteRoadmap(roadmap.RoadmapID) {
		db.Model(&roadmap).Update("completed", true)
		roadmap.Completed = true
	}

	// Fetch updated roadmap with associations
	db.Where("roadmap_id = ?", roadmapID).
		Preload("Phases", func(db *gorm.DB) *gorm.DB {
			return db.Order("order_index ASC")
		}).
		Preload("Phases.Milestones", func(db *gorm.DB) *gorm.DB {
			return db.Order("order_index ASC")
		}).
		Preload("Phases.Milestones.Spikes").
		Preload("Phases.Milestones.Risks").
		Preload("Phases.Milestones.Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Phases.Milestones.Tasks.Steps", func(db *gorm.DB) *gorm.DB {
			return db.Order("number ASC")
		}).
		Preload("Milestones", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Milestones.Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Milestones.Tasks.Steps", func(db *gorm.DB) *gorm.DB {
			return db.Order("number ASC")
		}).
		First(&roadmap)

	return roadmap
}

func DeleteRoadmap(c *gin.Context, roadmapID string) error {
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		return errors.New("missing or invalid user_id")
	}

	// Delete the roadmap for this user and roadmapID
	result := db.Where("user_id = ?", user_id).Where("roadmap_id = ?", roadmapID).Delete(&types.Roadmap{})
	if result.Error != nil {
		log.Println("Error deleting roadmap:", result.Error)
		return result.Error
	}

	return nil
}

func GetMilestonesByRoadmap(c *gin.Context, roadmapID string) []types.Milestone {
	var milestones []types.Milestone
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		return []types.Milestone{}
	}

	results := db.Where("user_id = ?", user_id).Where("roadmap_id = ?", roadmapID).Order("day ASC").Preload("Tasks", func(db *gorm.DB) *gorm.DB {
		return db.Order("day ASC")
	}).Preload("Tasks.Steps", func(db *gorm.DB) *gorm.DB {
		return db.Order("number ASC")
	}).Find(&milestones)

	if results.Error != nil {
		log.Println("Error fetching milestones:", results.Error)
	}

	return milestones
}

// GetMilestoneForGeneration loads a milestone with its strategic metadata
// (Spikes, Risks) and Tasks/Steps preloaded. Intended for background AI
// generation flows that need the full strategic context to build prompts.
// Returns an empty milestone if not found or not owned by userID.
func GetMilestoneForGeneration(userID, milestoneID string) types.Milestone {
	var milestone types.Milestone
	if userID == "" {
		return types.Milestone{}
	}

	result := db.Where("user_id = ?", userID).Where("milestone_id = ?", milestoneID).
		Preload("Spikes").
		Preload("Risks").
		Preload("Tasks", func(db *gorm.DB) *gorm.DB {
			return db.Order("day ASC")
		}).
		Preload("Tasks.Steps", func(db *gorm.DB) *gorm.DB {
			return db.Order("number ASC")
		}).
		First(&milestone)

	if result.Error != nil {
		log.Println("Error fetching milestone for generation:", result.Error)
	}

	return milestone
}

func GetMilestone(c *gin.Context, milestoneID string) types.Milestone {
	var milestone types.Milestone
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		return types.Milestone{}
	}

	result := db.Where("user_id = ?", user_id).Where("milestone_id = ?", milestoneID).Preload("Tasks", func(db *gorm.DB) *gorm.DB {
		return db.Order("day ASC")
	}).Preload("Tasks.Steps", func(db *gorm.DB) *gorm.DB {
		return db.Order("number ASC")
	}).First(&milestone)

	if result.Error != nil {
		log.Println("Error fetching milestone:", result.Error)
	}

	return milestone
}

func UpdateMilestone(c *gin.Context, milestoneID string, updatedMilestone types.Milestone) types.Milestone {
	var milestone types.Milestone
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		return types.Milestone{}
	}

	result := db.Where("user_id = ?", user_id).Where("milestone_id = ?", milestoneID).Preload("Tasks", func(db *gorm.DB) *gorm.DB {
		return db.Order("day ASC")
	}).Preload("Tasks.Steps", func(db *gorm.DB) *gorm.DB {
		return db.Order("number ASC")
	}).First(&milestone)

	if result.Error != nil {
		log.Println("Error fetching milestone:", result.Error)
		return types.Milestone{}
	}

	// Use GORM's Updates method to only update non-zero fields
	updateMap := make(map[string]interface{})
	if updatedMilestone.SubGoal != "" {
		updateMap["sub_goal"] = updatedMilestone.SubGoal
	}
	if updatedMilestone.Description != "" {
		updateMap["description"] = updatedMilestone.Description
	}
	if updatedMilestone.Day != 0 {
		updateMap["day"] = updatedMilestone.Day
	}
	// Handle boolean field explicitly since Updates ignores zero values
	if updatedMilestone.Reached != milestone.Reached {
		updateMap["reached"] = updatedMilestone.Reached
	}
	// Compare pointer values, not addresses (nil check + time comparison)
	if (updatedMilestone.Date != nil && milestone.Date == nil) ||
		(updatedMilestone.Date != nil && milestone.Date != nil && !updatedMilestone.Date.Equal(*milestone.Date)) {
		updateMap["date"] = updatedMilestone.Date
	}

	if len(updateMap) > 0 {
		updateResult := db.Model(&milestone).Updates(updateMap)
		if updateResult.Error != nil {
			log.Println("Error updating milestone:", updateResult.Error)
			return types.Milestone{}
		}
		// Update the milestone struct with the new values
		for key, value := range updateMap {
			switch key {
			case "sub_goal":
				milestone.SubGoal = value.(string)
			case "description":
				milestone.Description = value.(string)
			case "day":
				milestone.Day = value.(int)
			case "reached":
				milestone.Reached = value.(bool)
			case "date":
				milestone.Date = value.(*time.Time)
			}
		}

		// Recompute status if reached changed
		if _, hasReached := updateMap["reached"]; hasReached {
			_ = RecomputeAndSaveStatuses(milestone.RoadmapID)
		}
	}

	// Check if all tasks are completed to auto-complete milestone
	if shouldCompleteMilestone(milestone.MilestoneID) {
		db.Model(&types.Milestone{}).Where("milestone_id = ?", milestone.MilestoneID).Update("reached", true)

		// Check if this completion should trigger roadmap completion
		if shouldCompleteRoadmap(milestone.RoadmapID) {
			db.Model(&types.Roadmap{}).Where("roadmap_id = ?", milestone.RoadmapID).Update("completed", true)
		}

		// Recompute and save all statuses
		_ = RecomputeAndSaveStatuses(milestone.RoadmapID)
	}

	// Fetch updated milestone with associations
	db.Where("milestone_id = ?", milestoneID).Preload("Tasks", func(db *gorm.DB) *gorm.DB {
		return db.Order("day ASC")
	}).Preload("Tasks.Steps", func(db *gorm.DB) *gorm.DB {
		return db.Order("number ASC")
	}).First(&milestone)

	return milestone
}

func CreateMilestone(c *gin.Context, roadmapID string, milestone types.Milestone) (types.Milestone, error) {
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		return types.Milestone{}, errors.New("missing or invalid user_id")
	}

	milestone.UserID = user_id.(string)
	milestone.RoadmapID = roadmapID

	for i := range milestone.Tasks {
		milestone.Tasks[i].UserID = milestone.UserID
		milestone.Tasks[i].RoadmapID = milestone.RoadmapID
		milestone.Tasks[i].MilestoneID = milestone.MilestoneID
		for j := range milestone.Tasks[i].Steps {
			milestone.Tasks[i].Steps[j].TaskID = milestone.Tasks[i].TaskID
		}
	}

	tx := db.Create(&milestone)
	if tx.Error != nil {
		return types.Milestone{}, tx.Error
	}

	var createdMilestone types.Milestone
	if err := db.Where("milestone_id = ?", milestone.MilestoneID).Preload("Tasks.Steps").First(&createdMilestone).Error; err != nil {
		return types.Milestone{}, err
	}

	return createdMilestone, nil
}

func DeleteMilestone(c *gin.Context, milestoneID string) error {
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		return errors.New("missing or invalid user_id")
	}

	result := db.Where("user_id = ?", user_id).Where("milestone_id = ?", milestoneID).Delete(&types.Milestone{})
	if result.Error != nil {
		log.Println("Error deleting milestone:", result.Error)
		return result.Error
	}

	return nil
}

func CreateDraftRoadmap(c *gin.Context, draft *types.Roadmap) error {
	user_id, exists := c.Get("user_id")
	if !exists || user_id == "" {
		return errors.New("missing or invalid user_id")
	}

	userIDStr := user_id.(string)

	// Ensure user exists in database
	var existingUser types.User
	userResult := db.Where("user_id = ?", userIDStr).First(&existingUser)
	if userResult.Error == gorm.ErrRecordNotFound {
		user := types.User{
			UserID:    userIDStr,
			CreatedAt: time.Now(),
		}
		if err := db.Create(&user).Error; err != nil {
			return errors.New("failed to create user: " + err.Error())
		}
	} else if userResult.Error != nil {
		return errors.New("failed to check user existence: " + userResult.Error.Error())
	}

	// Set user ID (should already be set, but ensure it)
	draft.UserID = userIDStr

	// Create the draft roadmap (no nested structures yet)
	return db.Create(draft).Error
}

func UpdateRoadmapWithGeneration(ctx context.Context, roadmap *types.Roadmap) error {
	// Generate UUIDs for all nested entities (Phases, Milestones, etc.)
	// Note: RoadmapID should already be set from the draft

	// Handle Phases and their nested Milestones
	for i := range roadmap.Phases {
		roadmap.Phases[i].PhaseID = uuid.NewString()
		roadmap.Phases[i].RoadmapID = roadmap.RoadmapID
		if roadmap.Phases[i].Status == "" {
			roadmap.Phases[i].Status = string(types.StatusNotStarted)
		}

		for j := range roadmap.Phases[i].Milestones {
			milestoneID := uuid.NewString()
			roadmap.Phases[i].Milestones[j].MilestoneID = milestoneID
			roadmap.Phases[i].Milestones[j].RoadmapID = roadmap.RoadmapID
			roadmap.Phases[i].Milestones[j].UserID = roadmap.UserID
			phaseID := roadmap.Phases[i].PhaseID
			roadmap.Phases[i].Milestones[j].PhaseID = &phaseID
			if roadmap.Phases[i].Milestones[j].Status == "" {
				roadmap.Phases[i].Milestones[j].Status = string(types.StatusNotStarted)
			}

			// Generate UUIDs for Spikes
			for k := range roadmap.Phases[i].Milestones[j].Spikes {
				roadmap.Phases[i].Milestones[j].Spikes[k].SpikeID = uuid.NewString()
				roadmap.Phases[i].Milestones[j].Spikes[k].MilestoneID = milestoneID
			}

			// Generate UUIDs for Risks
			for k := range roadmap.Phases[i].Milestones[j].Risks {
				roadmap.Phases[i].Milestones[j].Risks[k].RiskID = uuid.NewString()
				roadmap.Phases[i].Milestones[j].Risks[k].MilestoneID = milestoneID
			}

			// Generate UUIDs for Tasks and Steps
			for k := range roadmap.Phases[i].Milestones[j].Tasks {
				roadmap.Phases[i].Milestones[j].Tasks[k].TaskID = uuid.NewString()
				roadmap.Phases[i].Milestones[j].Tasks[k].MilestoneID = milestoneID
				roadmap.Phases[i].Milestones[j].Tasks[k].RoadmapID = roadmap.RoadmapID
				roadmap.Phases[i].Milestones[j].Tasks[k].UserID = roadmap.UserID
				if roadmap.Phases[i].Milestones[j].Tasks[k].Status == "" {
					roadmap.Phases[i].Milestones[j].Tasks[k].Status = string(types.StatusNotStarted)
				}

				for l := range roadmap.Phases[i].Milestones[j].Tasks[k].Steps {
					roadmap.Phases[i].Milestones[j].Tasks[k].Steps[l].StepID = uuid.NewString()
					roadmap.Phases[i].Milestones[j].Tasks[k].Steps[l].TaskID = roadmap.Phases[i].Milestones[j].Tasks[k].TaskID
				}
			}
		}
	}

	// Handle top-level Milestones (for backward compatibility)
	for i := range roadmap.Milestones {
		if roadmap.Milestones[i].MilestoneID == "" {
			roadmap.Milestones[i].MilestoneID = uuid.NewString()
		}
		roadmap.Milestones[i].RoadmapID = roadmap.RoadmapID
		roadmap.Milestones[i].UserID = roadmap.UserID
		if roadmap.Milestones[i].Status == "" {
			roadmap.Milestones[i].Status = string(types.StatusNotStarted)
		}

		// Generate UUIDs for Spikes
		for k := range roadmap.Milestones[i].Spikes {
			roadmap.Milestones[i].Spikes[k].SpikeID = uuid.NewString()
			roadmap.Milestones[i].Spikes[k].MilestoneID = roadmap.Milestones[i].MilestoneID
		}

		// Generate UUIDs for Risks
		for k := range roadmap.Milestones[i].Risks {
			roadmap.Milestones[i].Risks[k].RiskID = uuid.NewString()
			roadmap.Milestones[i].Risks[k].MilestoneID = roadmap.Milestones[i].MilestoneID
		}

		for j := range roadmap.Milestones[i].Tasks {
			roadmap.Milestones[i].Tasks[j].TaskID = uuid.NewString()
			roadmap.Milestones[i].Tasks[j].MilestoneID = roadmap.Milestones[i].MilestoneID
			roadmap.Milestones[i].Tasks[j].RoadmapID = roadmap.RoadmapID
			roadmap.Milestones[i].Tasks[j].UserID = roadmap.UserID
			if roadmap.Milestones[i].Tasks[j].Status == "" {
				roadmap.Milestones[i].Tasks[j].Status = string(types.StatusNotStarted)
			}

			for k := range roadmap.Milestones[i].Tasks[j].Steps {
				roadmap.Milestones[i].Tasks[j].Steps[k].StepID = uuid.NewString()
				roadmap.Milestones[i].Tasks[j].Steps[k].TaskID = roadmap.Milestones[i].Tasks[j].TaskID
			}
		}
	}

	// Update the roadmap with full save of all associations
	// FullSaveAssociations ensures nested entities (Phases, Milestones, etc.) are saved
	return db.Session(&gorm.Session{FullSaveAssociations: true}).Updates(roadmap).Error
}

func UpdateRoadmapGenerationStatus(ctx context.Context, roadmapID, status string) error {
	return db.Model(&types.Roadmap{}).
		Where("roadmap_id = ?", roadmapID).
		Update("generation_status", status).Error
}

// SaveNextMilestone persists the AI-generated adjustments and new tasks for a
// milestone in the "generate next milestone" flow. Runs inside a transaction:
//
//  1. If adjustments.Adjusted, apply non-sentinel scalar field overrides to the
//     milestone row, and replace Spikes/Risks when non-empty arrays are returned.
//  2. Delete any existing tasks for this milestone (steps cascade via
//     OnDelete:CASCADE on types.Task.Steps).
//  3. Insert the new tasks with fresh UUIDs, correct foreign keys, and nested
//     steps.
//
// After commit, recompute phase/roadmap statuses.
//
// TODO: revisit Spikes/Risks replace-all behavior — may clobber user edits.
// Consider merge strategy or only replacing when review explicitly surfaces
// new items.
func SaveNextMilestone(
	ctx context.Context,
	milestoneID string,
	adjustments *types.MilestoneAdjustments,
	tasks []types.Task,
) error {
	// Load the existing milestone for foreign-key values (roadmap_id, user_id).
	var existing types.Milestone
	if err := db.Where("milestone_id = ?", milestoneID).First(&existing).Error; err != nil {
		return err
	}

	// Resolved before the transaction opens so the lookup isn't a read inside it.
	loc := resolveUserLocation(existing.UserID)

	err := db.Transaction(func(tx *gorm.DB) error {
		// 1. Apply milestone adjustments (if any)
		if adjustments != nil && adjustments.Adjusted {
			updates := map[string]interface{}{}
			if adjustments.SubGoal != "" {
				updates["sub_goal"] = adjustments.SubGoal
			}
			if adjustments.Description != "" {
				updates["description"] = adjustments.Description
			}
			if adjustments.AcceptanceTest != "" {
				updates["acceptance_test"] = adjustments.AcceptanceTest
			}
			if adjustments.DurationDaysMin > 0 {
				updates["duration_days_min"] = adjustments.DurationDaysMin
			}
			if adjustments.DurationDaysMax > 0 {
				updates["duration_days_max"] = adjustments.DurationDaysMax
			}
			if adjustments.ResourcesForecast != "" {
				updates["resources_forecast"] = adjustments.ResourcesForecast
			}

			if len(updates) > 0 {
				if err := tx.Model(&types.Milestone{}).
					Where("milestone_id = ?", milestoneID).
					Updates(updates).Error; err != nil {
					return err
				}
			}

			// Replace Spikes if a non-empty array is returned
			if len(adjustments.Spikes) > 0 {
				if err := tx.Where("milestone_id = ?", milestoneID).Delete(&types.Spike{}).Error; err != nil {
					return err
				}
				newSpikes := make([]types.Spike, len(adjustments.Spikes))
				for i, s := range adjustments.Spikes {
					newSpikes[i] = types.Spike{
						SpikeID:     uuid.NewString(),
						MilestoneID: milestoneID,
						Description: s.Description,
						TimeboxDays: s.TimeboxDays,
					}
				}
				if err := tx.Create(&newSpikes).Error; err != nil {
					return err
				}
			}

			// Replace Risks if a non-empty array is returned
			if len(adjustments.Risks) > 0 {
				if err := tx.Where("milestone_id = ?", milestoneID).Delete(&types.Risk{}).Error; err != nil {
					return err
				}
				newRisks := make([]types.Risk, len(adjustments.Risks))
				for i, r := range adjustments.Risks {
					newRisks[i] = types.Risk{
						RiskID:      uuid.NewString(),
						MilestoneID: milestoneID,
						Description: r.Description,
						Severity:    r.Severity,
					}
				}
				if err := tx.Create(&newRisks).Error; err != nil {
					return err
				}
			}
		}

		// 2. Delete existing tasks for this milestone. Steps cascade via
		// OnDelete:CASCADE on the Task->Steps foreign key.
		if err := tx.Where("milestone_id = ?", milestoneID).Delete(&types.Task{}).Error; err != nil {
			return err
		}

		// 3. Compute anchor date for new tasks. The roadmap is already started,
		// so we need to set dates directly rather than waiting for a /start call.
		//
		// Anchor = later of milestone.Date or today — this respects the original
		// plan when the user is on schedule, but avoids placing tasks in the past
		// if they've fallen behind. Both sides are taken as calendar days in the
		// owner's timezone, so a user generating tasks on their evening still
		// gets the first one dated today.
		todayAnchor := types.ScheduleDayIn(types.Now(), loc)
		anchor := todayAnchor
		if existing.Date != nil {
			milestoneAnchor := types.ScheduleDayIn(*existing.Date, loc)
			if milestoneAnchor.After(todayAnchor) {
				anchor = milestoneAnchor
			}
		}

		// 4. Assign IDs/foreign keys + dates, then insert new tasks with nested steps.
		//
		// Days are rebased onto the lowest one the model returned, which puts the
		// first task on the anchor whether it numbered from 0, from 1, or from the
		// milestone's global day.
		//
		// The stored Day is roadmap-global (milestone Day + offset), the same as
		// plan import writes it. Storing the model's milestone-relative day as-is
		// is what made a restart pile every milestone's tasks onto the first
		// couple of weeks: scheduleRoadmapDates re-dates tasks from Day, and a
		// relative day 0 read as "the roadmap's first day".
		dayZero := minTaskDay(tasks)
		var earliestTaskDate *time.Time
		if len(tasks) > 0 {
			for i := range tasks {
				tasks[i].TaskID = uuid.NewString()
				tasks[i].MilestoneID = milestoneID
				tasks[i].RoadmapID = existing.RoadmapID
				tasks[i].UserID = existing.UserID
				if tasks[i].Status == "" {
					tasks[i].Status = string(types.StatusNotStarted)
				}

				offset := types.ScheduleOffset(tasks[i].Day, dayZero)
				tasks[i].Day = existing.Day + offset
				taskDate := anchor.AddDate(0, 0, offset)
				tasks[i].Date = &taskDate
				if earliestTaskDate == nil || taskDate.Before(*earliestTaskDate) {
					td := taskDate
					earliestTaskDate = &td
				}

				for j := range tasks[i].Steps {
					tasks[i].Steps[j].StepID = uuid.NewString()
					tasks[i].Steps[j].TaskID = tasks[i].TaskID
				}
			}

			if err := tx.Create(&tasks).Error; err != nil {
				return err
			}
		}

		// 5. Re-date the milestone to match the earliest task date, so the UI
		// reflects the actual start of tactical work (not a stale planned date).
		if earliestTaskDate != nil {
			if err := tx.Model(&types.Milestone{}).
				Where("milestone_id = ?", milestoneID).
				Update("date", *earliestTaskDate).Error; err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Recompute statuses outside the transaction (it reloads the roadmap).
	if recomputeErr := RecomputeAndSaveStatuses(existing.RoadmapID); recomputeErr != nil {
		log.Printf("SaveNextMilestone: failed to recompute statuses for roadmap %s: %v", existing.RoadmapID, recomputeErr)
	}

	return nil
}

// minTaskDay returns the lowest Day in tasks, or 0 when there are none.
func minTaskDay(tasks []types.Task) int {
	if len(tasks) == 0 {
		return 0
	}
	minDay := tasks[0].Day
	for i := range tasks {
		if tasks[i].Day < minDay {
			minDay = tasks[i].Day
		}
	}
	return minDay
}
