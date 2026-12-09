package handlers

// Cross-machine chat relay (drserver#132).
//
// Each server machine keeps its own thread rooms (who has a thread WebSocket
// open on this machine). When a machine saves a chat event it delivers it to
// its own room as before and then publishes a Postgres NOTIFY carrying only
// ids. Every machine holds one dedicated LISTEN connection; on a notification
// from another machine it loads what it needs and broadcasts to its own room
// with the same frame builders as the local path.
//
// Rules:
//   - Only ids (and for reactions the validated reaction value and its
//     timestamp) go into the notification. Message text never does, and is
//     never logged here.
//   - Every notification is tagged with the publishing ChatHub's instance id;
//     a hub ignores its own, because it already delivered the event locally.
//   - The relay never sends push notifications; the saving machine does that
//     once.
//   - A relay failure is logged and never fails the send or local delivery.
//   - The listener never trusts a quiet connection: after relayIdleCheck
//     without a notification it pings Postgres and reconnects if the ping
//     fails, so a connection that died without a reset is noticed quickly.
//   - The listener never waits on one room: a relayed frame for a room whose
//     buffer is full is dropped and logged, so one stuck thread cannot hold
//     up relayed delivery for the others.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"dr/server/database"
	"dr/server/log"
	"dr/server/types"

	"github.com/google/uuid"
	gorillaws "github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// chatRelayChannel is the Postgres NOTIFY channel for chat events.
const chatRelayChannel = "chat_events"

// Relay event kinds.
const (
	relayKindMessage  = "message"
	relayKindReaction = "reaction"
)

const (
	relayPublishTimeout   = 2 * time.Second
	relayMinBackoff       = time.Second
	relayMaxBackoff       = 30 * time.Second
	relayMaxPayloadLength = 8000 // Postgres NOTIFY payload limit

	// relayIdleCheck is how long the listener waits for a notification
	// before it checks that the connection still works. relayPingTimeout
	// bounds that check, so a silently dead connection is replaced after at
	// most relayIdleCheck + relayPingTimeout (plus the reconnect backoff).
	relayIdleCheck   = 30 * time.Second
	relayPingTimeout = 5 * time.Second
	// relayConnectTimeout bounds connecting and LISTEN when the DSN sets no
	// connect_timeout of its own.
	relayConnectTimeout = 10 * time.Second
	// relayLoadTimeout bounds loading a relayed message on the listener.
	relayLoadTimeout = 5 * time.Second
)

// relayEvent is the NOTIFY payload. Keys are short to keep it small.
type relayEvent struct {
	Origin    string `json:"o"`
	Kind      string `json:"k"`
	ThreadID  string `json:"t"`
	MessageID string `json:"m"`
	// Reaction events only. Reaction is nil when the reaction was removed.
	UserID    string  `json:"u,omitempty"`
	Reaction  *string `json:"r,omitempty"`
	UpdatedAt string  `json:"at,omitempty"`
}

// ChatHub is one server instance's chat state: the thread rooms of the
// clients connected to it, and its side of the cross-machine relay.
// Production uses one hub per process (DefaultChatHub).
type ChatHub struct {
	instanceID string

	roomsMu sync.Mutex
	rooms   map[string]*ThreadRoom

	publishMu sync.RWMutex
	publish   func(ctx context.Context, channel, payload string) error

	// Listener health-check timing; see relayIdleCheck and relayPingTimeout.
	idleCheck   time.Duration
	pingTimeout time.Duration

	listening atomic.Bool
}

// NewChatHub returns a hub with its own rooms and a fresh instance id that
// publishes through database.NotifyChannel.
func NewChatHub() *ChatHub {
	return &ChatHub{
		instanceID:  uuid.NewString(),
		rooms:       make(map[string]*ThreadRoom),
		publish:     database.NotifyChannel,
		idleCheck:   relayIdleCheck,
		pingTimeout: relayPingTimeout,
	}
}

var defaultChatHub = NewChatHub()

// DefaultChatHub is the process-wide hub used by NewMessageHandler. main
// starts its listener with Listen.
func DefaultChatHub() *ChatHub { return defaultChatHub }

// InstanceID identifies this hub in relay notifications.
func (h *ChatHub) InstanceID() string { return h.instanceID }

// Listening reports whether the LISTEN connection is currently up.
func (h *ChatHub) Listening() bool { return h.listening.Load() }

// SetPublisherForTest replaces the NOTIFY sender. Test-only.
func (h *ChatHub) SetPublisherForTest(fn func(ctx context.Context, channel, payload string) error) {
	h.publishMu.Lock()
	defer h.publishMu.Unlock()
	h.publish = fn
}

// SetListenTimingForTest shortens the listener's health-check timing. Call it
// before Listen. Test-only.
func (h *ChatHub) SetListenTimingForTest(idleCheck, pingTimeout time.Duration) {
	h.idleCheck = idleCheck
	h.pingTimeout = pingTimeout
}

// room gets the room for a thread, creating it (and its broadcast loop) if
// needed.
func (h *ChatHub) room(threadID string) *ThreadRoom {
	h.roomsMu.Lock()
	defer h.roomsMu.Unlock()

	room, exists := h.rooms[threadID]
	if !exists {
		room = &ThreadRoom{
			clients:   make(map[*gorillaws.Conn]*Client),
			broadcast: make(chan roomFrame, 256),
		}
		h.rooms[threadID] = room
		go room.handleBroadcast()
	}
	return room
}

// existingRoom returns the room for a thread, or nil when no client on this
// machine has ever opened it.
func (h *ChatHub) existingRoom(threadID string) *ThreadRoom {
	h.roomsMu.Lock()
	defer h.roomsMu.Unlock()
	return h.rooms[threadID]
}

// publishMessage relays a saved message to the other machines.
func (h *ChatHub) publishMessage(ctx context.Context, threadID, messageID string) {
	h.publishEvent(ctx, relayEvent{Kind: relayKindMessage, ThreadID: threadID, MessageID: messageID})
}

// publishReaction relays a reaction change to the other machines.
func (h *ChatHub) publishReaction(ctx context.Context, f OutgoingReaction) {
	h.publishEvent(ctx, relayEvent{
		Kind:      relayKindReaction,
		ThreadID:  f.ThreadID,
		MessageID: f.MessageID,
		UserID:    f.UserID,
		Reaction:  f.Reaction,
		UpdatedAt: f.UpdatedAt,
	})
}

// publishEvent sends ev to the other machines. Errors are logged (ids only)
// and otherwise ignored: the event is already saved and delivered locally.
func (h *ChatHub) publishEvent(ctx context.Context, ev relayEvent) {
	ev.Origin = h.instanceID
	b, err := json.Marshal(ev)
	if err != nil {
		log.Error(ctx, "chat relay: marshal event", ev.Kind, ev.ThreadID, ev.MessageID, err)
		return
	}
	if len(b) > relayMaxPayloadLength {
		log.Error(ctx, "chat relay: payload too large", ev.Kind, ev.ThreadID, ev.MessageID, len(b))
		return
	}

	h.publishMu.RLock()
	publish := h.publish
	h.publishMu.RUnlock()

	// Detached from the request: a closed WebSocket must not cancel the
	// publish of an event that was already saved.
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), relayPublishTimeout)
	defer cancel()
	if err := publish(pctx, chatRelayChannel, string(b)); err != nil {
		log.Error(ctx, "chat relay: publish failed", ev.Kind, ev.ThreadID, ev.MessageID, err)
	}
}

// handleNotification delivers one relayed event to this machine's room for
// the thread. It reports whether a frame was queued for the room. Own
// notifications, threads nobody here has open, and bad payloads are skipped.
func (h *ChatHub) handleNotification(ctx context.Context, payload string) bool {
	var ev relayEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		log.Warn(ctx, "chat relay: undecodable notification", err)
		return false
	}
	if ev.Origin == h.instanceID {
		return false // already delivered locally by this instance
	}
	room := h.existingRoom(ev.ThreadID)
	if room == nil {
		return false
	}

	var frame roomFrame
	switch ev.Kind {
	case relayKindMessage:
		loadCtx, cancel := context.WithTimeout(ctx, relayLoadTimeout)
		msg, replyTo, err := database.GetRelayedMessage(loadCtx, ev.ThreadID, ev.MessageID)
		cancel()
		if err != nil {
			if !errors.Is(err, database.ErrMessageNotInThread) {
				log.Error(ctx, "chat relay: load message", ev.ThreadID, ev.MessageID, err)
			}
			return false
		}
		b, err := json.Marshal(newOutgoingMessage(msg, replyTo))
		if err != nil {
			return false
		}
		frame = roomFrame{payload: b}
	case relayKindReaction:
		if ev.Reaction != nil && !types.IsValidReaction(*ev.Reaction) {
			log.Warn(ctx, "chat relay: invalid reaction in notification", ev.ThreadID, ev.MessageID)
			return false
		}
		b, err := json.Marshal(OutgoingReaction{
			Type:      FrameTypeReaction,
			ThreadID:  ev.ThreadID,
			MessageID: ev.MessageID,
			UserID:    ev.UserID,
			Reaction:  ev.Reaction,
			UpdatedAt: ev.UpdatedAt,
		})
		if err != nil {
			return false
		}
		frame = roomFrame{payload: b, reactionsOnly: true}
	default:
		log.Warn(ctx, "chat relay: unknown event kind", ev.Kind)
		return false
	}

	// Never block the listener on one room: it serves every thread on this
	// machine. A full buffer means the room is stuck behind a client write.
	select {
	case room.broadcast <- frame:
		return true
	default:
		log.Warn(ctx, "chat relay: room buffer full, dropped relayed frame", ev.Kind, ev.ThreadID, ev.MessageID)
		return false
	}
}

// Listen holds one dedicated LISTEN connection to dsn (not from the GORM
// pool) and delivers notifications from other machines until ctx is done.
// On any error it logs, closes the connection, and reconnects with
// exponential backoff (1s doubling to 30s, reset after a successful LISTEN).
func (h *ChatHub) Listen(ctx context.Context, dsn string) {
	backoff := relayMinBackoff
	for ctx.Err() == nil {
		established, err := h.listenOnce(ctx, dsn)
		if ctx.Err() != nil {
			return
		}
		if established {
			backoff = relayMinBackoff
		}
		log.Error(ctx, "chat relay: listener disconnected, retrying", backoff.String(), err)

		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		backoff = min(backoff*2, relayMaxBackoff)
	}
}

// listenOnce runs one LISTEN session. established is true once LISTEN
// succeeded.
func (h *ChatHub) listenOnce(ctx context.Context, dsn string) (established bool, err error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return false, err
	}
	// Simple protocol, as database.Connect uses, so a pooler in front of
	// Postgres never sees prepared statements from this connection.
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = relayConnectTimeout
	}

	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer func() {
		h.listening.Store(false)
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()

	listenCtx, cancel := context.WithTimeout(ctx, cfg.ConnectTimeout)
	_, err = conn.Exec(listenCtx, "LISTEN "+chatRelayChannel)
	cancel()
	if err != nil {
		return false, err
	}
	h.listening.Store(true)
	log.Info(ctx, "chat relay: listening", h.instanceID)

	for {
		// Wait for a notification, but only for idleCheck. A wait that
		// times out leaves the connection usable (pgx closes it only on
		// other errors), so the loop can ping and then wait again.
		waitCtx, cancel := context.WithTimeout(ctx, h.idleCheck)
		n, err := conn.WaitForNotification(waitCtx)
		cancel()
		if n != nil && n.Channel == chatRelayChannel {
			h.handleNotification(ctx, n.Payload)
		}
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		if !pgconn.Timeout(err) {
			return true, err
		}

		// Nothing arrived for idleCheck. That is normal when chat is quiet,
		// and also what a connection that died without a reset looks like,
		// so ask Postgres. Notifications that arrive during the ping are
		// kept by pgx and returned by the next wait.
		pingCtx, cancel := context.WithTimeout(ctx, h.pingTimeout)
		err = conn.Ping(pingCtx)
		cancel()
		if err != nil {
			return true, fmt.Errorf("health check failed: %w", err)
		}
	}
}
