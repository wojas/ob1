package testserver

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/wojas/ob1/internal/vaultcrypto"
)

func TestReplayResumesFromCursorWithTombstones(t *testing.T) {
	s := newServer(t, Options{InitialFiles: map[string][]byte{"a.md": []byte("a1"), "b.md": []byte("b1"), "c.md": []byte("c1")}})
	cursor := s.Version()

	must(t, s.SetFileBody("a.md", []byte("a2")))
	must(t, s.DeleteFile("b.md"))
	must(t, s.RenameFile("c.md", "d.md"))

	c := dial(t, s, cursor, false)
	c.want(c.replay, "a.md", "-b.md", "d.md", "-c.md")
	c = dial(t, s, s.Version(), false)
	c.want(c.replay)
	// A new client gets the current files only.
	c = dial(t, s, 0, true)
	c.want(c.replay, "a.md", "d.md")
	if c.version != s.Version() {
		t.Fatalf("ready version=%d want %d", c.version, s.Version())
	}
}

func TestEveryRevisionHasItsOwnUID(t *testing.T) {
	s := newServer(t, Options{InitialFiles: map[string][]byte{"a.md": []byte("one")}})
	c := dial(t, s, 0, true)
	first := c.uids["a.md"]

	must(t, s.SetFileBody("a.md", []byte("two")))
	c.want([]string{c.event()}, "a.md")
	second := c.uids["a.md"]
	if second <= first || second != s.Version() {
		t.Fatalf("uid went from %d to %d, cursor is %d", first, second, s.Version())
	}
	if got := c.pull(second); got != "two" {
		t.Fatalf("pull new uid: %q", got)
	}

	must(t, s.DeleteFile("a.md"))
	c.want([]string{c.event()}, "-a.md")
	c.sendJSON(map[string]any{"op": "pull", "uid": c.uids["a.md"]})
	if got := c.readRaw(); got != `{"deleted":true}` {
		t.Fatalf("pull of a tombstone: %s", got)
	}
}

func TestHistoryHasTheRevisionsOfThePath(t *testing.T) {
	s := newServer(t, Options{InitialFiles: map[string][]byte{"a.md": []byte("one"), "b.md": []byte("b")}})
	must(t, s.SetFileBody("a.md", []byte("three")))
	must(t, s.RenameFile("a.md", "c.md"))
	c := dial(t, s, 0, true)
	for path, want := range map[string][]string{"a.md": {"null null", "33 null", "31 null"}, "c.md": {"33 a.md"}, "none.md": {}} {
		c.sendJSON(map[string]any{"op": "history", "path": c.encode(path), "last": 1000})
		var reply struct {
			Items []map[string]any
			More  *bool
		}
		must(t, json.Unmarshal([]byte(c.readRaw()), &reply))
		got := []string{}
		for _, item := range reply.Items {
			size, related := "null", "null"
			if item["size"] != nil {
				size = fmt.Sprint(item["size"])
			}
			if item["relatedpath"] == c.encode("a.md") {
				related = "a.md"
			}
			got = append(got, size+" "+related)
			if fields := slices.Sorted(maps.Keys(item)); !slices.Equal(fields, []string{"deleted", "device", "folder", "path", "relatedpath", "size", "ts", "uid"}) {
				t.Errorf("fields %v", fields)
			}
			if item["ts"] == 0.0 || item["path"] != c.encode(path) || item["deleted"] != (size == "null") {
				t.Errorf("item %v", item)
			}
		}
		if !slices.Equal(got, want) || reply.More == nil || *reply.More {
			t.Fatalf("history of %s has %q, want %q; more=%v", path, got, want, reply.More)
		}
	}
}

func TestChangesReachOtherConnectionsAndSender(t *testing.T) {
	s := newServer(t, Options{})
	sender, other := dial(t, s, 0, true), dial(t, s, 0, true)

	// The echo comes before the final acknowledgement.
	sender.upload("dir/a.md", "body", 1)
	sender.want([]string{sender.event(), sender.event()}, "dir", "dir/a.md")
	sender.wantRaw(`{"op":"ok"}`)
	other.want([]string{other.event(), other.event()}, "dir", "dir/a.md")

	s.SetEcho(false)
	sender.sendJSON(map[string]any{"op": "push", "path": sender.encode("dir/a.md"), "deleted": true})
	sender.wantRaw(`{"res":"ok"}`)
	other.want([]string{other.event()}, "-dir/a.md")
}

func TestUploadReplies(t *testing.T) {
	s := newServer(t, Options{InitialFiles: map[string][]byte{"old.md": []byte("old")}})
	c := dial(t, s, 0, true)
	c.upload("big.md", "three pieces", 3) // checks the replies up to the last piece
	c.want([]string{c.event()}, "big.md")
	c.wantRaw(`{"op":"ok"}`)

	c.sendJSON(map[string]any{"op": "push", "path": c.encode("empty.md"), "hash": c.encode(vaultcrypto.PlaintextHash(nil)), "size": 0, "pieces": 0})
	c.want([]string{c.event()}, "empty.md")
	c.wantRaw(`{"res":"ok"}`)

	// A rename needs no body and leaves the old path alone.
	c.sendJSON(map[string]any{"op": "push", "path": c.encode("new.md"), "relatedpath": c.encode("old.md"), "size": 31, "pieces": 1})
	c.want([]string{c.event()}, "new.md")
	c.wantRaw(`{"res":"ok"}`)
	if body, ok := s.FileBody("old.md"); !ok || string(body) != "old" {
		t.Fatalf("old path after the rename: %q, %v", body, ok)
	}
}

func TestPullOfAnUnknownUID(t *testing.T) {
	c := dial(t, newServer(t, Options{}), 0, true)
	c.sendJSON(map[string]any{"op": "pull", "uid": 1_000_000})
	c.wantRaw(`{"deleted":true}`)
	c.sendJSON(map[string]any{"op": "ping"})
	c.wantRaw(`{"op":"pong"}`)
}

func TestIdleClose(t *testing.T) {
	const idle = 300 * time.Millisecond
	c := dial(t, newServer(t, Options{IdleClose: idle}), 0, true)
	started := time.Now()
	for time.Since(started) < 2*idle {
		c.sendJSON(map[string]any{"op": "ping"})
		c.wantRaw(`{"op":"pong"}`)
		time.Sleep(idle / 10)
	}
	// Websocket pings do not count.
	go func() {
		for c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)) == nil {
			time.Sleep(idle / 10)
		}
	}()
	if _, _, err := c.conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNoStatusReceived) {
		t.Fatalf("idle connection: %v", err)
	}
}

func TestPingAndPerFileMax(t *testing.T) {
	s := newServer(t, Options{PerFileMax: 40})
	c := dial(t, s, 0, true)
	if c.perFileMax != 40 {
		t.Fatalf("perFileMax=%d want 40", c.perFileMax)
	}
	c.sendJSON(map[string]any{"op": "ping"})
	c.wantRaw(`{"op":"pong"}`)

	c.sendJSON(map[string]any{"op": "push", "path": c.encode("big.md"), "size": 41, "pieces": 1})
	c.wantRaw(`{"err":"Bad request (size)"}`)
	if _, ok := s.FileBody("big.md"); ok {
		t.Fatal("file over perFileMax was stored")
	}
	c.upload("small.md", "x", 1)
	c.event()
	c.wantRaw(`{"op":"ok"}`)
}

func TestErrorReplies(t *testing.T) {
	s := newServer(t, Options{InitialFiles: map[string][]byte{"a.md": []byte("old")}})
	c := dial(t, s, 0, true)
	for _, reply := range ErrorReplies {
		s.SetHook(on("pull", Fault{Reply: reply}))
		c.sendJSON(map[string]any{"op": "pull", "uid": c.uids["a.md"]})
		c.wantRaw(reply)

		s.SetHook(on("chunk", Fault{Reply: reply}))
		c.upload("a.md", "new", 1)
		c.wantRaw(reply)
		if body, _ := s.FileBody("a.md"); string(body) != "old" {
			t.Fatalf("rejected chunk changed the file to %q", body)
		}
	}
}

func TestMidPullChangeArrivesBetweenPieces(t *testing.T) {
	s := newServer(t, Options{InitialFiles: map[string][]byte{"a.md": []byte("body")}})
	c := dial(t, s, 0, true)
	s.SetHook(on("pull", Fault{MidPull: func() { must(t, s.SetFileBody("b.md", []byte("b"))) }}))

	c.sendJSON(map[string]any{"op": "pull", "uid": c.uids["a.md"]})
	if got := c.readRaw(); !strings.Contains(got, `"pieces":2`) {
		t.Fatalf("pull header %s", got)
	}
	if kind, _ := c.read(); kind != websocket.BinaryMessage {
		t.Fatalf("first piece has type %d", kind)
	}
	c.want([]string{c.event()}, "b.md")
	if kind, _ := c.read(); kind != websocket.BinaryMessage {
		t.Fatalf("second piece has type %d", kind)
	}
}

func TestConnectionFaults(t *testing.T) {
	s := newServer(t, Options{InitialFiles: map[string][]byte{"a.md": []byte("a")}})

	c := dial(t, s, 0, true)
	s.SetHook(on("ping", Fault{Drop: true}))
	c.sendJSON(map[string]any{"op": "ping"})
	c.wantClosed()

	// A lost reply still commits.
	c = dial(t, s, 0, true)
	s.SetHook(on("chunk", Fault{LoseReply: true}))
	c.upload("a.md", "committed", 1)
	c.wantClosed()
	if body, _ := s.FileBody("a.md"); string(body) != "committed" {
		t.Fatalf("body after lost reply %q", body)
	}

	c = dial(t, s, 0, true)
	s.SetHook(on("ping", Fault{Delay: 50 * time.Millisecond}))
	started := time.Now()
	c.sendJSON(map[string]any{"op": "ping"})
	c.wantRaw(`{"op":"pong"}`)
	if elapsed := time.Since(started); elapsed < 50*time.Millisecond {
		t.Fatalf("delayed reply after %s", elapsed)
	}

	// A silent connection receives neither replies nor live events.
	s.SetHook(on("ping", Fault{Silent: true}))
	c.sendJSON(map[string]any{"op": "ping"})
	time.Sleep(20 * time.Millisecond)
	must(t, s.SetFileBody("a.md", []byte("unseen")))
	must(t, c.conn.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	if _, body, err := c.conn.ReadMessage(); err == nil {
		t.Fatalf("silent connection sent %s", body)
	}
}

func TestChangeBetweenTwoConnections(t *testing.T) {
	s := newServer(t, Options{InitialFiles: map[string][]byte{"a.md": []byte("a1")}})
	s.SetHook(func(ev Event) Fault {
		if ev.Op == "init" && ev.Conn == 2 {
			return Fault{Before: func() { must(t, s.SetFileBody("a.md", []byte("a2"))) }}
		}
		return Fault{}
	})
	first := dial(t, s, 0, true)
	if got := first.pull(first.uids["a.md"]); got != "a1" {
		t.Fatalf("first connection sees %q", got)
	}
	second := dial(t, s, first.version, false)
	second.want(second.replay, "a.md")
	if accepted, live := s.Connections(); accepted != 2 || live != 2 {
		t.Fatalf("connections accepted=%d live=%d", accepted, live)
	}
}

func on(op string, fault Fault) Hook {
	return func(ev Event) Fault {
		if ev.Op == op {
			return fault
		}
		return Fault{}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newServer(t *testing.T, opts Options) *Server {
	t.Helper()
	s, err := New(opts)
	must(t, err)
	t.Cleanup(s.Close)
	return s
}

// testClient speaks the raw protocol. Events are written as "path", or "-path" for a
// tombstone.
type testClient struct {
	t          *testing.T
	s          *Server
	conn       *websocket.Conn
	perFileMax int64
	replay     []string
	version    int64
	uids       map[string]int64
}

func dial(t *testing.T, s *Server, version int64, initial bool) *testClient {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(s.vault.Host, nil)
	must(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	must(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	c := &testClient{t: t, s: s, conn: conn, uids: map[string]int64{}}
	c.sendJSON(map[string]any{
		"op": "init", "token": s.token, "id": s.vault.ID, "keyhash": s.keyHash,
		"version": version, "initial": initial, "encryption_version": s.vault.EncryptionVersion,
	})
	var reply struct {
		Res        string
		PerFileMax int64
	}
	must(t, json.Unmarshal([]byte(c.readRaw()), &reply))
	if reply.Res != "ok" {
		t.Fatalf("init refused: %+v", reply)
	}
	c.perFileMax = reply.PerFileMax
	for {
		event := c.event()
		if event == "ready" {
			return c
		}
		c.replay = append(c.replay, event)
	}
}

func (c *testClient) sendJSON(payload any) {
	c.t.Helper()
	must(c.t, c.conn.WriteJSON(payload))
}

func (c *testClient) read() (int, []byte) {
	c.t.Helper()
	kind, body, err := c.conn.ReadMessage()
	must(c.t, err)
	return kind, body
}

func (c *testClient) readRaw() string {
	c.t.Helper()
	kind, body := c.read()
	if kind != websocket.TextMessage {
		c.t.Fatalf("expected a text frame, got type %d", kind)
	}
	return string(body)
}

func (c *testClient) wantRaw(want string) {
	c.t.Helper()
	if got := c.readRaw(); got != want {
		c.t.Fatalf("got frame %s want %s", got, want)
	}
}

func (c *testClient) wantClosed() {
	c.t.Helper()
	if _, body, err := c.conn.ReadMessage(); err == nil {
		c.t.Fatalf("connection still open, got %s", body)
	}
}

func (c *testClient) want(got []string, want ...string) {
	c.t.Helper()
	if !slices.Equal(got, want) {
		c.t.Fatalf("got events %q want %q", got, want)
	}
}

func (c *testClient) encode(value string) string {
	c.t.Helper()
	encoded, err := vaultcrypto.EncodeMetadata(c.s.rawKey, c.s.vault.Salt, c.s.vault.EncryptionVersion, value)
	must(c.t, err)
	return encoded
}

func (c *testClient) event() string {
	c.t.Helper()
	raw := c.readRaw()
	var msg struct {
		pushEnvelope
		Version int64
	}
	must(c.t, json.Unmarshal([]byte(raw), &msg))
	if msg.Op == "ready" {
		c.version = msg.Version
		return "ready"
	}
	if msg.Op != "push" {
		c.t.Fatalf("expected an event, got %s", raw)
	}
	decode := func(value string) string {
		decoded, err := vaultcrypto.DecodeMetadata(c.s.rawKey, c.s.vault.Salt, c.s.vault.EncryptionVersion, value)
		must(c.t, err)
		return decoded
	}
	if strings.Contains(raw, "relatedpath") {
		c.t.Fatalf("an event has a relatedpath, which the real server does not send: %s", raw)
	}
	name := decode(msg.Path)
	c.uids[name] = msg.UID
	switch {
	case msg.Deleted:
		return "-" + name
	default:
		return name
	}
}

func (c *testClient) pull(uid int64) string {
	c.t.Helper()
	c.sendJSON(map[string]any{"op": "pull", "uid": uid})
	var header struct{ Size, Pieces int }
	must(c.t, json.Unmarshal([]byte(c.readRaw()), &header))
	var encrypted []byte
	for range header.Pieces {
		_, piece := c.read()
		encrypted = append(encrypted, piece...)
	}
	if len(encrypted) != header.Size {
		c.t.Fatalf("pull size %d want %d", len(encrypted), header.Size)
	}
	body, err := vaultcrypto.DecodeFileBody(c.s.rawKey, c.s.vault.EncryptionVersion, encrypted)
	must(c.t, err)
	return string(body)
}

// upload announces a file and sends all its pieces, but reads only the replies
// up to the last piece.
func (c *testClient) upload(path string, body string, pieces int) {
	c.t.Helper()
	encrypted, err := vaultcrypto.EncodeFileBody(c.s.rawKey, c.s.vault.EncryptionVersion, []byte(body))
	must(c.t, err)
	c.sendJSON(map[string]any{
		"op": "push", "path": c.encode(path), "hash": c.encode(vaultcrypto.PlaintextHash([]byte(body))),
		"size": len(encrypted), "pieces": pieces,
	})
	c.wantRaw(`{"res":"next"}`)
	size := (len(encrypted) + pieces - 1) / pieces
	for i := range pieces {
		if i > 0 {
			c.wantRaw(`{"op":"next"}`)
		}
		piece := encrypted[i*size : min((i+1)*size, len(encrypted))]
		must(c.t, c.conn.WriteMessage(websocket.BinaryMessage, piece))
	}
}
