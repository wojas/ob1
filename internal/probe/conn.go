package probe

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/wojas/ob1/internal/clientmeta"
	"github.com/wojas/ob1/internal/remotelist"
)

// conn is one websocket connection. A goroutine reads and records every frame as
// it arrives; the script looks at what was recorded.
type conn struct {
	p     *prober
	label string // A1, B1, A2, ...
	ws    *websocket.Conn

	writeMu sync.Mutex
	done    chan struct{} // closed when the reader has ended

	// Filled in while connecting.
	initReply *frame
	replay    []*frame // the push events before ready
	ready     *frame

	// Guarded by prober.mu.
	frames      []*frame
	cursor      int64 // highest cursor seen
	heard       time.Time
	closing     bool   // the probe closes the connection
	closed      string // why it ended, empty while it is open
	mayClose    bool   // the server closing it is a finding and does not end the run
	mayRefuse   bool   // so is an error reply
	silent      bool   // no keepalive pings
	awaiting    bool   // a request has no reply yet
	uploading   bool   // the last request was a push of a file
	downloading bool   // the last request was a pull
}

// frame is one received message, or a websocket control frame.
type frame struct {
	index   int // position on its connection
	binary  []byte
	control string
	message map[string]any
	shown   any // the message without secrets and with decrypted paths
	op      string
	push    *remotelist.Push // of a push event
	// unreadable is set if the path of the event cannot be decrypted.
	unreadable bool
	// none marks the place of a reply that did not come, because the server closed
	// the connection where it was allowed to.
	none bool
}

func (f *frame) isReply() bool {
	return f.binary == nil && f.control == "" && f.op != "push" && f.op != "ready" && f.op != "pong"
}

func (f *frame) isOK() bool {
	return f != nil && f.message["res"] == "ok" && !f.isError()
}

// isError reports whether a message says that something went wrong. An unknown
// shape is not an error.
func (f *frame) isError() bool {
	for _, name := range []string{"err", "error"} {
		switch value := f.message[name].(type) {
		case nil:
		case string:
			if value != "" {
				return true
			}
		case bool:
			if value {
				return true
			}
		default:
			return true
		}
	}
	return f.message["res"] == "err" || f.message["status"] == "err"
}

func (f *frame) number(name string) int64 {
	value, _ := f.message[name].(json.Number)
	n, _ := value.Int64()
	return n
}

// String describes the frame in a list of frames.
func (f *frame) String() string {
	switch {
	case f.binary != nil:
		return fmt.Sprintf("piece of %d bytes", len(f.binary))
	case f.control != "":
		return "websocket " + f.control
	case f.push != nil:
		var out strings.Builder
		fmt.Fprintf(&out, "push uid=%d %q", f.push.UID, f.push.Path)
		if shown, _ := f.shown.(map[string]any); shown["relatedpath_decrypted"] != nil {
			fmt.Fprintf(&out, " relatedpath=%q", shown["relatedpath_decrypted"])
		}
		if f.push.Folder {
			out.WriteString(" folder")
		}
		if f.push.Deleted {
			out.WriteString(" deleted")
		}
		return out.String()
	}
	body, _ := encodeJSON(f.shown)
	return string(body)
}

// connect opens a connection, authenticates and waits for the end of the replay.
// role is a letter; the label adds a number.
func (p *prober) connect(role string, version int64, initial bool) *conn {
	url, err := remotelist.WebsocketURL(p.opts.Vault.Host)
	if err != nil {
		p.stop(err)
	}

	p.mu.Lock()
	err = p.err
	switch {
	case err != nil:
	case !time.Now().Before(p.deadline):
		err = p.timeLimit()
	case p.totals.Connections >= p.limits.Connections:
		err = fmt.Errorf("limit reached: at most %d connections", p.limits.Connections)
	default:
		p.totals.Connections++
		p.roles[role]++
	}
	c := &conn{p: p, label: fmt.Sprintf("%s%d", role, p.roles[role]), done: make(chan struct{}), heard: time.Now()}
	p.mu.Unlock()
	if err != nil {
		p.stop(err)
	}

	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = p.pace.Reply
	ws, response, err := dialer.DialContext(p.ctx, url, http.Header{"User-Agent": {clientmeta.UserAgent()}})
	detail := url
	if response != nil {
		detail += ", HTTP status " + response.Status
	}
	if err != nil {
		detail += ", failed: " + err.Error()
	}
	p.mu.Lock()
	writeErr := p.transcript.write(transcriptLine{Conn: c.label, Event: "connect", Detail: detail})
	if err == nil {
		c.ws = ws
		p.conns = append(p.conns, c)
	}
	p.mu.Unlock()
	if err != nil {
		p.stop(fmt.Errorf("connect %s: %s", c.label, detail))
	}
	ws.SetPingHandler(func(data string) error {
		c.receiveControl("ping")
		_ = ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
		return nil
	})
	ws.SetPongHandler(func(string) error {
		c.receiveControl("pong")
		return nil
	})
	go c.read()
	if writeErr != nil {
		p.stop(writeErr)
	}

	c.initReply = c.reply(c.request(p.codec.Init(p.opts.Token, version, initial)), "init")
	c.ready = c.await(0, "the end of the listing", func(f *frame) bool { return f.op == "ready" })
	for _, f := range c.since(0)[:c.ready.index] {
		if f.push != nil {
			c.replay = append(c.replay, f)
		}
	}
	go c.keepalive()
	return c
}

func (c *conn) read() {
	defer close(c.done)
	for {
		kind, data, err := c.ws.ReadMessage()
		if err != nil {
			c.ended(err)
			return
		}
		c.receive(kind, data)
	}
}

func (c *conn) receive(kind int, data []byte) {
	p := c.p
	f := &frame{}
	if kind == websocket.BinaryMessage {
		f.binary = append([]byte{}, data...)
	} else {
		value, _ := decodeJSON(data)
		f.message, _ = value.(map[string]any)
		f.shown = p.transcript.readable(data)
		f.op, _ = f.message["op"].(string)
	}
	if f.op == "push" {
		push, err := p.codec.DecodePush(data)
		if err != nil && push.Path == "" {
			f.unreadable = true
			push.Path = fmt.Sprintf("(unreadable path, uid %d)", push.UID)
		}
		f.push = &push
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.totals.MessagesReceived++
	p.totals.BytesReceived += int64(len(f.binary))
	c.heard = time.Now()
	c.addLocked(f)
	var err error
	if f.binary != nil {
		err = p.transcript.binary(c.label, "received", data)
	} else {
		err = p.transcript.text(c.label, "received", data)
	}
	if err != nil {
		p.failLocked(err)
	}

	switch {
	case f.push != nil:
		c.cursor = max(c.cursor, f.push.Cursor)
		p.highest = max(p.highest, f.push.UID)
		if known := p.state[f.push.Path]; known == nil || f.push.UID >= known.UID {
			p.state[f.push.Path] = f.push
		}
		if f.push.Deleted {
			delete(p.remains, f.push.Path)
		}
	case f.op == "ready":
		c.cursor = max(c.cursor, f.number("version"))
		p.highest = max(p.highest, f.number("version"))
	case f.binary != nil && !c.downloading, f.isReply() && !c.awaiting:
		p.unexpected = append(p.unexpected, c.label+": "+f.String())
	}
	if f.isReply() {
		c.awaiting = false
		if f.isError() && !c.mayRefuse {
			p.failLocked(fmt.Errorf("unexpected error reply on %s: %s", c.label, f))
		}
	}
}

func (c *conn) receiveControl(control string) {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	c.addLocked(&frame{control: control})
	if err := c.p.transcript.write(transcriptLine{Conn: c.label, Dir: "received", Control: control}); err != nil {
		c.p.failLocked(err)
	}
}

func (c *conn) addLocked(f *frame) {
	f.index = len(c.frames)
	c.frames = append(c.frames, f)
	c.p.wakeLocked()
}

// ended records why the reader stopped.
func (c *conn) ended(err error) {
	p := c.p
	p.mu.Lock()
	defer p.mu.Unlock()
	line := transcriptLine{Conn: c.label, Event: "close", Detail: "by the server: " + err.Error()}
	if c.closing {
		line.Detail = "by the probe"
	}
	c.closed = p.transcript.hide(line.Detail)
	if err := p.transcript.write(line); err != nil {
		p.failLocked(err)
	}
	if !c.closing && !c.mayClose {
		p.failLocked(fmt.Errorf("connection %s was closed %s", c.label, line.Detail))
	}
	p.wakeLocked()
	_ = c.ws.Close()
}

// close ends the connection the way the engine does.
func (c *conn) close() {
	c.p.mu.Lock()
	c.closing = true
	c.p.mu.Unlock()
	message := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
	_ = c.ws.WriteControl(websocket.CloseMessage, message, time.Now().Add(200*time.Millisecond))
	_ = c.ws.Close()
	<-c.done
}

func (c *conn) isClosed() (string, bool) {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	return c.closed, c.closed != ""
}

func (c *conn) set(change func(*conn)) {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	change(c)
}

// keepalive pings a quiet connection, with the same timing as the engine.
func (c *conn) keepalive() {
	ticker := time.NewTicker(c.p.pace.Keepalive)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
		}
		c.p.mu.Lock()
		due := !c.silent && !c.closing && c.p.err == nil && time.Since(c.heard) >= c.p.pace.Keepalive/2
		mark := len(c.frames)
		c.p.mu.Unlock()
		if !due {
			continue
		}
		if c.send(websocket.TextMessage, []byte(`{"op":"ping"}`)) != nil {
			return
		}
		time.AfterFunc(c.p.pace.Reply, func() {
			c.p.mu.Lock()
			defer c.p.mu.Unlock()
			if c.closing || c.closed != "" || findFrame(c.frames[mark:], isPong) != nil {
				return
			}
			c.p.failLocked(fmt.Errorf("no answer to a keepalive ping on %s within %s", c.label, c.p.pace.Reply))
		})
	}
}

func isPong(f *frame) bool { return f.op == "pong" }

// send sends one frame. An error ends the run, unless the server may have closed
// the connection.
func (c *conn) send(kind int, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.p.admit(c, kind, data); err != nil {
		c.p.fail(err)
		return err
	}
	err := c.ws.SetWriteDeadline(time.Now().Add(c.p.pace.Reply))
	if err == nil {
		err = c.ws.WriteMessage(kind, data)
	}
	if err != nil {
		c.p.mu.Lock()
		defer c.p.mu.Unlock()
		if !c.mayClose && !c.closing {
			c.p.failLocked(fmt.Errorf("send on %s: %w", c.label, err))
		}
	}
	return err
}

// request sends a message and returns the position from which to look for the reply.
func (c *conn) request(message any) int {
	body, err := json.Marshal(message)
	if err != nil {
		c.p.stop(err)
	}
	mark := c.mark()
	_ = c.send(websocket.TextMessage, body)
	c.p.check()
	return mark
}

func (c *conn) mark() int {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	return len(c.frames)
}

func (c *conn) since(mark int) []*frame {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	return append([]*frame{}, c.frames[mark:]...)
}

// reply waits for the reply to a request. Where the server may close the
// connection, and does so without a reply, it returns a frame that says so.
func (c *conn) reply(mark int, what string) *frame {
	if f := c.maybe(mark, c.p.pace.Reply, (*frame).isReply); f != nil {
		return f
	}
	c.p.mu.Lock()
	reason, allowed, at := c.closed, c.mayClose, len(c.frames)
	c.p.mu.Unlock()
	if reason != "" && allowed {
		return &frame{index: at, none: true, shown: "no reply, the connection was closed " + reason}
	}
	return c.await(mark, "a reply to "+what, (*frame).isReply)
}

// refused reports whether the server did not do what a request asked for.
func (f *frame) refused() bool { return f.none || f.isError() }

// await waits for a frame that has to come. If it does not, the run ends.
func (c *conn) await(mark int, what string, match func(*frame) bool) *frame {
	f := c.maybe(mark, c.p.pace.Reply, match)
	if f == nil {
		if reason, closed := c.isClosed(); closed {
			c.p.stop(fmt.Errorf("no %s on %s: closed %s", strings.TrimPrefix(what, "a "), c.label, reason))
		}
		c.p.stop(fmt.Errorf("%s did not arrive on %s within %s", what, c.label, c.p.pace.Reply))
	}
	return f
}

// maybe waits for a frame that may not come. It returns nil after the timeout, or
// when the connection was closed.
func (c *conn) maybe(mark int, timeout time.Duration, match func(*frame) bool) *frame {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		c.p.mu.Lock()
		err, changed, closed := c.p.err, c.p.changed, c.closed != ""
		f := findFrame(c.frames[mark:], match)
		c.p.mu.Unlock()
		switch {
		case err != nil:
			c.p.stop(err)
		case f != nil || closed:
			return f
		}
		select {
		case <-changed:
		case <-timer.C:
			return nil
		}
	}
}

func findFrame(frames []*frame, match func(*frame) bool) *frame {
	for _, f := range frames {
		if match(f) {
			return f
		}
	}
	return nil
}

// event waits for the push event of a path, which may not come.
func (c *conn) event(mark int, path string, deleted bool) *frame {
	return c.maybe(mark, c.p.pace.Settle, func(f *frame) bool {
		return f.push != nil && f.push.Path == path && f.push.Deleted == deleted
	})
}

// version is one revision of a file.
type version struct {
	path         string
	body         []byte
	ctime, mtime int64
}

type uploaded struct {
	metadata *frame
	pieces   []*frame // the replies to the pieces that were sent
	total    int      // pieces announced
}

// final is the reply that ends the upload.
func (u uploaded) final() *frame {
	if len(u.pieces) != 0 {
		return u.pieces[len(u.pieces)-1]
	}
	return u.metadata
}

// upload sends a file as the engine does, but goes on after a reply in any shape.
// It sends at most limit pieces. relatedPath is the old path of a rename.
func (c *conn) upload(v version, relatedPath string, limit int) uploaded {
	p := c.p
	encrypted, err := p.codec.EncryptBody(v.body)
	if err != nil {
		p.stop(err)
	}
	var req remotelist.PushRequest
	if relatedPath != "" {
		req, err = p.codec.RenamePush(relatedPath, v.path, hashOf(v.body), len(encrypted), v.ctime, v.mtime)
	} else {
		req, err = p.codec.FilePush(v.path, hashOf(v.body), len(encrypted), v.ctime, v.mtime)
	}
	if err != nil {
		p.stop(err)
	}
	result := uploaded{metadata: c.reply(c.request(req), "push"), total: *req.Pieces}
	if result.metadata.isOK() {
		return result // the server does not need the body
	}
	for start := 0; start < len(encrypted) && len(result.pieces) < limit; start += remotelist.PieceSize {
		mark := c.mark()
		_ = c.send(websocket.BinaryMessage, encrypted[start:min(start+remotelist.PieceSize, len(encrypted))])
		p.check()
		result.pieces = append(result.pieces, c.reply(mark, "an upload piece"))
	}
	return result
}

const allPieces = 1 << 20

func (c *conn) createFolder(path string) *frame {
	req, err := c.p.codec.FolderPush(path)
	if err != nil {
		c.p.stop(err)
	}
	return c.reply(c.request(req), "push")
}

// remove deletes a file as the engine does, or a folder as the official client
// does; ob1 itself never deletes a folder.
func (c *conn) remove(path string, folder bool, ctime int64, mtime int64) *frame {
	req, err := c.p.codec.DeletePush(path, ctime, mtime)
	if folder {
		req, err = c.p.codec.FolderPush(path)
		req.Deleted = true
	}
	if err != nil {
		c.p.stop(err)
	}
	reply := c.reply(c.request(req), "push")
	if reply.isOK() {
		c.p.mu.Lock()
		delete(c.p.remains, path)
		c.p.mu.Unlock()
	}
	return reply
}

func (c *conn) history(path string) *frame {
	c.p.mu.Lock()
	last := c.p.highest + 1
	c.p.mu.Unlock()
	req, err := c.p.codec.History(path, last)
	if err != nil {
		c.p.stop(err)
	}
	return c.reply(c.request(req), "history")
}

// piece waits for the next piece of a download.
func (c *conn) piece(mark int) *frame {
	return c.await(mark, "a piece of a download", func(f *frame) bool { return f.binary != nil })
}

type downloaded struct {
	reply    *frame
	received int
	body     []byte
	err      error // the pieces cannot be decrypted
}

func (c *conn) pull(uid int64) downloaded {
	mark := c.request(c.p.codec.Pull(uid))
	return c.finishPull(mark, c.reply(mark, "pull"))
}

// finishPull waits for all pieces that the reply to a pull announces.
func (c *conn) finishPull(mark int, reply *frame) downloaded {
	result := downloaded{reply: reply}
	if reply.refused() || reply.message["deleted"] == true {
		return result
	}
	var encrypted []byte
	for range reply.number("pieces") {
		piece := c.piece(mark)
		mark = piece.index + 1
		encrypted = append(encrypted, piece.binary...)
	}
	result.received = len(encrypted)
	if len(encrypted) == 0 {
		return result
	}
	result.body, result.err = c.p.codec.DecryptBody(encrypted)
	return result
}

// ping finds out whether the connection still works.
func (c *conn) ping() (outcome string, err error) {
	mark := c.request(map[string]string{"op": "ping"})
	if c.maybe(mark, c.p.pace.Reply, isPong) != nil {
		return "pong", nil
	}
	if reason, closed := c.isClosed(); closed {
		return "closed " + reason, nil
	}
	return "nothing", errors.New("no answer to a ping on " + c.label + " within " + c.p.pace.Reply.String())
}
