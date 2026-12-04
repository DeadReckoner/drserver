package handlers

// Unit tests for the thread WebSocket frame plumbing (drserver#128) that need
// no database: the features query flag, reaction-only delivery, and the
// reaction-frame validation that runs before any DB call. End-to-end
// coverage with Postgres is in test/integration/message_reactions_test.go.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dr/server/types"

	"github.com/gin-gonic/gin"
	gorillaws "github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHasFeature(t *testing.T) {
	assert.True(t, hasFeature([]string{"reactions"}, "reactions"))
	assert.True(t, hasFeature([]string{"foo, reactions"}, "reactions"))
	assert.True(t, hasFeature([]string{"foo", "reactions"}, "reactions"))
	assert.False(t, hasFeature(nil, "reactions"))
	assert.False(t, hasFeature([]string{""}, "reactions"))
	assert.False(t, hasFeature([]string{"reaction"}, "reactions"))
}

// connPair returns the server side and client side of one real WebSocket.
func connPair(t *testing.T) (server, client *gorillaws.Conn) {
	t.Helper()
	ch := make(chan *gorillaws.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&gorillaws.Upgrader{}).Upgrade(w, r, nil)
		require.NoError(t, err)
		ch <- c
	}))
	t.Cleanup(srv.Close)
	client, _, err := gorillaws.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	server = <-ch
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	return server, client
}

func readText(t *testing.T, c *gorillaws.Conn) string {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, b, err := c.ReadMessage()
	require.NoError(t, err)
	return string(b)
}

func TestDeliver_ReactionFramesOnlyToReactionClients(t *testing.T) {
	modernSrv, modernCli := connPair(t)
	legacySrv, legacyCli := connPair(t)
	room := &ThreadRoom{clients: map[*gorillaws.Conn]*Client{
		modernSrv: {UserID: "a", SupportsReactions: true},
		legacySrv: {UserID: "b"},
	}}

	room.deliver(roomFrame{payload: []byte(`{"type":"reaction"}`), reactionsOnly: true})
	room.deliver(roomFrame{payload: []byte(`{"type":"message"}`)})

	assert.Equal(t, `{"type":"reaction"}`, readText(t, modernCli))
	assert.Equal(t, `{"type":"message"}`, readText(t, modernCli))
	// The legacy client's first frame is the message: it never got the reaction.
	assert.Equal(t, `{"type":"message"}`, readText(t, legacyCli))
}

func TestNewOutgoingMessage_Fields(t *testing.T) {
	reply := "11111111-1111-1111-1111-111111111111"
	m := types.Messages{MessageID: "m", ThreadID: "t", UserID: "u", Content: "c",
		CreatedAt: time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC), ReplyToMessageID: &reply}
	preview := &types.MessageReplyPreview{MessageID: reply, UserID: "x", Content: "orig"}

	b, err := json.Marshal(newOutgoingMessage(m, preview))
	require.NoError(t, err)
	var f map[string]any
	require.NoError(t, json.Unmarshal(b, &f))
	assert.Equal(t, "message", f["type"])
	assert.Equal(t, reply, f["reply_to_message_id"])
	assert.Equal(t, "orig", f["reply_to"].(map[string]any)["content"])
	assert.Equal(t, []any{}, f["reactions"])

	// Not a reply: explicit nulls, still an empty reactions array.
	m.ReplyToMessageID = nil
	b, err = json.Marshal(newOutgoingMessage(m, nil))
	require.NoError(t, err)
	assert.Contains(t, string(b), `"reply_to_message_id":null`)
	assert.Contains(t, string(b), `"reply_to":null`)
	assert.Contains(t, string(b), `"reactions":[]`)
}

// Reaction frames that fail validation get a reaction_error frame before any
// database call (the handler has no DB here, so reaching one would panic).
func TestHandleIncomingReaction_ValidationErrors(t *testing.T) {
	const msgID = "22222222-2222-2222-2222-222222222222"
	cases := []struct {
		name  string
		frame string
		want  ReactionError
	}{
		{"bad message id", `{"type":"reaction","message_id":"nope","reaction":"heart"}`,
			ReactionError{Type: "reaction_error", MessageID: "nope", Error: "invalid message_id"}},
		{"missing reaction", `{"type":"reaction","message_id":"` + msgID + `"}`,
			ReactionError{Type: "reaction_error", MessageID: msgID, Error: "reaction is required (use null to remove)"}},
		{"unknown reaction", `{"type":"reaction","message_id":"` + msgID + `","reaction":"smile"}`,
			ReactionError{Type: "reaction_error", MessageID: msgID, Error: "invalid reaction"}},
		{"non-string reaction", `{"type":"reaction","message_id":"` + msgID + `","reaction":5}`,
			ReactionError{Type: "reaction_error", MessageID: msgID, Error: "invalid reaction"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srvConn, cli := connPair(t)
			room := &ThreadRoom{clients: map[*gorillaws.Conn]*Client{}}
			var in IncomingMessage
			require.NoError(t, json.Unmarshal([]byte(tc.frame), &in))

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			(&MessageHandler{}).handleIncomingReaction(c, room, srvConn, "t", "u", in)

			var got ReactionError
			require.NoError(t, json.Unmarshal([]byte(readText(t, cli)), &got))
			assert.Equal(t, tc.want, got)
		})
	}
}
