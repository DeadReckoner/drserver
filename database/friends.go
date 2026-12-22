package database

import (
	"errors"
	"log"
	"sort"
	"time"

	"dr/server/types"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// GetFriendshipStatus returns the friendship status between two users
// Returns "accepted", "pending", or "none"
func GetFriendshipStatus(userID1, userID2 string) string {
	var friendship types.Friendship
	result := db.Where(
		"((requester_id = ? AND addressee_id = ?) OR (requester_id = ? AND addressee_id = ?)) AND status IN (?, ?)",
		userID1, userID2, userID2, userID1, "pending", "accepted",
	).First(&friendship)

	if result.Error != nil {
		return "none"
	}

	return friendship.Status
}

// CreateFriendRequest creates a new friend request
func CreateFriendRequest(c *gin.Context, addresseeID string) (types.Friendship, error) {
	requesterID, exists := c.Get("user_id")
	if !exists || requesterID == "" {
		return types.Friendship{}, errors.New("missing or invalid user_id")
	}

	requesterIDStr := requesterID.(string)

	// Validate requester exists
	var requester types.User
	if err := db.Where("user_id = ?", requesterIDStr).First(&requester).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return types.Friendship{}, errors.New("requester user not found - please create your profile first")
		}
		return types.Friendship{}, err
	}

	// Validate addressee exists
	var addressee types.User
	if err := db.Where("user_id = ?", addresseeID).First(&addressee).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return types.Friendship{}, errors.New("addressee user not found")
		}
		return types.Friendship{}, err
	}

	// Check if trying to friend yourself
	if requesterIDStr == addresseeID {
		return types.Friendship{}, errors.New("cannot send friend request to yourself")
	}

	// Block gate: a block in either direction prevents (re-)connecting. Only the
	// blocker can lift their block and re-invite; the blocked user is refused.
	if BlockExistsBetween(requesterIDStr, addresseeID) {
		return types.Friendship{}, errors.New("cannot send friend request to this user")
	}

	// Check if friendship already exists (in either direction)
	var existingFriendship types.Friendship
	result := db.Where(
		"((requester_id = ? AND addressee_id = ?) OR (requester_id = ? AND addressee_id = ?))",
		requesterIDStr, addresseeID, addresseeID, requesterIDStr,
	).First(&existingFriendship)

	if result.Error == nil {
		// Friendship record exists
		if existingFriendship.Status == "accepted" {
			return types.Friendship{}, errors.New("users are already friends")
		}
		if existingFriendship.Status == "pending" {
			return types.Friendship{}, errors.New("friend request already exists")
		}
		// If rejected, delete the old record to allow a fresh request
		if existingFriendship.Status == "rejected" {
			if err := db.Delete(&existingFriendship).Error; err != nil {
				return types.Friendship{}, err
			}
		}
	}

	// Create new friend request
	friendship := types.Friendship{
		RequesterID: requesterIDStr,
		AddresseeID: addresseeID,
		Status:      "pending",
	}

	if err := db.Create(&friendship).Error; err != nil {
		return types.Friendship{}, err
	}

	return friendship, nil
}

// GetFriendRequests returns all pending friend requests for the user (both sent and received)
func GetFriendRequests(c *gin.Context) []types.Friendship {
	var friendships []types.Friendship
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		log.Println("missing or invalid user_id")
		return []types.Friendship{}
	}

	result := db.Where("(requester_id = ? OR addressee_id = ?) AND status = ?", userID, userID, "pending").
		Preload("Requester").
		Preload("Addressee").
		Order("created_at DESC").
		Find(&friendships)

	if result.Error != nil {
		log.Println("Error fetching friend requests:", result.Error)
		return []types.Friendship{}
	}

	return friendships
}

// GetFriends returns all accepted friendships for the user
// GetFriends returns the caller's accepted friendships.
//
// A failed lookup is returned as an error, never as an empty list: to the app
// an empty list means "this person has no friends", and it acts on that (it
// shows "No friends found", and offers to remove an Anchor who is missing
// from the list).
func GetFriends(c *gin.Context) ([]types.Friendship, error) {
	var friendships []types.Friendship
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		log.Println("missing or invalid user_id")
		return []types.Friendship{}, errors.New("missing or invalid user_id")
	}

	result := db.Where("(requester_id = ? OR addressee_id = ?) AND status = ?", userID, userID, "accepted").
		Preload("Requester").
		Preload("Addressee").
		Order("created_at DESC").
		Find(&friendships)

	if result.Error != nil {
		log.Println("Error fetching friends:", result.Error)
		return []types.Friendship{}, result.Error
	}

	return friendships, nil
}

// GetFriendProfile returns a friend's profile with allowed roadmaps and habits
func GetFriendProfile(c *gin.Context, friendUserID string) (types.User, []types.Roadmap, []types.Habit, error) {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return types.User{}, nil, nil, errors.New("missing or invalid user_id")
	}

	userIDStr := userID.(string)

	// Fetch the friendship between current user and friend
	var friendship types.Friendship
	result := db.Where(
		"((requester_id = ? AND addressee_id = ?) OR (requester_id = ? AND addressee_id = ?)) AND status = ?",
		userIDStr, friendUserID, friendUserID, userIDStr, "accepted",
	).First(&friendship)

	if result.Error != nil {
		if result.Error == gorm.ErrRecordNotFound {
			return types.User{}, nil, nil, errors.New("you are not friends with this user")
		}
		return types.User{}, nil, nil, result.Error
	}

	// Get friend's user info
	var friendUser types.User
	if err := db.Where("user_id = ?", friendUserID).First(&friendUser).Error; err != nil {
		return types.User{}, nil, nil, err
	}

	// Get roadmaps where the current user is the anchor
	// Friends can only see roadmaps they are anchoring for accountability
	var roadmaps []types.Roadmap
	db.Where("user_id = ? AND anchor_id = ?", friendUserID, userIDStr).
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
		Find(&roadmaps)

	// Get habits where the current user is the anchor
	var habits []types.Habit
	db.Where("user_id = ? AND anchor_id = ? AND archived = false", friendUserID, userIDStr).
		Preload("Completions").
		Find(&habits)

	// Every habit serializes a "steps" list, so it has to be the real one:
	// without this an anchor would be told the habit has no steps.
	if err := AttachHabitSteps(habits); err != nil {
		return types.User{}, nil, nil, err
	}

	return friendUser, roadmaps, habits, nil
}

// RemoveFriend deletes a friendship between the current user and the specified friend.
// This also deletes the message thread between the two users.
func RemoveFriend(c *gin.Context, friendUserID string) error {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return errors.New("missing or invalid user_id")
	}

	userIDStr := userID.(string)

	// Find the friendship in either direction
	var friendship types.Friendship
	result := db.Where(
		"((requester_id = ? AND addressee_id = ?) OR (requester_id = ? AND addressee_id = ?))",
		userIDStr, friendUserID, friendUserID, userIDStr,
	).First(&friendship)

	if result.Error != nil {
		if result.Error == gorm.ErrRecordNotFound {
			return errors.New("friendship not found")
		}
		return result.Error
	}

	// Delete the friendship
	if err := db.Delete(&friendship).Error; err != nil {
		return err
	}

	// Delete the message thread between the two users
	if err := DeleteThreadBetweenUsers(c, userIDStr, friendUserID); err != nil {
		// Log the error but don't fail the friendship removal
		// The friendship is already deleted, thread cleanup is secondary
		log.Printf("Warning: failed to delete thread between %s and %s: %v", userIDStr, friendUserID, err)
	}

	return nil
}

// BlockUser blocks blockedUserID on behalf of the current user ("Remove &
// Block"). It records the block, then tears down any existing friendship and
// message thread. Blocking does not require an existing friendship, so a
// missing friendship is not an error. Idempotent.
func BlockUser(c *gin.Context, blockedUserID string) error {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return errors.New("missing or invalid user_id")
	}
	blockerID := userID.(string)
	if blockerID == blockedUserID {
		return errors.New("cannot block yourself")
	}

	if err := CreateBlock(blockerID, blockedUserID); err != nil {
		return err
	}

	// End the friendship + messaging. The block is independent of the
	// friendship, so a missing friendship is fine.
	if err := RemoveFriend(c, blockedUserID); err != nil && err.Error() != "friendship not found" {
		return err
	}
	return nil
}

// UnblockUser lifts the current user's block on blockedUserID, allowing them to
// re-invite that person. Only the blocker's own row is removed.
func UnblockUser(c *gin.Context, blockedUserID string) error {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return errors.New("missing or invalid user_id")
	}
	return RemoveBlock(userID.(string), blockedUserID)
}

// UpdateFriendshipStatus updates the status of a friend request (accept or reject)
func UpdateFriendshipStatus(c *gin.Context, friendshipID string, newStatus string) (types.Friendship, error) {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return types.Friendship{}, errors.New("missing or invalid user_id")
	}

	userIDStr := userID.(string)

	// Validate status
	if newStatus != "accepted" && newStatus != "rejected" {
		return types.Friendship{}, errors.New("invalid status: must be 'accepted' or 'rejected'")
	}

	// Fetch the friendship
	var friendship types.Friendship
	if err := db.Where("id = ?", friendshipID).First(&friendship).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return types.Friendship{}, errors.New("friendship not found")
		}
		return types.Friendship{}, err
	}

	// Verify current user is the addressee
	if friendship.AddresseeID != userIDStr {
		return types.Friendship{}, errors.New("only the addressee can respond to a friend request")
	}

	// Verify status is pending
	if friendship.Status != "pending" {
		return types.Friendship{}, errors.New("friend request is not pending")
	}

	// If rejected, update the status (keep record for audit trail)
	if newStatus == "rejected" {
		now := time.Now()
		friendship.Status = "rejected"
		friendship.UpdatedAt = &now
		if err := db.Save(&friendship).Error; err != nil {
			return types.Friendship{}, err
		}
		return friendship, nil
	}

	// If accepted, update status
	now := time.Now()
	friendship.Status = "accepted"
	friendship.UpdatedAt = &now

	if err := db.Save(&friendship).Error; err != nil {
		return types.Friendship{}, err
	}

	// Auto-create a thread between the two users
	thread, err := CreateThread(c, friendship.RequesterID, friendship.AddresseeID)
	if err != nil {
		// Log the error but don't fail the friendship acceptance
		// The thread can be created later if needed
		log.Printf("Warning: Failed to create thread for friendship %s: %v", friendshipID, err)
	} else {
		log.Printf("Thread %s created for friendship between %s and %s", thread.ThreadID, friendship.RequesterID, friendship.AddresseeID)
	}

	return friendship, nil
}

// CheckAreFriends checks if two users are friends (accepted status)
func CheckAreFriends(userID1, userID2 string) bool {
	var friendship types.Friendship
	result := db.Where(
		"((requester_id = ? AND addressee_id = ?) OR (requester_id = ? AND addressee_id = ?)) AND status = ?",
		userID1, userID2, userID2, userID1, "accepted",
	).First(&friendship)

	return result.Error == nil
}

// CreateAnchorRequest creates a new anchor request for a roadmap
func CreateAnchorRequest(c *gin.Context, roadmapID string, anchorUserID string) (types.AnchorRequest, error) {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return types.AnchorRequest{}, errors.New("missing or invalid user_id")
	}

	userIDStr := userID.(string)

	// Verify the roadmap exists and belongs to the requester
	var roadmap types.Roadmap
	if err := db.Where("roadmap_id = ? AND user_id = ?", roadmapID, userIDStr).First(&roadmap).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return types.AnchorRequest{}, errors.New("roadmap not found or you don't have permission")
		}
		return types.AnchorRequest{}, err
	}

	// Check if they are friends
	if !CheckAreFriends(userIDStr, anchorUserID) {
		return types.AnchorRequest{}, errors.New("you are not friends with this user")
	}

	// Check if there's already a request for this roadmap and anchor
	var existingRequest types.AnchorRequest
	result := db.Where("roadmap_id = ? AND anchor_id = ? AND target_type = ?", roadmapID, anchorUserID, types.TargetTypeRoadmap).First(&existingRequest)
	if result.Error == nil {
		if existingRequest.Status == "pending" {
			return types.AnchorRequest{}, errors.New("anchor request already exists for this roadmap")
		}
		// If rejected, delete the old record to allow a fresh request
		if existingRequest.Status == "rejected" {
			if err := db.Delete(&existingRequest).Error; err != nil {
				return types.AnchorRequest{}, err
			}
		}
	}

	// Check if the anchor is already assigned to this roadmap
	if roadmap.AnchorID != nil && *roadmap.AnchorID == anchorUserID {
		return types.AnchorRequest{}, errors.New("this user is already an anchor for this roadmap")
	}

	// Create the anchor request
	anchorRequest := types.AnchorRequest{
		TargetType:  types.TargetTypeRoadmap,
		RoadmapID:   &roadmapID,
		RequesterID: userIDStr,
		AnchorID:    anchorUserID,
		Status:      "pending",
		CreatedAt:   time.Now(),
	}

	if err := db.Create(&anchorRequest).Error; err != nil {
		return types.AnchorRequest{}, err
	}

	// Preload relationships
	db.Preload("Roadmap").Preload("Requester").Preload("Anchor").First(&anchorRequest, "request_id = ?", anchorRequest.RequestID)

	return anchorRequest, nil
}

// CreateHabitAnchorRequest creates a new anchor request for a habit
func CreateHabitAnchorRequest(c *gin.Context, habitID string, anchorUserID string) (types.AnchorRequest, error) {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return types.AnchorRequest{}, errors.New("missing or invalid user_id")
	}

	userIDStr := userID.(string)

	// Verify the habit exists and belongs to the requester
	var habit types.Habit
	if err := db.Where("habit_id = ? AND user_id = ?", habitID, userIDStr).First(&habit).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return types.AnchorRequest{}, errors.New("habit not found or you don't have permission")
		}
		return types.AnchorRequest{}, err
	}

	// Check if they are friends
	if !CheckAreFriends(userIDStr, anchorUserID) {
		return types.AnchorRequest{}, errors.New("you are not friends with this user")
	}

	// Check if there's already a pending request for this habit and anchor
	var existingRequest types.AnchorRequest
	result := db.Where("habit_id = ? AND anchor_id = ? AND target_type = ?", habitID, anchorUserID, types.TargetTypeHabit).First(&existingRequest)
	if result.Error == nil {
		if existingRequest.Status == "pending" {
			return types.AnchorRequest{}, errors.New("anchor request already exists for this habit")
		}
		// If rejected, delete the old record to allow a fresh request
		if existingRequest.Status == "rejected" {
			if err := db.Delete(&existingRequest).Error; err != nil {
				return types.AnchorRequest{}, err
			}
		}
	}

	// Check if the anchor is already assigned to this habit
	if habit.AnchorID != nil && *habit.AnchorID == anchorUserID {
		return types.AnchorRequest{}, errors.New("this user is already an anchor for this habit")
	}

	// Create the anchor request
	anchorRequest := types.AnchorRequest{
		TargetType:  types.TargetTypeHabit,
		HabitID:     &habitID,
		RequesterID: userIDStr,
		AnchorID:    anchorUserID,
		Status:      "pending",
		CreatedAt:   time.Now(),
	}

	if err := db.Create(&anchorRequest).Error; err != nil {
		return types.AnchorRequest{}, err
	}

	// Preload relationships
	db.Preload("Habit").Preload("Requester").Preload("Anchor").First(&anchorRequest, "request_id = ?", anchorRequest.RequestID)

	return anchorRequest, nil
}

// GetAnchorRequests gets all pending anchor requests for the current user (as anchor)
func GetAnchorRequests(c *gin.Context) []types.AnchorRequest {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return []types.AnchorRequest{}
	}

	var requests []types.AnchorRequest
	db.Where("anchor_id = ? AND status = ?", userID.(string), "pending").
		Preload("Roadmap").
		Preload("Habit").
		Preload("Requester").
		Order("created_at DESC").
		Find(&requests)

	return requests
}

// GetAnchoring returns everything needed for the anchor's daily view: all
// non-archived roadmaps where the current user is the anchor, the owners of
// those roadmaps, the tasks on those roadmaps dated within [dayStart, dayEnd),
// and the non-archived habits the user anchors (with completions for the same
// day window, so the caller can tell whether each habit was done that day).
// Task/completion dates are stored as UTC calendar days, so callers pass UTC
// midnight bounds for the target day.
func GetAnchoring(c *gin.Context, dayStart, dayEnd time.Time) ([]types.User, []types.Roadmap, []types.Task, []types.Habit, error) {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return nil, nil, nil, nil, errors.New("missing or invalid user_id")
	}
	userIDStr := userID.(string)

	var roadmaps []types.Roadmap
	if err := db.Where("anchor_id = ? AND archived = false", userIDStr).
		Find(&roadmaps).Error; err != nil {
		return nil, nil, nil, nil, err
	}

	var habits []types.Habit
	if err := db.Where("anchor_id = ? AND archived = false", userIDStr).
		Preload("Completions", func(db *gorm.DB) *gorm.DB {
			return db.Where("date >= ? AND date < ?", dayStart, dayEnd)
		}).
		Find(&habits).Error; err != nil {
		return nil, nil, nil, nil, err
	}
	// Every habit serializes a "steps" list, so it has to be the real one.
	if err := AttachHabitSteps(habits); err != nil {
		return nil, nil, nil, nil, err
	}

	if len(roadmaps) == 0 && len(habits) == 0 {
		return []types.User{}, []types.Roadmap{}, []types.Task{}, []types.Habit{}, nil
	}

	ownerIDSet := make(map[string]struct{})
	roadmapIDs := make([]string, 0, len(roadmaps))
	for _, r := range roadmaps {
		roadmapIDs = append(roadmapIDs, r.RoadmapID)
		ownerIDSet[r.UserID] = struct{}{}
	}
	for _, h := range habits {
		ownerIDSet[h.UserID] = struct{}{}
	}
	ownerIDs := make([]string, 0, len(ownerIDSet))
	for id := range ownerIDSet {
		ownerIDs = append(ownerIDs, id)
	}
	sort.Strings(ownerIDs)

	var owners []types.User
	if err := db.Where("user_id IN ?", ownerIDs).Find(&owners).Error; err != nil {
		return nil, nil, nil, nil, err
	}

	var tasks []types.Task
	if len(roadmapIDs) > 0 {
		if err := db.Where("roadmap_id IN ? AND date >= ? AND date < ?", roadmapIDs, dayStart, dayEnd).
			Preload("Steps", func(db *gorm.DB) *gorm.DB {
				return db.Order("number ASC")
			}).
			Order("day ASC").
			Find(&tasks).Error; err != nil {
			return nil, nil, nil, nil, err
		}
	}

	return owners, roadmaps, tasks, habits, nil
}

// AcceptAnchorRequest accepts an anchor request and updates the roadmap or habit
func AcceptAnchorRequest(c *gin.Context, requestID string) (types.AnchorRequest, error) {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return types.AnchorRequest{}, errors.New("missing or invalid user_id")
	}

	userIDStr := userID.(string)

	// Fetch the anchor request
	var anchorRequest types.AnchorRequest
	if err := db.Where("request_id = ?", requestID).First(&anchorRequest).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return types.AnchorRequest{}, errors.New("anchor request not found")
		}
		return types.AnchorRequest{}, err
	}

	// Verify the current user is the anchor
	if anchorRequest.AnchorID != userIDStr {
		return types.AnchorRequest{}, errors.New("only the anchor can accept this request")
	}

	// Verify the request is pending
	if anchorRequest.Status != "pending" {
		return types.AnchorRequest{}, errors.New("anchor request is not pending")
	}

	// Start a transaction
	tx := db.Begin()

	// Update the anchor request status
	now := time.Now()
	anchorRequest.Status = "accepted"
	anchorRequest.UpdatedAt = &now
	if err := tx.Save(&anchorRequest).Error; err != nil {
		tx.Rollback()
		return types.AnchorRequest{}, err
	}

	// Update the target's anchor_id based on target type
	if anchorRequest.TargetType == types.TargetTypeHabit && anchorRequest.HabitID != nil {
		// Update the habit's anchor_id
		if err := tx.Model(&types.Habit{}).
			Where("habit_id = ?", *anchorRequest.HabitID).
			Update("anchor_id", userIDStr).Error; err != nil {
			tx.Rollback()
			return types.AnchorRequest{}, err
		}
	} else if anchorRequest.RoadmapID != nil {
		// Update the roadmap's anchor_id
		if err := tx.Model(&types.Roadmap{}).
			Where("roadmap_id = ?", *anchorRequest.RoadmapID).
			Update("anchor_id", userIDStr).Error; err != nil {
			tx.Rollback()
			return types.AnchorRequest{}, err
		}
	}

	// Commit the transaction
	if err := tx.Commit().Error; err != nil {
		return types.AnchorRequest{}, err
	}

	// Reload with relationships
	db.Preload("Roadmap").Preload("Habit").Preload("Requester").Preload("Anchor").First(&anchorRequest, "request_id = ?", anchorRequest.RequestID)

	return anchorRequest, nil
}

// RejectAnchorRequest rejects an anchor request
func RejectAnchorRequest(c *gin.Context, requestID string) (types.AnchorRequest, error) {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return types.AnchorRequest{}, errors.New("missing or invalid user_id")
	}

	userIDStr := userID.(string)

	// Fetch the anchor request
	var anchorRequest types.AnchorRequest
	if err := db.Where("request_id = ?", requestID).First(&anchorRequest).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return types.AnchorRequest{}, errors.New("anchor request not found")
		}
		return types.AnchorRequest{}, err
	}

	// Verify the current user is the anchor
	if anchorRequest.AnchorID != userIDStr {
		return types.AnchorRequest{}, errors.New("only the anchor can reject this request")
	}

	// Verify the request is pending
	if anchorRequest.Status != "pending" {
		return types.AnchorRequest{}, errors.New("anchor request is not pending")
	}

	// Update the status
	now := time.Now()
	anchorRequest.Status = "rejected"
	anchorRequest.UpdatedAt = &now
	if err := db.Save(&anchorRequest).Error; err != nil {
		return types.AnchorRequest{}, err
	}

	// Reload with relationships
	db.Preload("Roadmap").Preload("Habit").Preload("Requester").Preload("Anchor").First(&anchorRequest, "request_id = ?", anchorRequest.RequestID)

	return anchorRequest, nil
}

// RemoveAnchor removes an anchor from a roadmap. Either the roadmap owner or
// the current anchor themselves may end the relationship (drserver#93).
// Returns the roadmap as it was before removal so callers can notify both
// parties.
func RemoveAnchor(c *gin.Context, roadmapID string) (types.Roadmap, error) {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return types.Roadmap{}, errors.New("missing or invalid user_id")
	}

	userIDStr := userID.(string)

	var roadmap types.Roadmap
	if err := db.Where("roadmap_id = ?", roadmapID).First(&roadmap).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return types.Roadmap{}, errors.New("roadmap not found or you don't have permission")
		}
		return types.Roadmap{}, err
	}

	isOwner := roadmap.UserID == userIDStr
	isAnchor := roadmap.AnchorID != nil && *roadmap.AnchorID == userIDStr
	if !isOwner && !isAnchor {
		// Same message as the not-found case so strangers can't probe
		// whether a roadmap ID exists.
		return types.Roadmap{}, errors.New("roadmap not found or you don't have permission")
	}

	// Check if there's an anchor
	if roadmap.AnchorID == nil {
		return types.Roadmap{}, errors.New("no anchor assigned to this roadmap")
	}

	// Remove the anchor
	if err := db.Model(&types.Roadmap{}).
		Where("roadmap_id = ?", roadmapID).
		Update("anchor_id", nil).Error; err != nil {
		return types.Roadmap{}, err
	}

	return roadmap, nil
}

// RemoveHabitAnchor removes an anchor from a habit. Either the habit owner or
// the current anchor themselves may end the relationship (drserver#93).
// Returns the habit as it was before removal so callers can notify both
// parties.
func RemoveHabitAnchor(c *gin.Context, habitID string) (types.Habit, error) {
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return types.Habit{}, errors.New("missing or invalid user_id")
	}

	userIDStr := userID.(string)

	var habit types.Habit
	if err := db.Where("habit_id = ?", habitID).First(&habit).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return types.Habit{}, errors.New("habit not found or you don't have permission")
		}
		return types.Habit{}, err
	}

	isOwner := habit.UserID == userIDStr
	isAnchor := habit.AnchorID != nil && *habit.AnchorID == userIDStr
	if !isOwner && !isAnchor {
		return types.Habit{}, errors.New("habit not found or you don't have permission")
	}

	// Check if there's an anchor
	if habit.AnchorID == nil {
		return types.Habit{}, errors.New("no anchor assigned to this habit")
	}

	// Remove the anchor
	if err := db.Model(&types.Habit{}).
		Where("habit_id = ?", habitID).
		Update("anchor_id", nil).Error; err != nil {
		return types.Habit{}, err
	}

	return habit, nil
}
