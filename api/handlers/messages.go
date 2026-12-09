package handlers

import (
	"context"
	"dr/server/api/utils"
	"dr/server/database"
	"dr/server/log"
	"dr/server/notifications"
	"dr/server/types"
	"dr/server/websocket"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	gorillaws "github.com/gorilla/websocket"
	"gorm.io/gorm"
)

type MessageHandler struct {
	db *gorm.DB
	// hub holds this instance's thread rooms and relays chat events to the
	// other server machines.
	hub *ChatHub
	// notify sends push notifications for a new message. nil means
	// sendMessageNotifications; tests replace it via SetNotifierForTest.
	notify func(threadID, senderID, messageID, content string)
}

// chatHub returns the handler's hub, or DefaultChatHub for a zero-value
// handler.
func (h *MessageHandler) chatHub() *ChatHub {
	if h.hub == nil {
		return defaultChatHub
	}
	return h.hub
}

// SetNotifierForTest replaces the new-message push sender. Test-only.
func (h *MessageHandler) SetNotifierForTest(fn func(threadID, senderID, messageID, content string)) {
	h.notify = fn
}

// NewMessageHandler returns a handler on the process-wide DefaultChatHub.
func NewMessageHandler(db *gorm.DB) *MessageHandler {
	return NewMessageHandlerWithHub(db, defaultChatHub)
}

// NewMessageHandlerWithHub returns a handler on the given hub. Tests use it to
// run several independent "server instances" in one process.
func NewMessageHandlerWithHub(db *gorm.DB, hub *ChatHub) *MessageHandler {
	return &MessageHandler{db: db, hub: hub}
}

// Thread-specific websocket management
type ThreadRoom struct {
	clients   map[*gorillaws.Conn]*Client
	broadcast chan roomFrame
	mutex     sync.Mutex
}

type Client struct {
	UserID   string
	ThreadID string
	// SupportsReactions is true when the connection opened with
	// ?features=reactions. Only those clients receive "reaction" frames:
	// older app builds treat every incoming frame as a new chat message.
	SupportsReactions bool
}

// roomFrame is a pre-marshaled frame to send to the clients in a room.
type roomFrame struct {
	payload []byte
	// reactionsOnly limits delivery to clients with SupportsReactions.
	reactionsOnly bool
}

// WebSocket frame types
const (
	FrameTypeMessage       = "message"
	FrameTypeReaction      = "reaction"
	FrameTypeReactionError = "reaction_error"
)

// IncomingMessage is a client -> server frame. A frame with no "type" is a
// "message" frame (older app builds send only {"content": "..."}).
type IncomingMessage struct {
	Type             string  `json:"type"`
	Content          string  `json:"content"`
	ReplyToMessageID *string `json:"reply_to_message_id"`
	// Reaction frames
	MessageID string `json:"message_id"`
	// Reaction is kept raw so an explicit null (remove) can be told apart
	// from a missing field.
	Reaction json.RawMessage `json:"reaction"`
}

// OutgoingMessage is the server -> client "message" frame.
type OutgoingMessage struct {
	Type             string                          `json:"type"`
	MessageID        string                          `json:"message_id"`
	ThreadID         string                          `json:"thread_id"`
	UserID           string                          `json:"user_id"`
	Content          string                          `json:"content"`
	CreatedAt        string                          `json:"created_at"`
	ReplyToMessageID *string                         `json:"reply_to_message_id"`
	ReplyTo          *types.MessageReplyPreview      `json:"reply_to"`
	Reactions        []types.MessageReactionResponse `json:"reactions"`
}

// OutgoingReaction is the server -> client "reaction" frame. Reaction is null
// when the user removed their reaction.
type OutgoingReaction struct {
	Type      string  `json:"type"`
	ThreadID  string  `json:"thread_id"`
	MessageID string  `json:"message_id"`
	UserID    string  `json:"user_id"`
	Reaction  *string `json:"reaction"`
	UpdatedAt string  `json:"updated_at"`
}

// ReactionError tells the sender a reaction was not applied, so the app can
// undo its optimistic change.
type ReactionError struct {
	Type      string `json:"type"`
	MessageID string `json:"message_id"`
	Error     string `json:"error"`
}

const wsTimeFormat = "2006-01-02T15:04:05.999Z07:00"

// ============================================================================
// REST API Handlers for Threads and Messages
// ============================================================================

// GetThreads returns all threads for the current user
func (h *MessageHandler) GetThreads(c *gin.Context) {
	ctx := c.Request.Context()
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		utils.BadRequestResponse(c, "missing or invalid user_id")
		return
	}

	threads, err := database.GetThreadsByUser(c, userID.(string))
	if err != nil {
		log.Error(ctx, "Failed to get threads", err)
		utils.InternalErrorResponse(c, err)
		return
	}

	// Build response with participants for each thread
	var response []types.ThreadWithParticipants
	for _, thread := range threads {
		participants, err := database.GetThreadParticipants(c, thread.ThreadID)
		if err != nil {
			log.Error(ctx, "Failed to get participants for thread", thread.ThreadID, err)
			continue
		}

		lastSentMessage := ""
		var lastMessage *types.MessageResponse
		if thread.LastSentMessage != nil {
			lastSentMessage = *thread.LastSentMessage
			lastMessage, err = database.GetMessageByID(c, lastSentMessage, userID.(string))
			if err != nil {
				log.Error(c, err.Error())
			}
		}

		response = append(response, types.ThreadWithParticipants{
			ThreadID:        thread.ThreadID,
			Name:            thread.Name,
			Participants:    participants,
			TotalUnread:     thread.TotalUnread,
			LastSentMessage: lastSentMessage,
			CreatedAt:       thread.CreatedAt,
			UpdatedAt:       thread.UpdatedAt,
			LastMessage:     lastMessage,
		})
	}

	utils.DataResponse(c, http.StatusOK, response)
	log.Info(ctx, fmt.Sprintf("Retrieved %d threads for user %s", len(response), userID))
}

// GetMessages returns all messages for a specific thread
func (h *MessageHandler) GetMessages(c *gin.Context) {
	ctx := c.Request.Context()
	threadID := c.Param("threadid")
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		utils.BadRequestResponse(c, "missing or invalid user_id")
		return
	}

	messages, err := database.GetThreadMessages(c, threadID, userID.(string))
	if err != nil {
		if err.Error() == "access denied: user is not a participant of this thread" {
			utils.ForbiddenResponse(c, "You are not a participant of this thread")
			return
		}
		log.Error(ctx, "Failed to get messages for thread", threadID, err)
		utils.InternalErrorResponse(c, err)
		return
	}

	utils.DataResponse(c, http.StatusOK, messages)
	log.Info(ctx, fmt.Sprintf("Retrieved %d messages from thread %s for user %s", len(messages), threadID, userID))
}

// ============================================================================
// WebSocket Handlers
// ============================================================================

// handleBroadcast handles broadcasting frames to the clients in a thread room
func (room *ThreadRoom) handleBroadcast() {
	for frame := range room.broadcast {
		room.deliver(frame)
	}
}

// deliver writes one frame to every client in the room that should get it.
func (room *ThreadRoom) deliver(frame roomFrame) {
	room.mutex.Lock()
	defer room.mutex.Unlock()
	for conn, client := range room.clients {
		if frame.reactionsOnly && !client.SupportsReactions {
			continue
		}
		if err := conn.WriteMessage(gorillaws.TextMessage, frame.payload); err != nil {
			log.Error(context.Background(), "Error sending message to client", err)
			_ = conn.Close()
			delete(room.clients, conn)
		}
	}
}

// writeTo sends a frame to a single connection. It takes the room mutex so it
// never writes concurrently with deliver (gorilla allows one writer at a time).
func (room *ThreadRoom) writeTo(conn *gorillaws.Conn, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	room.mutex.Lock()
	defer room.mutex.Unlock()
	_ = conn.WriteMessage(gorillaws.TextMessage, b)
}

// hasFeature reports whether a comma-separated features query value (e.g.
// "reactions" or "reactions,foo") contains want. Repeated params are also
// accepted (?features=a&features=b).
func hasFeature(values []string, want string) bool {
	for _, v := range values {
		for _, f := range strings.Split(v, ",") {
			if strings.TrimSpace(f) == want {
				return true
			}
		}
	}
	return false
}

// newOutgoingMessage builds the "message" frame for a saved message.
// created_at is always written in UTC, so the frame is the same whether it is
// built from the value just saved (server-local time zone) or, on another
// machine, from the row loaded back for the chat relay.
func newOutgoingMessage(m types.Messages, replyTo *types.MessageReplyPreview) OutgoingMessage {
	return OutgoingMessage{
		Type:             FrameTypeMessage,
		MessageID:        m.MessageID,
		ThreadID:         m.ThreadID,
		UserID:           m.UserID,
		Content:          m.Content,
		CreatedAt:        m.CreatedAt.UTC().Format(wsTimeFormat),
		ReplyToMessageID: m.ReplyToMessageID,
		ReplyTo:          replyTo,
		Reactions:        []types.MessageReactionResponse{},
	}
}

// WSHandler handles WebSocket connections for a specific thread
func (h *MessageHandler) WSHandler(c *gin.Context) {
	ctx := c.Request.Context()
	threadID := c.Param("threadid")

	// Get authenticated user
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		log.Warn(ctx, "WebSocket error: missing user_id")
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	userIDStr := userID.(string)

	// Verify user is a participant of this thread
	err := database.VerifyThreadParticipant(c, threadID, userIDStr)
	if err != nil {
		if err.Error() == "access denied: user is not a participant of this thread" {
			log.Warn(ctx, "WebSocket access denied: user not participant of thread", threadID)
			c.JSON(http.StatusForbidden, gin.H{"error": "access denied"})
			return
		}
		log.Error(ctx, "WebSocket error checking thread access", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}

	supportsReactions := hasFeature(c.QueryArray("features"), "reactions")

	// Upgrade connection using shared upgrader
	conn, err := websocket.UpgradeConnection(c)
	if err != nil {
		log.Error(ctx, "WebSocket upgrade error", err)
		return
	}
	defer func() { _ = conn.Close() }()

	// Get or create room for this thread
	room := h.chatHub().room(threadID)

	// Register client
	client := &Client{
		UserID:            userIDStr,
		ThreadID:          threadID,
		SupportsReactions: supportsReactions,
	}

	room.mutex.Lock()
	room.clients[conn] = client
	room.mutex.Unlock()

	log.Info(ctx, fmt.Sprintf("WebSocket connected: user %s joined thread %s (reactions=%t)", userIDStr, threadID, supportsReactions))

	// Read messages from client
	for {
		_, msgBytes, err := conn.ReadMessage()
		if err != nil {
			log.Info(ctx, "WebSocket read error", threadID, err)
			room.mutex.Lock()
			delete(room.clients, conn)
			room.mutex.Unlock()
			break
		}

		// Parse incoming message
		var inMsg IncomingMessage
		if err := json.Unmarshal(msgBytes, &inMsg); err != nil {
			log.Warn(ctx, "Error parsing message from client", err)
			room.writeTo(conn, map[string]string{"error": "invalid message format"})
			continue
		}

		switch inMsg.Type {
		case "", FrameTypeMessage:
			h.handleIncomingMessage(c, room, conn, threadID, userIDStr, inMsg)
		case FrameTypeReaction:
			h.handleIncomingReaction(c, room, conn, threadID, userIDStr, inMsg)
		default:
			room.writeTo(conn, map[string]string{"error": "unknown message type"})
		}
	}

	log.Info(ctx, fmt.Sprintf("WebSocket disconnected: user %s left thread %s", userIDStr, threadID))
}

// handleIncomingMessage saves a "message" frame (optionally a reply) and
// broadcasts it to everyone in the room.
func (h *MessageHandler) handleIncomingMessage(c *gin.Context, room *ThreadRoom, conn *gorillaws.Conn, threadID, userID string, inMsg IncomingMessage) {
	ctx := c.Request.Context()

	// Validate content is not empty
	if inMsg.Content == "" {
		log.Warn(ctx, "Empty message content from client")
		room.writeTo(conn, map[string]string{"error": "message content cannot be empty"})
		return
	}

	// An empty reply_to_message_id is the same as omitting it.
	replyTo := inMsg.ReplyToMessageID
	if replyTo != nil && *replyTo == "" {
		replyTo = nil
	}
	if replyTo != nil {
		if _, err := uuid.Parse(*replyTo); err != nil {
			room.writeTo(conn, map[string]string{"error": "invalid reply_to_message_id"})
			return
		}
	}

	// Save message to database
	savedMessage, replyPreview, err := database.CreateReplyMessage(c, threadID, userID, inMsg.Content, replyTo)
	if err != nil {
		if errors.Is(err, database.ErrMessageNotInThread) {
			room.writeTo(conn, map[string]string{"error": "reply target not found in this thread"})
			return
		}
		log.Error(ctx, "Error saving message to database", threadID, err)
		room.writeTo(conn, map[string]string{"error": "failed to save message"})
		return
	}

	payload, err := json.Marshal(newOutgoingMessage(savedMessage, replyPreview))
	if err != nil {
		log.Error(ctx, "Error marshaling message", err)
		return
	}

	// Broadcast persisted message to all clients in this thread room
	log.Info(ctx, "Broadcasting saved message", savedMessage.MessageID, threadID)
	room.broadcast <- roomFrame{payload: payload}

	// Relay to clients on the other server machines. Never fails the send.
	h.chatHub().publishMessage(ctx, threadID, savedMessage.MessageID)

	// Send push notifications to other thread participants
	notify := h.notify
	if notify == nil {
		notify = sendMessageNotifications
	}
	go notify(threadID, userID, savedMessage.MessageID, inMsg.Content)
}

// handleIncomingReaction applies a "reaction" frame and broadcasts the change
// to the clients in the room that support reactions. No push notification.
func (h *MessageHandler) handleIncomingReaction(c *gin.Context, room *ThreadRoom, conn *gorillaws.Conn, threadID, userID string, inMsg IncomingMessage) {
	ctx := c.Request.Context()
	fail := func(msg string) {
		room.writeTo(conn, ReactionError{Type: FrameTypeReactionError, MessageID: inMsg.MessageID, Error: msg})
	}

	if _, err := uuid.Parse(inMsg.MessageID); err != nil {
		fail("invalid message_id")
		return
	}

	// "reaction": null removes; a string sets. A missing field is an error so
	// a malformed frame never deletes a reaction by accident.
	var reaction *string
	switch {
	case len(inMsg.Reaction) == 0:
		fail("reaction is required (use null to remove)")
		return
	case string(inMsg.Reaction) == "null":
		reaction = nil
	default:
		var r string
		if err := json.Unmarshal(inMsg.Reaction, &r); err != nil || !types.IsValidReaction(r) {
			fail("invalid reaction")
			return
		}
		reaction = &r
	}

	change, err := database.SetMessageReaction(c, threadID, userID, inMsg.MessageID, reaction)
	if err != nil {
		switch {
		case errors.Is(err, database.ErrInvalidReaction):
			fail("invalid reaction")
		case errors.Is(err, database.ErrMessageNotInThread):
			fail("message not found in this thread")
		case errors.Is(err, database.ErrBlocked):
			fail(database.ErrBlocked.Error())
		case err.Error() == "access denied: user is not a participant of this thread":
			fail("access denied")
		default:
			log.Error(ctx, "Error saving reaction", threadID, err)
			fail("failed to save reaction")
		}
		return
	}

	frame := OutgoingReaction{
		Type:      FrameTypeReaction,
		ThreadID:  change.ThreadID,
		MessageID: change.MessageID,
		UserID:    change.UserID,
		Reaction:  change.Reaction,
		UpdatedAt: change.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
	payload, err := json.Marshal(frame)
	if err != nil {
		log.Error(ctx, "Error marshaling reaction", err)
		return
	}
	room.broadcast <- roomFrame{payload: payload, reactionsOnly: true}

	// Relay to clients on the other server machines. Never fails the change.
	h.chatHub().publishReaction(ctx, frame)
}

func (h *MessageHandler) GetTotalUnreadCount(c *gin.Context) {

	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		return
	}

	totalUnreadCount, _ := database.CalculateTotalUnreadCount(c, userID.(string))

	utils.DataResponse(c, http.StatusOK, totalUnreadCount)
}

// GetMessageById returns a single message by its ID
func (h *MessageHandler) GetMessageById(c *gin.Context) {
	ctx := c.Request.Context()
	messageID := c.Param("messageid")
	userID, exists := c.Get("user_id")
	if !exists || userID == "" {
		utils.BadRequestResponse(c, "missing or invalid user_id")
		return
	}

	message, err := database.GetMessageByID(c, messageID, userID.(string))
	if err != nil {
		if err.Error() == "message not found" {
			utils.NotFoundResponse(c, "Message not found")
			return
		}
		if err.Error() == "access denied: user is not a participant of this thread" {
			utils.ForbiddenResponse(c, "You are not a participant of this thread")
			return
		}
		log.Error(ctx, "Failed to get message", messageID, err)
		utils.InternalErrorResponse(c, err)
		return
	}

	utils.DataResponse(c, http.StatusOK, message)
	log.Info(ctx, fmt.Sprintf("Retrieved message %s for user %s", messageID, userID))
}

// sendMessageNotifications sends push notifications to all thread participants except the sender
func sendMessageNotifications(threadID, senderID, messageID, content string) {
	ctx := &gin.Context{}

	// Get all thread participants
	participants, err := database.GetThreadParticipants(ctx, threadID)
	if err != nil {
		log.Error(context.Background(), "Failed to get thread participants for notifications", err)
		return
	}

	// Get sender's name
	sender, err := database.GetUserByID(senderID)
	if err != nil {
		log.Error(context.Background(), "Failed to get sender info for notification", err)
		return
	}

	senderName := sender.FirstName + " " + sender.LastName

	// Send notification to all participants except the sender
	for _, participant := range participants {
		if participant.UserID == senderID {
			continue // Don't notify the sender
		}

		// Truncate content if too long
		displayContent := content
		if len(content) > 100 {
			displayContent = content[:100] + "..."
		}

		// FriendID is the sender so muting a friend mutes their messages.
		// message_new is cap-exempt and dropped (not deferred) in quiet hours
		// — see notifications.capExempt/quietHoursDrop.
		notifications.Dispatch(notifications.DispatchOptions{
			UserID:           participant.UserID,
			Category:         notifications.CategoryFAndA,
			NotificationType: "message_new",
			DedupKey:         messageID,
			FriendID:         senderID,
			Title:            senderName,
			Body:             displayContent,
			Data: map[string]any{
				"thread_id":  threadID,
				"message_id": messageID,
				"sender_id":  senderID,
			},
		})
	}
}
