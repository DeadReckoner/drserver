package database

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"

	"dr/server/types"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// CreateThread creates a new thread between two users and adds them as participants
func CreateThread(c *gin.Context, userID1, userID2 string) (types.Thread, error) {
	// Validate both users exist
	var user1, user2 types.User
	if err := db.Where("user_id = ?", userID1).First(&user1).Error; err != nil {
		return types.Thread{}, errors.New("user1 not found")
	}
	if err := db.Where("user_id = ?", userID2).First(&user2).Error; err != nil {
		return types.Thread{}, errors.New("user2 not found")
	}

	// Check if a thread already exists between these two users
	var existingThread types.Thread
	err := db.Raw(`
		SELECT t.* FROM threads t
		INNER JOIN thread_participants tp1 ON t.thread_id = tp1.thread_id AND tp1.user_id = ?
		INNER JOIN thread_participants tp2 ON t.thread_id = tp2.thread_id AND tp2.user_id = ?
		WHERE tp1.left_at IS NULL AND tp2.left_at IS NULL
		LIMIT 1
	`, userID1, userID2).Scan(&existingThread).Error

	if err == nil && existingThread.ThreadID != "" {
		// Thread already exists, return it
		return existingThread, nil
	}

	// Create new thread
	thread := types.Thread{
		ThreadID:  uuid.NewString(),
		Name:      "", // Direct messages don't need a name
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	if err := db.Create(&thread).Error; err != nil {
		return types.Thread{}, err
	}

	// Add both users as participants
	participants := []types.ThreadParticipants{
		{
			ThreadPID: uuid.NewString(),
			ThreadID:  thread.ThreadID,
			UserID:    userID1,
			JoinedAt:  time.Now(),
			Role:      "member",
		},
		{
			ThreadPID: uuid.NewString(),
			ThreadID:  thread.ThreadID,
			UserID:    userID2,
			JoinedAt:  time.Now(),
			Role:      "member",
		},
	}

	if err := db.Create(&participants).Error; err != nil {
		// Rollback thread creation if participants fail
		db.Where("thread_id = ?", thread.ThreadID).Delete(&types.Thread{})
		return types.Thread{}, err
	}

	return thread, nil
}

// GetThreadBetweenUsers returns the thread_id between two users, or empty string if none exists
func GetThreadBetweenUsers(c *gin.Context, userID1, userID2 string) string {
	var participant types.ThreadParticipants
	err := db.Where("thread_participants.user_id = ? AND thread_participants.left_at IS NULL", userID1).
		Joins("JOIN thread_participants tp2 ON thread_participants.thread_id = tp2.thread_id AND tp2.user_id = ? AND tp2.left_at IS NULL", userID2).
		First(&participant).Error

	if err == nil {
		return participant.ThreadID
	}
	return ""
}

// GetThreadsByUser returns all threads for a given user
func GetThreadsByUser(c *gin.Context, userID string) ([]types.Thread, error) {
	var threads []types.Thread

	// Debug: Check if user has any thread_participants records
	var participantCount int64
	db.Model(&types.ThreadParticipants{}).Where("user_id = ?", userID).Count(&participantCount)
	log.Printf("DEBUG: User %s has %d thread_participants records", userID, participantCount)

	// Debug: Check thread_participants with left_at info
	var allParticipants []types.ThreadParticipants
	db.Where("user_id = ?", userID).Find(&allParticipants)
	for _, p := range allParticipants {
		log.Printf("DEBUG: Participant record - ThreadID: %s, LeftAt: %v", p.ThreadID, p.LeftAt)
	}

	// Get all threads where user is a participant and hasn't left
	err := db.Raw(`
		SELECT DISTINCT t.* FROM threads t
		INNER JOIN thread_participants tp ON t.thread_id = tp.thread_id
		WHERE tp.user_id = ? AND tp.left_at IS NULL
		ORDER BY t.updated_at DESC
	`, userID).Scan(&threads).Error

	if err != nil {
		return nil, err
	}

	log.Printf("DEBUG: Found %d threads for user %s", len(threads), userID)

	// Calculate unread counts for each thread
	for i := range threads {
		count, err := CalculateUnreadCount(c, threads[i].ThreadID, userID)
		if err != nil {
			log.Printf("Warning: Failed to calculate unread count for thread %s: %v", threads[i].ThreadID, err)
			count = 0
		}
		threads[i].TotalUnread = count

		// Update DB in background
		go func(threadID string, unreadCount int) {
			db.Model(&types.Thread{}).
				Where("thread_id = ?", threadID).
				Update("total_unread", unreadCount)
		}(threads[i].ThreadID, count)
	}

	return threads, nil
}

// VerifyThreadParticipant checks if a user is a participant of a thread
func VerifyThreadParticipant(c *gin.Context, threadID, userID string) error {
	var participant types.ThreadParticipants
	err := db.Where("thread_id = ? AND user_id = ? AND left_at IS NULL", threadID, userID).
		First(&participant).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return errors.New("access denied: user is not a participant of this thread")
		}
		return err
	}
	return nil
}

// GetThreadMessages retrieves message history for a thread
// Verifies the user is a participant before returning messages
func GetThreadMessages(c *gin.Context, threadID, userID string) ([]types.MessageResponse, error) {
	// Verify user is a participant
	if err := VerifyThreadParticipant(c, threadID, userID); err != nil {
		return nil, err
	}

	// Get all messages in a single query
	var messages []types.Messages
	err := db.Where("thread_id = ? AND deleted_at IS NULL", threadID).
		Order("created_at ASC").
		Find(&messages).Error
	if err != nil {
		return nil, err
	}

	if len(messages) == 0 {
		return []types.MessageResponse{}, nil
	}

	// Collect unique sender IDs
	senderIDSet := make(map[string]struct{}, len(messages))
	for _, msg := range messages {
		senderIDSet[msg.UserID] = struct{}{}
	}
	senderIDs := make([]string, 0, len(senderIDSet))
	for id := range senderIDSet {
		senderIDs = append(senderIDs, id)
	}

	// Batch-fetch all senders in a single query instead of one query per message
	var users []types.User
	if err := db.Where("user_id IN ?", senderIDs).Find(&users).Error; err != nil {
		log.Printf("Warning: Failed to batch-fetch users for thread %s: %v", threadID, err)
	}
	userMap := make(map[string]*types.User, len(users))
	for i := range users {
		userMap[users[i].UserID] = &users[i]
	}

	// Batch-fetch reactions and reply originals (one query each)
	reactions, replies, err := loadMessageExtras(messages)
	if err != nil {
		return nil, err
	}

	// Build response
	response := make([]types.MessageResponse, len(messages))
	for i, msg := range messages {
		response[i] = buildMessageResponse(msg, userMap[msg.UserID], reactions, replies)
	}

	// Mark messages as read after retrieving them
	if err := MarkMessagesAsRead(c, threadID, userID); err != nil {
		log.Printf("Warning: Failed to mark messages as read for thread %s, user %s: %v", threadID, userID, err)
	}

	return response, nil
}

// MarkMessagesAsRead marks all messages from OTHER users as read in a thread
func MarkMessagesAsRead(c *gin.Context, threadID, userID string) error {
	result := db.Model(&types.Messages{}).
		Where("thread_id = ? AND user_id != ? AND read = ?", threadID, userID, false).
		Update("read", true)

	if result.Error != nil {
		return result.Error
	}

	log.Printf("Marked %d messages as read in thread %s for user %s", result.RowsAffected, threadID, userID)
	return nil
}

// CalculateUnreadCount counts unread messages from other users in a thread
func CalculateUnreadCount(c *gin.Context, threadID, userID string) (int, error) {
	var count int64

	err := db.Model(&types.Messages{}).
		Where("thread_id = ? AND user_id != ? AND read = ? AND deleted_at IS NULL",
			threadID, userID, false).
		Count(&count).Error

	if err != nil {
		return 0, err
	}

	return int(count), nil
}

// CalculateTotalUnreadCount counts all unread messages from other users across all threads
func CalculateTotalUnreadCount(c *gin.Context, userID string) (int, error) {
	var count int64

	err := db.Model(&types.Messages{}).
		Joins("INNER JOIN thread_participants tp ON messages.thread_id = tp.thread_id").
		Where("tp.user_id = ? AND tp.left_at IS NULL AND messages.user_id != ? AND messages.read = ? AND messages.deleted_at IS NULL",
			userID, userID, false).
		Count(&count).Error

	if err != nil {
		return 0, err
	}

	return int(count), nil
}

// ErrBlocked is returned when a participant of the thread is blocked in either
// direction.
var ErrBlocked = errors.New("messaging is blocked between these users")

// ErrMessageNotInThread is returned when a reply or reaction targets a message
// that does not exist, is soft-deleted, or belongs to a different thread.
var ErrMessageNotInThread = errors.New("message not found in this thread")

// ErrInvalidReaction is returned for a reaction value outside the allowed set.
var ErrInvalidReaction = errors.New("invalid reaction")

// checkThreadAccess verifies userID is an active participant of threadID and
// that no other participant is blocked with them in either direction.
func checkThreadAccess(c *gin.Context, threadID, userID string) error {
	// Verify user is a participant
	if err := VerifyThreadParticipant(c, threadID, userID); err != nil {
		return err
	}

	// Block gate (defense-in-depth): Remove & Block deletes the thread, but if
	// any thread participant is blocked in either direction, refuse the send.
	if participants, err := GetThreadParticipants(c, threadID); err == nil {
		for _, p := range participants {
			if p.UserID == userID {
				continue
			}
			if BlockExistsBetween(userID, p.UserID) {
				return ErrBlocked
			}
		}
	}
	return nil
}

// findThreadMessage loads a non-deleted message that belongs to threadID.
func findThreadMessage(threadID, messageID string) (types.Messages, error) {
	return findThreadMessageIn(db, threadID, messageID)
}

// findThreadMessageIn is findThreadMessage on the given handle, for callers
// that need their own context.
func findThreadMessageIn(tx *gorm.DB, threadID, messageID string) (types.Messages, error) {
	var msg types.Messages
	err := tx.Where("message_id = ? AND thread_id = ? AND deleted_at IS NULL", messageID, threadID).
		First(&msg).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return types.Messages{}, ErrMessageNotInThread
		}
		return types.Messages{}, err
	}
	return msg, nil
}

// CreateMessage saves a new message to the database
func CreateMessage(c *gin.Context, threadID, userID, content string) (types.Messages, error) {
	msg, _, err := CreateReplyMessage(c, threadID, userID, content, nil)
	return msg, err
}

// CreateReplyMessage saves a new message. When replyToMessageID is non-nil it
// must name a non-deleted message in the same thread (ErrMessageNotInThread
// otherwise, and nothing is saved); the original is returned as a preview.
func CreateReplyMessage(c *gin.Context, threadID, userID, content string, replyToMessageID *string) (types.Messages, *types.MessageReplyPreview, error) {
	if err := checkThreadAccess(c, threadID, userID); err != nil {
		return types.Messages{}, nil, err
	}

	var replyTo *types.MessageReplyPreview
	if replyToMessageID != nil {
		original, err := findThreadMessage(threadID, *replyToMessageID)
		if err != nil {
			return types.Messages{}, nil, err
		}
		replyTo = toReplyPreview(original)
	}

	// Create message. Timestamps are cut to Postgres' microsecond precision so
	// the frame built from this value matches the one another server machine
	// builds after loading the row (see GetRelayedMessage).
	now := time.Now().Truncate(time.Microsecond)
	message := types.Messages{
		MessageID:        uuid.NewString(),
		ThreadID:         threadID,
		UserID:           userID,
		Content:          content,
		CreatedAt:        now,
		UpdatedAt:        now,
		ReplyToMessageID: replyToMessageID,
	}

	if err := db.Create(&message).Error; err != nil {
		return types.Messages{}, nil, err
	}

	// Update thread's updated_at timestamp
	db.Model(&types.Thread{}).Where("thread_id = ?", threadID).Update("updated_at", time.Now())

	// Update last sent message
	if err := updateLastSent(threadID, &message.MessageID); err != nil {
		log.Printf("Warning: Failed to update last_sent_message for thread %s: %v", threadID, err)
	}

	return message, replyTo, nil
}

// GetRelayedMessage loads a saved, non-deleted message of threadID and, for a
// reply, a preview of the original (nil when the original is gone). It does
// no access check: it is used by the cross-machine chat relay to build the
// same "message" frame the saving machine sent, for clients that already
// passed the participant check when they connected. ctx bounds the queries.
func GetRelayedMessage(ctx context.Context, threadID, messageID string) (types.Messages, *types.MessageReplyPreview, error) {
	tx := db.WithContext(ctx)
	msg, err := findThreadMessageIn(tx, threadID, messageID)
	if err != nil {
		return types.Messages{}, nil, err
	}
	var replyTo *types.MessageReplyPreview
	if msg.ReplyToMessageID != nil {
		original, err := findThreadMessageIn(tx, threadID, *msg.ReplyToMessageID)
		switch {
		case err == nil:
			replyTo = toReplyPreview(original)
		case !errors.Is(err, ErrMessageNotInThread):
			return types.Messages{}, nil, err
		}
	}
	return msg, replyTo, nil
}

// NotifyChannel sends a Postgres NOTIFY on channel with payload, through the
// shared pool (no dedicated connection). Postgres caps payloads at 8000 bytes.
func NotifyChannel(ctx context.Context, channel, payload string) error {
	return db.WithContext(ctx).Exec("SELECT pg_notify(?, ?)", channel, payload).Error
}

// SetMessageReaction sets, changes or (reaction == nil) removes userID's
// reaction to messageID. The caller must be an active, unblocked participant
// of threadID and the message must be a non-deleted message in that thread.
// Setting is an upsert on (message_id, user_id); removing is a DELETE.
func SetMessageReaction(c *gin.Context, threadID, userID, messageID string, reaction *string) (types.MessageReactionChange, error) {
	if reaction != nil && !types.IsValidReaction(*reaction) {
		return types.MessageReactionChange{}, ErrInvalidReaction
	}
	if err := checkThreadAccess(c, threadID, userID); err != nil {
		return types.MessageReactionChange{}, err
	}
	if _, err := findThreadMessage(threadID, messageID); err != nil {
		return types.MessageReactionChange{}, err
	}

	change := types.MessageReactionChange{
		ThreadID:  threadID,
		MessageID: messageID,
		UserID:    userID,
		Reaction:  reaction,
	}

	if reaction == nil {
		err := db.Where("message_id = ? AND user_id = ?", messageID, userID).
			Delete(&types.MessageReaction{}).Error
		if err != nil {
			return types.MessageReactionChange{}, err
		}
		change.UpdatedAt = time.Now().UTC()
		return change, nil
	}

	var updatedAt time.Time
	err := db.Raw(`
		INSERT INTO message_reactions (message_id, user_id, reaction)
		VALUES (?, ?, ?)
		ON CONFLICT (message_id, user_id)
		DO UPDATE SET reaction = EXCLUDED.reaction, updated_at = now()
		RETURNING updated_at
	`, messageID, userID, *reaction).Row().Scan(&updatedAt)
	if err != nil {
		return types.MessageReactionChange{}, err
	}
	change.UpdatedAt = updatedAt
	return change, nil
}

// toReplyPreview converts an original message into a reply preview.
func toReplyPreview(m types.Messages) *types.MessageReplyPreview {
	return &types.MessageReplyPreview{
		MessageID: m.MessageID,
		UserID:    m.UserID,
		Content:   m.Content,
		CreatedAt: m.CreatedAt,
	}
}

// messageExtrasChunkSize caps how many ids go into one "message_id IN (...)"
// lookup. Postgres allows at most 65,535 bind parameters per statement, and
// threads are loaded unpaginated, so a single IN over every message would fail
// the whole request on a very long thread.
const messageExtrasChunkSize = 1000

// loadMessageExtras fetches the reactions for all the given messages and the
// non-deleted reply originals, each in batches of messageExtrasChunkSize ids
// (one query each for any normally sized thread). Reactions are keyed by
// message_id; replies by the original's message_id.
func loadMessageExtras(messages []types.Messages) (map[string][]types.MessageReactionResponse, map[string]*types.MessageReplyPreview, error) {
	reactions := make(map[string][]types.MessageReactionResponse)
	replies := make(map[string]*types.MessageReplyPreview)
	if len(messages) == 0 {
		return reactions, replies, nil
	}

	messageIDs := make([]string, 0, len(messages))
	replyIDSet := make(map[string]struct{})
	for _, m := range messages {
		messageIDs = append(messageIDs, m.MessageID)
		if m.ReplyToMessageID != nil {
			replyIDSet[*m.ReplyToMessageID] = struct{}{}
		}
	}

	// A message's reactions all come back in the chunk that holds its id, so
	// the per-message created_at order survives the batching.
	for chunk := range slices.Chunk(messageIDs, messageExtrasChunkSize) {
		var rows []types.MessageReaction
		if err := db.Where("message_id IN ?", chunk).
			Order("created_at ASC").
			Find(&rows).Error; err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			reactions[r.MessageID] = append(reactions[r.MessageID], types.MessageReactionResponse{
				UserID:    r.UserID,
				Reaction:  r.Reaction,
				UpdatedAt: r.UpdatedAt,
			})
		}
	}

	if len(replyIDSet) > 0 {
		replyIDs := make([]string, 0, len(replyIDSet))
		for id := range replyIDSet {
			replyIDs = append(replyIDs, id)
		}
		for chunk := range slices.Chunk(replyIDs, messageExtrasChunkSize) {
			var originals []types.Messages
			if err := db.Where("message_id IN ? AND deleted_at IS NULL", chunk).
				Find(&originals).Error; err != nil {
				return nil, nil, err
			}
			for _, o := range originals {
				replies[o.MessageID] = toReplyPreview(o)
			}
		}
	}

	return reactions, replies, nil
}

// buildMessageResponse assembles a MessageResponse. Reactions is always a
// non-nil slice; ReplyTo is nil unless the original is present in replies.
func buildMessageResponse(msg types.Messages, user *types.User, reactions map[string][]types.MessageReactionResponse, replies map[string]*types.MessageReplyPreview) types.MessageResponse {
	resp := types.MessageResponse{
		MessageID:        msg.MessageID,
		ThreadID:         msg.ThreadID,
		UserID:           msg.UserID,
		Content:          msg.Content,
		Read:             msg.Read,
		CreatedAt:        msg.CreatedAt,
		User:             user,
		ReplyToMessageID: msg.ReplyToMessageID,
		Reactions:        reactions[msg.MessageID],
	}
	if resp.Reactions == nil {
		resp.Reactions = []types.MessageReactionResponse{}
	}
	if msg.ReplyToMessageID != nil {
		resp.ReplyTo = replies[*msg.ReplyToMessageID]
	}
	return resp
}

// GetThreadParticipants returns all participants of a thread
func GetThreadParticipants(c *gin.Context, threadID string) ([]types.User, error) {
	var users []types.User

	err := db.Raw(`
		SELECT u.* FROM users u
		INNER JOIN thread_participants tp ON u.user_id = tp.user_id
		WHERE tp.thread_id = ? AND tp.left_at IS NULL
	`, threadID).Scan(&users).Error

	if err != nil {
		return nil, err
	}

	return users, nil
}

func updateLastSent(threadID string, messageID *string) error {
	return db.Model(&types.Thread{}).
		Where("thread_id = ?", threadID).
		Update("last_sent_message", messageID).Error
}

// GetMessageByID retrieves a single message by its ID
// Verifies the user is a participant of the thread before returning the message
func GetMessageByID(c *gin.Context, messageID, userID string) (*types.MessageResponse, error) {
	// First get the message to find which thread it belongs to
	var message types.Messages
	err := db.Where("message_id = ? AND deleted_at IS NULL", messageID).
		First(&message).Error

	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, errors.New("message not found")
		}
		return nil, err
	}

	// Verify user is a participant of the thread
	if err := VerifyThreadParticipant(c, message.ThreadID, userID); err != nil {
		return nil, err
	}

	reactions, replies, err := loadMessageExtras([]types.Messages{message})
	if err != nil {
		return nil, err
	}

	// Get user information. If the sender is not found, still return the
	// message but without a user object.
	var userPtr *types.User
	var user types.User
	if err := db.Where("user_id = ?", message.UserID).First(&user).Error; err == nil {
		userPtr = &user
	}

	response := buildMessageResponse(message, userPtr, reactions, replies)

	return &response, nil
}

// DeleteThreadBetweenUsers deletes the message thread between two users.
// This includes all messages and participant records.
// Used when a friendship is removed.
func DeleteThreadBetweenUsers(c *gin.Context, userID1, userID2 string) error {
	// Find the thread between these two users
	threadID := GetThreadBetweenUsers(c, userID1, userID2)
	if threadID == "" {
		// No thread exists, nothing to delete
		return nil
	}

	// Use a transaction to ensure all deletions succeed or none do
	tx := db.Begin()
	if tx.Error != nil {
		return tx.Error
	}

	// Delete all messages in the thread (hard delete)
	if err := tx.Where("thread_id = ?", threadID).Delete(&types.Messages{}).Error; err != nil {
		tx.Rollback()
		return err
	}

	// Delete thread participants
	if err := tx.Where("thread_id = ?", threadID).Delete(&types.ThreadParticipants{}).Error; err != nil {
		tx.Rollback()
		return err
	}

	// Delete the thread itself
	if err := tx.Where("thread_id = ?", threadID).Delete(&types.Thread{}).Error; err != nil {
		tx.Rollback()
		return err
	}

	return tx.Commit().Error
}
