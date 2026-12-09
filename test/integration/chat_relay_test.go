//go:build integration

package integration

// End-to-end tests for the cross-machine chat relay (drserver#132): two
// independent ChatHubs ("server instances") in one process, each with its own
// rooms, its own HTTP server and its own LISTEN connection to real Postgres.

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dr/server/api/handlers"
	"dr/server/internal/testutil"

	gorillaws "github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
)

// pushRecorder records push-notification calls instead of dispatching them.
type pushRecorder struct {
	mu  sync.Mutex
	ids []string
}

func (p *pushRecorder) notify(_, _, messageID, _ string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ids = append(p.ids, messageID)
}

func (p *pushRecorder) snapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.ids...)
}

// startInstance runs one "server instance": a hub listening on the database,
// and an HTTP server whose message handler uses that hub.
func startInstance(t *testing.T, pushes *pushRecorder) (*handlers.ChatHub, *httptest.Server) {
	t.Helper()
	return startInstanceOn(t, pushes, testDSN, nil)
}

// startInstanceOn is startInstance with the listener connecting to dsn, and
// an optional hook to adjust the hub before it starts listening.
func startInstanceOn(t *testing.T, pushes *pushRecorder, dsn string, configure func(*handlers.ChatHub)) (*handlers.ChatHub, *httptest.Server) {
	t.Helper()
	hub := handlers.NewChatHub()
	if configure != nil {
		configure(hub)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { hub.Listen(ctx, dsn); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	deadline := time.Now().Add(10 * time.Second)
	for !hub.Listening() {
		if time.Now().After(deadline) {
			t.Fatal("chat relay listener did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	h := handlers.NewMessageHandlerWithHub(testDB, hub)
	h.SetNotifierForTest(pushes.notify)
	srv := httptest.NewServer(testutil.NewTestRouterFromHandlers(&handlers.Handlers{Message: h}))
	t.Cleanup(srv.Close)
	return hub, srv
}

// expectSilence fails if conn receives any frame within a short window.
func expectSilence(t *testing.T, name string, conn *gorillaws.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	var f map[string]any
	if err := conn.ReadJSON(&f); err == nil {
		t.Fatalf("%s received an unexpected frame: %v", name, f)
	}
}

func TestChatRelay_TwoInstances(t *testing.T) {
	alice, bob := createUser(t, "UTC"), createUser(t, "UTC")
	thread := chatThread(t, alice, bob)

	pushes := &pushRecorder{}
	_, srvA := startInstance(t, pushes)
	_, srvB := startInstance(t, pushes)

	// Alice on instance A, Bob on instance B, both with reactions. Each
	// instance also holds a client that did not opt in to reactions.
	aliceA := dialThread(t, srvA, thread, alice, "?features=reactions")
	bobB := dialThread(t, srvB, thread, bob, "?features=reactions")
	legacyA := dialThread(t, srvA, thread, bob, "")
	legacyB := dialThread(t, srvB, thread, alice, "")

	all := map[string]*gorillaws.Conn{"aliceA": aliceA, "bobB": bobB, "legacyA": legacyA, "legacyB": legacyB}
	reactionClients := map[string]*gorillaws.Conn{"aliceA": aliceA, "bobB": bobB}

	// readEach reads exactly one frame from every client and checks they are
	// identical, whichever instance built them.
	readEach := func(clients map[string]*gorillaws.Conn) map[string]any {
		t.Helper()
		var first map[string]any
		var firstName string
		for name, conn := range clients {
			f := readFrame(t, conn)
			if first == nil {
				first, firstName = f, name
				continue
			}
			if !reflect.DeepEqual(first, f) {
				t.Fatalf("frames differ:\n%s: %v\n%s: %v", firstName, first, name, f)
			}
		}
		return first
	}

	// 1. New message from instance A reaches everyone on A and B.
	writeFrame(t, aliceA, map[string]any{"type": "message", "content": "hello across machines"})
	msg := readEach(all)
	if msg["type"] != "message" || msg["content"] != "hello across machines" || msg["user_id"] != alice {
		t.Fatalf("message frame: %v", msg)
	}
	msgID := msg["message_id"].(string)

	// 2. Reply from instance B reaches everyone, with the reply preview.
	writeFrame(t, bobB, map[string]any{"type": "message", "content": "a reply", "reply_to_message_id": msgID})
	reply := readEach(all)
	replyTo, _ := reply["reply_to"].(map[string]any)
	if reply["content"] != "a reply" || reply["reply_to_message_id"] != msgID || replyTo == nil ||
		replyTo["message_id"] != msgID || replyTo["content"] != "hello across machines" {
		t.Fatalf("reply frame: %v", reply)
	}

	// 3. Reactions: set (B), replace (A), remove (A). Only opted-in clients
	// on either instance receive them.
	writeFrame(t, bobB, map[string]any{"type": "reaction", "message_id": msgID, "reaction": "heart"})
	if f := readEach(reactionClients); f["type"] != "reaction" || f["user_id"] != bob || f["reaction"] != "heart" {
		t.Fatalf("set reaction frame: %v", f)
	}
	writeFrame(t, aliceA, map[string]any{"type": "reaction", "message_id": msgID, "reaction": "heart"})
	if f := readEach(reactionClients); f["user_id"] != alice || f["reaction"] != "heart" {
		t.Fatalf("alice set reaction frame: %v", f)
	}
	writeFrame(t, aliceA, map[string]any{"type": "reaction", "message_id": msgID, "reaction": "laugh"})
	if f := readEach(reactionClients); f["user_id"] != alice || f["reaction"] != "laugh" {
		t.Fatalf("replace reaction frame: %v", f)
	}
	writeFrame(t, aliceA, map[string]any{"type": "reaction", "message_id": msgID, "reaction": nil})
	if f := readEach(reactionClients); f["type"] != "reaction" || f["user_id"] != alice || f["reaction"] != nil {
		t.Fatalf("remove reaction frame: %v", f)
	}

	// Error frames stay with the sender: an invalid reaction on B.
	writeFrame(t, bobB, map[string]any{"type": "reaction", "message_id": msgID, "reaction": "smile"})
	if f := readFrame(t, bobB); f["type"] != "reaction_error" {
		t.Fatalf("reaction_error: %v", f)
	}

	// 4. Sentinel message: the next frame every client gets is this one, so
	// no client — legacy ones included — got an extra or duplicate frame
	// above; and nothing more arrives after it.
	writeFrame(t, bobB, map[string]any{"type": "message", "content": "sentinel"})
	if f := readEach(all); f["content"] != "sentinel" {
		t.Fatalf("sentinel: %v", f)
	}
	for name, conn := range all {
		expectSilence(t, name, conn)
	}

	// 5. One push per saved message (message, reply, sentinel), no matter
	// how many instances delivered it.
	deadline := time.Now().Add(2 * time.Second)
	for len(pushes.snapshot()) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // give any stray extra push time to show up
	got := pushes.snapshot()
	if len(got) != 3 {
		t.Fatalf("pushes: got %d (%v), want 3", len(got), got)
	}
	seen := map[string]bool{}
	for _, id := range got {
		if seen[id] {
			t.Fatalf("duplicate push for message %s", id)
		}
		seen[id] = true
	}
}

func TestChatRelay_RelayFailureDoesNotFailSend(t *testing.T) {
	alice, bob := createUser(t, "UTC"), createUser(t, "UTC")
	thread := chatThread(t, alice, bob)

	// This instance's relay is down: no listener, and every publish fails.
	hub := handlers.NewChatHub()
	var mu sync.Mutex
	publishCalls := 0
	hub.SetPublisherForTest(func(context.Context, string, string) error {
		mu.Lock()
		defer mu.Unlock()
		publishCalls++
		return errors.New("relay unavailable")
	})
	pushes := &pushRecorder{}
	h := handlers.NewMessageHandlerWithHub(testDB, hub)
	h.SetNotifierForTest(pushes.notify)
	srv := httptest.NewServer(testutil.NewTestRouterFromHandlers(&handlers.Handlers{Message: h}))
	defer srv.Close()

	aliceConn := dialThread(t, srv, thread, alice, "?features=reactions")
	bobConn := dialThread(t, srv, thread, bob, "?features=reactions")

	writeFrame(t, aliceConn, map[string]any{"type": "message", "content": "still works"})
	var msgID string
	for _, conn := range []*gorillaws.Conn{aliceConn, bobConn} {
		f := readFrame(t, conn)
		if f["type"] != "message" || f["content"] != "still works" {
			t.Fatalf("local delivery with relay down: %v", f)
		}
		msgID = f["message_id"].(string)
	}
	if n := countRows(t, `select count(*) from messages where message_id = ?`, msgID); n != 1 {
		t.Fatalf("message not saved: %d rows", n)
	}

	writeFrame(t, bobConn, map[string]any{"type": "reaction", "message_id": msgID, "reaction": "heart"})
	for _, conn := range []*gorillaws.Conn{aliceConn, bobConn} {
		if f := readFrame(t, conn); f["type"] != "reaction" || f["reaction"] != "heart" {
			t.Fatalf("local reaction with relay down: %v", f)
		}
	}

	mu.Lock()
	calls := publishCalls
	mu.Unlock()
	if calls != 2 {
		t.Fatalf("publish attempts: got %d, want 2", calls)
	}

	deadline := time.Now().Add(2 * time.Second)
	for len(pushes.snapshot()) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(pushes.snapshot()); n != 1 {
		t.Fatalf("pushes with relay down: got %d, want 1", n)
	}
}

// stallProxy is a TCP proxy in front of Postgres that can make the
// connections it currently carries go silent: bytes stop flowing in both
// directions and nothing is closed, which is what a path that dies without a
// FIN or RST looks like to the client. Connections made afterwards work.
type stallProxy struct {
	ln     net.Listener
	target string

	mu    sync.Mutex
	pairs []*proxyPair
}

type proxyPair struct {
	client, upstream net.Conn
	stalled          atomic.Bool
}

func newStallProxy(t *testing.T, target string) *stallProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("stall proxy listen: %v", err)
	}
	p := &stallProxy{ln: ln, target: target}
	go p.serve()
	t.Cleanup(p.close)
	return p
}

func (p *stallProxy) serve() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		upstream, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		pair := &proxyPair{client: client, upstream: upstream}
		p.mu.Lock()
		p.pairs = append(p.pairs, pair)
		p.mu.Unlock()
		go pair.pipe(upstream, client)
		go pair.pipe(client, upstream)
	}
}

// pipe copies src to dst until the pair is stalled; from then on it swallows
// what it reads and closes nothing.
func (pp *proxyPair) pipe(dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if pp.stalled.Load() {
			if err != nil {
				return
			}
			continue
		}
		if err != nil {
			_ = dst.Close()
			return
		}
		if _, err := dst.Write(buf[:n]); err != nil {
			return
		}
	}
}

// accepted is how many client connections the proxy has carried so far.
func (p *stallProxy) accepted() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.pairs)
}

// stallExisting silences every connection the proxy carries right now.
func (p *stallProxy) stallExisting() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pair := range p.pairs {
		pair.stalled.Store(true)
	}
}

func (p *stallProxy) close() {
	_ = p.ln.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pair := range p.pairs {
		_ = pair.client.Close()
		_ = pair.upstream.Close()
	}
}

// A LISTEN connection that dies without a reset gets no error from the
// network, so the listener has to notice on its own: after a quiet spell it
// pings Postgres, and when the ping gets no answer it reconnects.
func TestChatRelay_ListenerReplacesSilentlyDeadConnection(t *testing.T) {
	cfg, err := pgx.ParseConfig(testDSN)
	if err != nil {
		t.Fatalf("parse test DSN: %v", err)
	}
	if strings.HasPrefix(cfg.Host, "/") || cfg.TLSConfig != nil {
		t.Skip("needs a plain TCP connection to the test database to put a proxy in front of it")
	}
	proxy := newStallProxy(t, net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))))
	proxied := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(cfg.User, cfg.Password),
		Host:     proxy.ln.Addr().String(),
		Path:     "/" + cfg.Database,
		RawQuery: "sslmode=disable",
	}

	alice, bob := createUser(t, "UTC"), createUser(t, "UTC")
	thread := chatThread(t, alice, bob)
	pushes := &pushRecorder{}

	// Instance A talks to Postgres directly. Instance B's listener goes
	// through the proxy and checks its connection after 300ms of quiet.
	_, srvA := startInstance(t, pushes)
	hubB, srvB := startInstanceOn(t, pushes, proxied.String(), func(h *handlers.ChatHub) {
		h.SetListenTimingForTest(300*time.Millisecond, 300*time.Millisecond)
	})
	aliceA := dialThread(t, srvA, thread, alice, "")
	bobB := dialThread(t, srvB, thread, bob, "")

	relayed := func(content string) {
		t.Helper()
		writeFrame(t, aliceA, map[string]any{"type": "message", "content": content})
		if f := readFrame(t, aliceA); f["content"] != content {
			t.Fatalf("local frame: %v", f)
		}
		if f := readFrame(t, bobB); f["type"] != "message" || f["content"] != content {
			t.Fatalf("relayed frame: %v", f)
		}
	}

	relayed("before the connection dies")

	// A healthy but quiet connection survives several health checks: no
	// reconnect, and a notification after them still arrives.
	time.Sleep(1200 * time.Millisecond)
	if n := proxy.accepted(); n != 1 || !hubB.Listening() {
		t.Fatalf("healthy quiet connection was replaced: %d connections, listening=%t", n, hubB.Listening())
	}
	relayed("after quiet health checks")

	// The path dies silently. The listener must open a new connection.
	proxy.stallExisting()
	deadline := time.Now().Add(15 * time.Second)
	for proxy.accepted() < 2 || !hubB.Listening() {
		if time.Now().After(deadline) {
			t.Fatalf("listener did not replace the dead connection: %d connections, listening=%t",
				proxy.accepted(), hubB.Listening())
		}
		time.Sleep(20 * time.Millisecond)
	}

	relayed("after the reconnect")
}
