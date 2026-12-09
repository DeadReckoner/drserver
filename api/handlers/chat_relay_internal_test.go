package handlers

// Unit tests for the cross-machine chat relay (drserver#132) that need no
// database. The two-instance end-to-end test against real Postgres is in
// test/integration/chat_relay_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	gorillaws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hubWithClients returns a hub whose room for threadID holds one client that
// opted in to reactions and one that did not, and the client ends of both.
func hubWithClients(t *testing.T, threadID string) (hub *ChatHub, modern, legacy *gorillaws.Conn) {
	t.Helper()
	modernSrv, modernCli := connPair(t)
	legacySrv, legacyCli := connPair(t)
	hub = NewChatHub()
	room := hub.room(threadID)
	room.mutex.Lock()
	room.clients[modernSrv] = &Client{UserID: "a", ThreadID: threadID, SupportsReactions: true}
	room.clients[legacySrv] = &Client{UserID: "b", ThreadID: threadID}
	room.mutex.Unlock()
	return hub, modernCli, legacyCli
}

// expectNoFrame fails if c receives anything within a short window.
func expectNoFrame(t *testing.T, c *gorillaws.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	_, b, err := c.ReadMessage()
	require.Error(t, err, "unexpected frame: %s", b)
}

func reactionNotification(t *testing.T, origin, threadID string) string {
	t.Helper()
	r := "heart"
	b, err := json.Marshal(relayEvent{
		Origin: origin, Kind: relayKindReaction, ThreadID: threadID, MessageID: "m1",
		UserID: "u1", Reaction: &r, UpdatedAt: "2026-12-09T13:00:00.123456Z",
	})
	require.NoError(t, err)
	return string(b)
}

func TestChatRelay_IgnoresOwnNotifications(t *testing.T) {
	hub, modern, legacy := hubWithClients(t, "t1")

	assert.False(t, hub.handleNotification(context.Background(), reactionNotification(t, hub.InstanceID(), "t1")))
	expectNoFrame(t, modern)
	expectNoFrame(t, legacy)
}

func TestChatRelay_DeliversOtherInstancesReactionsToOptedInClientsOnly(t *testing.T) {
	hub, modern, legacy := hubWithClients(t, "t1")

	assert.True(t, hub.handleNotification(context.Background(), reactionNotification(t, "other-instance", "t1")))
	assert.JSONEq(t,
		`{"type":"reaction","thread_id":"t1","message_id":"m1","user_id":"u1","reaction":"heart","updated_at":"2026-12-09T13:00:00.123456Z"}`,
		readText(t, modern))
	expectNoFrame(t, legacy)

	// Removal: reaction null.
	b, _ := json.Marshal(relayEvent{Origin: "other-instance", Kind: relayKindReaction, ThreadID: "t1", MessageID: "m1", UserID: "u1", UpdatedAt: "x"})
	assert.True(t, hub.handleNotification(context.Background(), string(b)))
	assert.Contains(t, readText(t, modern), `"reaction":null`)
}

func TestChatRelay_SkipsUnknownThreadsAndBadPayloads(t *testing.T) {
	hub, modern, _ := hubWithClients(t, "t1")
	ctx := context.Background()

	// No room for t2 on this instance: nothing to do (and no room created).
	assert.False(t, hub.handleNotification(ctx, reactionNotification(t, "other", "t2")))
	assert.Nil(t, hub.existingRoom("t2"))

	assert.False(t, hub.handleNotification(ctx, "not json"))
	assert.False(t, hub.handleNotification(ctx, `{"o":"other","k":"bogus","t":"t1","m":"m1"}`))
	assert.False(t, hub.handleNotification(ctx, `{"o":"other","k":"reaction","t":"t1","m":"m1","u":"u","r":"smile"}`))
	expectNoFrame(t, modern)
}

// A room whose buffer is full (stuck behind a client write) must not hold up
// the listener, which serves every thread on the machine: the relayed frame
// is dropped instead.
func TestChatRelay_FullRoomBufferDoesNotBlockTheListener(t *testing.T) {
	hub := NewChatHub()
	// A room nobody drains, with its one-frame buffer already full.
	stuck := &ThreadRoom{clients: make(map[*gorillaws.Conn]*Client), broadcast: make(chan roomFrame, 1)}
	stuck.broadcast <- roomFrame{payload: []byte("{}")}
	hub.roomsMu.Lock()
	hub.rooms["t1"] = stuck
	hub.roomsMu.Unlock()

	delivered := make(chan bool, 1)
	go func() {
		delivered <- hub.handleNotification(context.Background(), reactionNotification(t, "other-instance", "t1"))
	}()
	select {
	case ok := <-delivered:
		assert.False(t, ok, "frame for a full room must be dropped")
	case <-time.After(2 * time.Second):
		t.Fatal("handleNotification blocked on a full room buffer")
	}
	assert.Len(t, stuck.broadcast, 1, "nothing was added to the full buffer")
}

func TestChatRelay_PublishSendsOnlyIdsTaggedWithInstance(t *testing.T) {
	hub := NewChatHub()
	var channel, payload string
	hub.SetPublisherForTest(func(_ context.Context, ch, p string) error {
		channel, payload = ch, p
		return nil
	})

	hub.publishMessage(context.Background(), "thread-1", "msg-1")
	assert.Equal(t, chatRelayChannel, channel)
	assert.JSONEq(t, `{"o":"`+hub.InstanceID()+`","k":"message","t":"thread-1","m":"msg-1"}`, payload)
}

func TestChatRelay_PublishFailureDoesNotPanicOrBlock(t *testing.T) {
	hub := NewChatHub()
	calls := 0
	hub.SetPublisherForTest(func(ctx context.Context, _, _ string) error {
		calls++
		_, hasDeadline := ctx.Deadline()
		assert.True(t, hasDeadline, "publish must be bounded by a timeout")
		return errors.New("relay down")
	})

	// A request context that is already cancelled (client went away) must
	// still be published, detached from the request.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hub.publishMessage(ctx, "t", "m")
	hub.publishReaction(ctx, OutgoingReaction{ThreadID: "t", MessageID: "m", UserID: "u"})
	assert.Equal(t, 2, calls)
}

func TestChatRelay_PublishRejectsOversizedPayload(t *testing.T) {
	hub := NewChatHub()
	called := false
	hub.SetPublisherForTest(func(context.Context, string, string) error { called = true; return nil })
	hub.publishMessage(context.Background(), strings.Repeat("x", relayMaxPayloadLength), "m")
	assert.False(t, called)
}

func TestChatRelay_ListenStopsOnCancelWhenDatabaseUnreachable(t *testing.T) {
	hub := NewChatHub()
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	done := make(chan struct{})
	go func() {
		hub.Listen(ctx, "postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=1")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Listen did not return after its context was cancelled")
	}
	assert.False(t, hub.Listening())
}
