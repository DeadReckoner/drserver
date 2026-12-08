//go:build integration

package integration

// End-to-end tests for message reactions and direct replies (drserver#128):
// the real database functions and the real migration on Postgres, the REST
// message endpoints, and the thread WebSocket over a real HTTP server.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"dr/server/api/handlers"
	"dr/server/database"
	"dr/server/internal/testutil"

	"github.com/gin-gonic/gin"
	gorillaws "github.com/gorilla/websocket"
)

// chatThread creates a thread with the given participants and returns its id.
func chatThread(t *testing.T, userIDs ...string) string {
	t.Helper()
	var threadID string
	if err := testDB.Raw(`insert into public.threads default values returning thread_id`).Row().Scan(&threadID); err != nil {
		t.Fatalf("create thread: %v", err)
	}
	for _, u := range userIDs {
		if err := testDB.Exec(`insert into public.thread_participants (thread_id, user_id) values (?, ?)`, threadID, u).Error; err != nil {
			t.Fatalf("add participant: %v", err)
		}
	}
	return threadID
}

func sendMsg(t *testing.T, threadID, userID, content string) string {
	t.Helper()
	m, err := database.CreateMessage(chatCtx(userID), threadID, userID, content)
	if err != nil {
		t.Fatalf("CreateMessage: %v", err)
	}
	return m.MessageID
}

func strPtr(s string) *string { return &s }

// chatCtx is a gin context authenticated as userID, for calling the database
// functions directly.
func chatCtx(userID string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Set("user_id", userID)
	return c
}

func TestMessageReaction_UpsertKeepsOneRowAndNullDeletes(t *testing.T) {
	alice, bob := createUser(t, "UTC"), createUser(t, "UTC")
	thread := chatThread(t, alice, bob)
	msg := sendMsg(t, thread, bob, "hello")
	c := chatCtx(alice)

	first, err := database.SetMessageReaction(c, thread, alice, msg, strPtr("heart"))
	if err != nil {
		t.Fatalf("first reaction: %v", err)
	}
	second, err := database.SetMessageReaction(c, thread, alice, msg, strPtr("laugh"))
	if err != nil {
		t.Fatalf("second reaction: %v", err)
	}
	if n := countRows(t, `select count(*) from message_reactions where message_id = ? and user_id = ?`, msg, alice); n != 1 {
		t.Fatalf("rows after two upserts: got %d, want 1", n)
	}
	var got string
	if err := testDB.Raw(`select reaction from message_reactions where message_id = ? and user_id = ?`, msg, alice).Row().Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "laugh" {
		t.Fatalf("reaction: got %q, want laugh", got)
	}
	if second.UpdatedAt.Before(first.UpdatedAt) {
		t.Fatalf("updated_at went backwards: %v then %v", first.UpdatedAt, second.UpdatedAt)
	}

	// Bob's reaction is a separate row.
	if _, err := database.SetMessageReaction(chatCtx(bob), thread, bob, msg, strPtr("thumbs_up")); err != nil {
		t.Fatalf("bob reaction: %v", err)
	}

	removed, err := database.SetMessageReaction(c, thread, alice, msg, nil)
	if err != nil {
		t.Fatalf("remove reaction: %v", err)
	}
	if removed.Reaction != nil {
		t.Fatalf("removed change should carry a nil reaction")
	}
	if n := countRows(t, `select count(*) from message_reactions where message_id = ? and user_id = ?`, msg, alice); n != 0 {
		t.Fatalf("alice rows after null: got %d, want 0", n)
	}
	if n := countRows(t, `select count(*) from message_reactions where message_id = ?`, msg); n != 1 {
		t.Fatalf("bob's reaction must survive alice removing hers: got %d rows", n)
	}

	// Invalid value is rejected before touching the DB.
	if _, err := database.SetMessageReaction(c, thread, alice, msg, strPtr("thumbsup")); !errors.Is(err, database.ErrInvalidReaction) {
		t.Fatalf("invalid reaction: got %v, want ErrInvalidReaction", err)
	}
}

func TestMessageReaction_AndReply_RejectOtherThreadAndDeleted(t *testing.T) {
	alice, bob, carol := createUser(t, "UTC"), createUser(t, "UTC"), createUser(t, "UTC")
	thread := chatThread(t, alice, bob)
	other := chatThread(t, alice, carol)
	otherMsg := sendMsg(t, other, carol, "elsewhere")
	c := chatCtx(alice)

	if _, err := database.SetMessageReaction(c, thread, alice, otherMsg, strPtr("heart")); !errors.Is(err, database.ErrMessageNotInThread) {
		t.Fatalf("reaction to other thread's message: got %v, want ErrMessageNotInThread", err)
	}
	if n := countRows(t, `select count(*) from message_reactions where message_id = ?`, otherMsg); n != 0 {
		t.Fatalf("no reaction row may be written; got %d", n)
	}

	before := countRows(t, `select count(*) from messages where thread_id = ?`, thread)
	if _, _, err := database.CreateReplyMessage(c, thread, alice, "re", &otherMsg); !errors.Is(err, database.ErrMessageNotInThread) {
		t.Fatalf("reply to other thread's message: got %v, want ErrMessageNotInThread", err)
	}
	if after := countRows(t, `select count(*) from messages where thread_id = ?`, thread); after != before {
		t.Fatalf("rejected reply must not be saved: %d -> %d messages", before, after)
	}

	// Soft-deleted targets are rejected too.
	deleted := sendMsg(t, thread, bob, "soon gone")
	if err := testDB.Exec(`update messages set deleted_at = now() where message_id = ?`, deleted).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := database.SetMessageReaction(c, thread, alice, deleted, strPtr("heart")); !errors.Is(err, database.ErrMessageNotInThread) {
		t.Fatalf("reaction to deleted message: got %v", err)
	}
	if _, _, err := database.CreateReplyMessage(c, thread, alice, "re", &deleted); !errors.Is(err, database.ErrMessageNotInThread) {
		t.Fatalf("reply to deleted message: got %v", err)
	}
}

func TestMessageReaction_NonParticipantAndBlockedRejected(t *testing.T) {
	alice, bob, mallory := createUser(t, "UTC"), createUser(t, "UTC"), createUser(t, "UTC")
	thread := chatThread(t, alice, bob)
	msg := sendMsg(t, thread, bob, "hello")

	_, err := database.SetMessageReaction(chatCtx(mallory), thread, mallory, msg, strPtr("heart"))
	if err == nil || !strings.Contains(err.Error(), "not a participant") {
		t.Fatalf("non-participant: got %v, want access denied", err)
	}

	// Bob blocks Alice: Alice can no longer react.
	if err := database.CreateBlock(bob, alice); err != nil {
		t.Fatalf("CreateBlock: %v", err)
	}
	_, err = database.SetMessageReaction(chatCtx(alice), thread, alice, msg, strPtr("heart"))
	if !errors.Is(err, database.ErrBlocked) {
		t.Fatalf("blocked: got %v, want ErrBlocked", err)
	}
	if n := countRows(t, `select count(*) from message_reactions where message_id = ?`, msg); n != 0 {
		t.Fatalf("no reaction row may be written; got %d", n)
	}
}

func messagesRouter() *gin.Engine {
	return testutil.NewTestRouterFromHandlers(&handlers.Handlers{
		Message: handlers.NewMessageHandler(testDB),
	})
}

func TestGetThreadMessages_ReactionsAndReplies(t *testing.T) {
	alice, bob := createUser(t, "UTC"), createUser(t, "UTC")
	thread := chatThread(t, alice, bob)
	plain := sendMsg(t, thread, bob, "original text that is long enough to be truncated by the app")
	reply, preview, err := database.CreateReplyMessage(chatCtx(alice), thread, alice, "a reply", &plain)
	if err != nil {
		t.Fatalf("CreateReplyMessage: %v", err)
	}
	if preview == nil || preview.MessageID != plain || preview.UserID != bob {
		t.Fatalf("reply preview: %+v", preview)
	}
	if _, err := database.SetMessageReaction(chatCtx(alice), thread, alice, reply.MessageID, strPtr("heart")); err != nil {
		t.Fatal(err)
	}

	r := messagesRouter()
	w := testutil.Do(t, r, http.MethodGet, "/api/v1/threads/"+thread+"/messages", alice, nil)
	mustStatus(t, w, http.StatusOK)
	body := w.Body.String()

	var raw []map[string]json.RawMessage
	testutil.DecodeJSON(t, w, &raw)
	if len(raw) != 2 {
		t.Fatalf("want 2 messages, got %d; body=%s", len(raw), body)
	}
	// Plain message: reactions [] (not null), reply_to null, reply_to_message_id null.
	if got := string(raw[0]["reactions"]); got != "[]" {
		t.Fatalf("plain reactions: got %s, want []", got)
	}
	if got := string(raw[0]["reply_to"]); got != "null" {
		t.Fatalf("plain reply_to: got %s, want null", got)
	}
	if got := string(raw[0]["reply_to_message_id"]); got != "null" {
		t.Fatalf("plain reply_to_message_id: got %s, want null", got)
	}

	// Reply: reply_to filled with the full original; one reaction.
	var replyTo struct {
		MessageID string    `json:"message_id"`
		UserID    string    `json:"user_id"`
		Content   string    `json:"content"`
		CreatedAt time.Time `json:"created_at"`
	}
	if err := json.Unmarshal(raw[1]["reply_to"], &replyTo); err != nil {
		t.Fatalf("decode reply_to: %v; body=%s", err, body)
	}
	if replyTo.MessageID != plain || replyTo.UserID != bob ||
		replyTo.Content != "original text that is long enough to be truncated by the app" || replyTo.CreatedAt.IsZero() {
		t.Fatalf("reply_to: %+v", replyTo)
	}
	if got := string(raw[1]["reply_to_message_id"]); got != `"`+plain+`"` {
		t.Fatalf("reply_to_message_id: got %s", got)
	}
	var reactions []struct {
		UserID    string    `json:"user_id"`
		Reaction  string    `json:"reaction"`
		UpdatedAt time.Time `json:"updated_at"`
	}
	if err := json.Unmarshal(raw[1]["reactions"], &reactions); err != nil {
		t.Fatal(err)
	}
	if len(reactions) != 1 || reactions[0].UserID != alice || reactions[0].Reaction != "heart" || reactions[0].UpdatedAt.IsZero() {
		t.Fatalf("reactions: %+v", reactions)
	}

	// Single message endpoint carries the same fields.
	w = testutil.Do(t, r, http.MethodGet, "/api/v1/threads/message/"+reply.MessageID, alice, nil)
	mustStatus(t, w, http.StatusOK)
	if !strings.Contains(w.Body.String(), `"reaction":"heart"`) || !strings.Contains(w.Body.String(), `"reply_to":{`) {
		t.Fatalf("GET message: body=%s", w.Body.String())
	}

	// Soft-deleting the original hides the preview but keeps the pointer.
	if err := testDB.Exec(`update messages set deleted_at = now() where message_id = ?`, plain).Error; err != nil {
		t.Fatal(err)
	}
	w = testutil.Do(t, r, http.MethodGet, "/api/v1/threads/"+thread+"/messages", alice, nil)
	mustStatus(t, w, http.StatusOK)
	raw = nil
	testutil.DecodeJSON(t, w, &raw)
	if len(raw) != 1 || string(raw[0]["reply_to"]) != "null" || string(raw[0]["reply_to_message_id"]) != `"`+plain+`"` {
		t.Fatalf("after soft delete: body=%s", w.Body.String())
	}
}

// ---------------------------------------------------------------------------
// WebSocket
// ---------------------------------------------------------------------------

func dialThread(t *testing.T, srv *httptest.Server, threadID, userID, query string) *gorillaws.Conn {
	t.Helper()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws/messages/" + threadID + query
	hdr := http.Header{}
	hdr.Set(testutil.TestUserIDHeader, userID)
	conn, resp, err := gorillaws.DefaultDialer.Dial(url, hdr)
	if err != nil {
		t.Fatalf("dial %s: %v (resp=%v)", url, err, resp)
	}
	t.Cleanup(func() { _ = conn.Close() })
	// Round-trip a frame so the server has registered this client in the
	// room before the test relies on broadcasts reaching it.
	writeFrame(t, conn, map[string]any{"type": "ping-unknown"})
	if f := readFrame(t, conn); f["error"] != "unknown message type" {
		t.Fatalf("handshake frame: %v", f)
	}
	return conn
}

func writeFrame(t *testing.T, conn *gorillaws.Conn, v any) {
	t.Helper()
	if err := conn.WriteJSON(v); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func readFrame(t *testing.T, conn *gorillaws.Conn) map[string]any {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var f map[string]any
	if err := conn.ReadJSON(&f); err != nil {
		t.Fatalf("read: %v", err)
	}
	return f
}

func TestThreadWebSocket_RepliesReactionsAndLegacyClients(t *testing.T) {
	alice, bob, carol := createUser(t, "UTC"), createUser(t, "UTC"), createUser(t, "UTC")
	thread := chatThread(t, alice, bob)
	other := chatThread(t, alice, carol)
	otherMsg := sendMsg(t, other, carol, "elsewhere")

	// Record pushes instead of dispatching them, so no goroutine touches the
	// DB after the suite ends, and so we can check reactions don't push.
	var pushMu sync.Mutex
	var pushed []string
	h := handlers.NewMessageHandler(testDB)
	h.SetNotifierForTest(func(_, _, messageID, _ string) {
		pushMu.Lock()
		defer pushMu.Unlock()
		pushed = append(pushed, messageID)
	})
	srv := httptest.NewServer(testutil.NewTestRouterFromHandlers(&handlers.Handlers{Message: h}))
	defer srv.Close()

	modern := dialThread(t, srv, thread, alice, "?features=reactions")
	legacy := dialThread(t, srv, thread, bob, "")

	// A legacy frame with no "type" still creates a message.
	writeFrame(t, legacy, map[string]any{"content": "hi from old app"})
	for _, conn := range []*gorillaws.Conn{modern, legacy} {
		f := readFrame(t, conn)
		if f["type"] != "message" || f["content"] != "hi from old app" || f["reply_to"] != nil || f["reply_to_message_id"] != nil {
			t.Fatalf("legacy message broadcast: %v", f)
		}
		if r, ok := f["reactions"].([]any); !ok || len(r) != 0 {
			t.Fatalf("message frame reactions must be []: %v", f["reactions"])
		}
	}
	var original string
	if err := testDB.Raw(`select message_id from messages where thread_id = ? and content = ?`, thread, "hi from old app").Row().Scan(&original); err != nil {
		t.Fatalf("legacy message not saved: %v", err)
	}

	// Reply from the new app.
	writeFrame(t, modern, map[string]any{"type": "message", "content": "replying", "reply_to_message_id": original})
	for _, conn := range []*gorillaws.Conn{modern, legacy} {
		f := readFrame(t, conn)
		rt, _ := f["reply_to"].(map[string]any)
		if f["type"] != "message" || f["reply_to_message_id"] != original || rt == nil ||
			rt["message_id"] != original || rt["user_id"] != bob || rt["content"] != "hi from old app" {
			t.Fatalf("reply broadcast: %v", f)
		}
	}

	// Reply to another thread's message: error frame, nothing saved, no broadcast.
	writeFrame(t, modern, map[string]any{"type": "message", "content": "bad", "reply_to_message_id": otherMsg})
	if f := readFrame(t, modern); f["error"] == nil {
		t.Fatalf("expected error frame, got %v", f)
	}
	if n := countRows(t, `select count(*) from messages where thread_id = ? and content = 'bad'`, thread); n != 0 {
		t.Fatalf("rejected reply was saved")
	}

	// Reaction: broadcast only to the features=reactions connection.
	writeFrame(t, modern, map[string]any{"type": "reaction", "message_id": original, "reaction": "heart"})
	f := readFrame(t, modern)
	if f["type"] != "reaction" || f["thread_id"] != thread || f["message_id"] != original ||
		f["user_id"] != alice || f["reaction"] != "heart" || f["updated_at"] == "" {
		t.Fatalf("reaction broadcast: %v", f)
	}
	if _, err := time.Parse(time.RFC3339, f["updated_at"].(string)); err != nil {
		t.Fatalf("updated_at not RFC3339: %v", f["updated_at"])
	}

	// Removal.
	writeFrame(t, modern, map[string]any{"type": "reaction", "message_id": original, "reaction": nil})
	f = readFrame(t, modern)
	if f["type"] != "reaction" || f["reaction"] != nil {
		t.Fatalf("removal broadcast: %v", f)
	}
	if n := countRows(t, `select count(*) from message_reactions where message_id = ?`, original); n != 0 {
		t.Fatalf("reaction row not deleted")
	}

	// Invalid reaction and other-thread target: reaction_error to the sender only.
	writeFrame(t, modern, map[string]any{"type": "reaction", "message_id": original, "reaction": "smile"})
	f = readFrame(t, modern)
	if f["type"] != "reaction_error" || f["message_id"] != original || f["error"] != "invalid reaction" {
		t.Fatalf("invalid reaction error: %v", f)
	}
	writeFrame(t, modern, map[string]any{"type": "reaction", "message_id": otherMsg, "reaction": "heart"})
	f = readFrame(t, modern)
	if f["type"] != "reaction_error" || f["message_id"] != otherMsg {
		t.Fatalf("other-thread reaction error: %v", f)
	}

	// The legacy connection never saw any reaction frame: the next frame it
	// receives is the next chat message.
	writeFrame(t, modern, map[string]any{"type": "message", "content": "after reactions"})
	_ = readFrame(t, modern)
	if f := readFrame(t, legacy); f["type"] != "message" || f["content"] != "after reactions" {
		t.Fatalf("legacy client received a non-message frame: %v", f)
	}

	// One push per saved message (legacy, reply, "after reactions"); none for
	// reactions or rejected frames. Pushes run in goroutines, so poll briefly.
	deadline := time.Now().Add(2 * time.Second)
	for {
		pushMu.Lock()
		n := len(pushed)
		pushMu.Unlock()
		if n == 3 || time.Now().After(deadline) {
			if n != 3 {
				t.Fatalf("pushes: got %d, want 3", n)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}
