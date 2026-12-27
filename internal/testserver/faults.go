package testserver

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// ErrorReplies holds one example of each error reply shape known from the
// protocol notes, and combinations that must not pass for a success, for use as
// Fault.Reply. All of them mean "boom".
var ErrorReplies = []string{
	`{"res":"err","msg":"boom"}`,
	`{"status":"err","msg":"boom"}`,
	`{"err":"boom"}`,
	`{"error":"boom"}`,
	`{"res":"ok","err":"boom"}`,
	`{"res":"ok","error":"boom"}`,
	`{"res":"ok","error":{"text":"boom"}}`,
	`{"res":"ok","status":"err","msg":"boom"}`,
}

// WrongUploadReplies holds replies to the parts of an upload of three pieces that
// must make it fail, because they are not the one that belongs there. Chunk is as in
// Event; 0 stands for the metadata.
var WrongUploadReplies = []struct {
	Chunk int
	Reply string
}{
	{0, `{}`},
	{0, `{"op":"next"}`},
	{0, `{"op":"ok"}`},
	{0, `{"res":"later"}`},
	{0, `{"res":"next","err":"boom"}`},
	{0, `{"res":"ok","err":"boom"}`},
	{1, `{"op":"ok"}`},
	{1, `{"res":"ok"}`},
	{1, `{"res":"next"}`},
	{1, `{"op":"next","err":"boom"}`},
	{2, `{"op":"ok"}`},
	{3, `{"op":"next"}`},
	{3, `{"res":"ok"}`},
	{3, `{"res":"ok","err":"boom"}`},
	{3, `{"op":"ok","err":"boom"}`},
	{3, `{"op":"ok","status":"err","msg":"boom"}`},
}

// Event describes a request that is about to be handled.
type Event struct {
	// Conn numbers the websocket connections in the order the server accepted
	// them, starting at 1. See Server.Connections.
	Conn int
	// Op is one of:
	//   init    the init request was valid, nothing has been sent yet
	//   replay  init was accepted, the replay and ready follow
	//   ping
	//   pull    a download request
	//   history
	//   push    an upload announcement, folder create, rename or delete
	//   chunk   a binary piece of an upload; the last one commits the upload
	Op string
	// Path is the vault path for pull, history, push and chunk.
	Path string
	// Deleted is set for a push that deletes Path.
	Deleted bool
	// Size is what a push gives as the size of the encrypted body.
	Size int64
	// Chunk counts the pieces of one upload, starting at 1.
	Chunk int
	// Initial is set for an init and replay that ask for the full listing.
	Initial bool
}

// Fault says what should go wrong. The zero value means nothing does. Before
// and Delay combine with every other field. Of Drop, Silent and Reply only the
// first one set is used, and the request then has no effect on the vault.
type Fault struct {
	// Before runs first, with no server lock held. It may change the vault,
	// for example to put a remote edit between two connections of a client.
	Before func()
	// Delay postpones handling of the request.
	Delay time.Duration
	// Drop closes the connection without a websocket close message.
	Drop bool
	// Silent keeps the connection open but never sends anything on it again,
	// including live events.
	Silent bool
	// Reply is a raw text frame sent instead of the normal reply. An upload
	// ends there. After init the connection is closed too, otherwise it stays
	// usable.
	Reply string
	// Repeat sends Reply again and again, this long apart, until the connection
	// is closed. Nothing else is handled on it.
	Repeat time.Duration
	// LoseReply handles the request, so an upload is committed, but closes the
	// connection instead of replying.
	LoseReply bool
	// Corrupt makes a pull send other contents of the same size.
	Corrupt bool
	// MidPull runs between the first and second piece of a pull; the body is
	// split if it has only one. A vault change made here arrives as a push
	// frame between the pieces. It does nothing for an empty file.
	MidPull func()
}

// Hook decides per request whether something goes wrong. It is called from
// several goroutines at once, with no server lock held.
type Hook func(Event) Fault

// SetHook installs hook for all requests that follow; nil removes it.
func (s *Server) SetHook(hook Hook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook = hook
}

// SetEcho controls whether a connection receives live events for its own
// changes. The default is true. The echo is sent before the final reply to the
// request, which is the order the official client is written for.
func (s *Server) SetEcho(echo bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noEcho = !echo
}

// SetDevice sets the name of the device that makes the changes that follow through the
// methods of the server.
func (s *Server) SetDevice(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.other = name
}

// SetGarbled makes every push event for a path unreadable, or readable again: its
// path cannot be decrypted.
func (s *Server) SetGarbled(filePath string, garbled bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.garbled[normalizePath(filePath)] = garbled
}

// SetRenameNeedsBody makes the server ask for the body of a file that is pushed
// with a relatedpath, instead of taking that of the related path.
func (s *Server) SetRenameNeedsBody(needed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fullRename = needed
}

// RelatedPath returns the relatedpath of the newest revision of a path.
func (s *Server) RelatedPath(filePath string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current := s.latest[normalizePath(filePath)]; current != nil {
		return current.RelatedPath
	}
	return ""
}

// Traffic counts what clients have sent, whatever a hook made of it.
type Traffic struct {
	Attempts     int // requests for a websocket, also those that SetRefusal refused
	FullListings int // valid init requests with initial set
	Resumes      int // the others
	Pings        int
	Pulls        int
	Pushes       int // upload announcements, folder creates, renames and deletes
	Chunks       int // pieces of uploads
}

// Traffic returns the numbers since the server was started.
func (s *Server) Traffic() Traffic {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.traffic
}

func (s *Server) countLocked(ev Event) {
	switch ev.Op {
	case "init":
		if ev.Initial {
			s.traffic.FullListings++
		} else {
			s.traffic.Resumes++
		}
	case "ping":
		s.traffic.Pings++
	case "pull":
		s.traffic.Pulls++
	case "push":
		s.traffic.Pushes++
	case "chunk":
		s.traffic.Chunks++
	}
}

// SetRefusal makes the server answer the requests for a websocket that follow with an HTTP
// status, and with a Retry-After header unless that is empty. Status 0 accepts them again.
func (s *Server) SetRefusal(status int, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusal, s.retryAfter = status, retryAfter
}

// Connections returns how many websocket connections were accepted so far, and
// how many are subscribed to live events now.
func (s *Server) Connections() (accepted int, live int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, subscribed := range s.clients {
		if subscribed {
			live++
		}
	}
	return s.accepted, live
}

// DropConnections closes all open connections without a close message.
func (s *Server) DropConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.clients {
		_ = c.conn.Close()
	}
}

// Version returns the current sync cursor, which is the newest uid.
func (s *Server) Version() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastUID
}

// runHook applies the hook to ev and reports whether the request must still be
// handled.
func (s *Server) runHook(c *client, ev Event) (Fault, bool) {
	s.mu.Lock()
	s.countLocked(ev)
	hook := s.hook
	s.mu.Unlock()
	if hook == nil {
		return Fault{}, true
	}

	fault := hook(ev)
	if fault.Before != nil {
		fault.Before()
	}
	if fault.Delay > 0 {
		time.Sleep(fault.Delay)
	}
	switch {
	case fault.Drop:
		_ = c.conn.Close()
		return fault, false
	case fault.Silent:
		c.mute()
		return fault, false
	case fault.Reply != "":
		reply := frame{websocket.TextMessage, []byte(fault.Reply)}
		for c.send(reply) == nil && fault.Repeat > 0 {
			time.Sleep(fault.Repeat)
		}
		return fault, false
	case fault.LoseReply:
		c.mute()
	}
	return fault, true
}

func (s *Server) pathOfUID(uid int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.entriesByID[uid]; ok {
		return current.Path
	}
	return ""
}

func (s *Server) unregister(c *client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.clients, c)
}

// client is one websocket connection. Its lock orders replies and live events.
// A holder of Server.mu may take it, never the other way round.
type client struct {
	conn   *websocket.Conn
	number int
	device string

	mu    sync.Mutex
	muted bool
}

type frame struct {
	messageType int
	body        []byte
}

// send writes frames back to back, with nothing in between.
func (c *client) send(frames ...frame) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.muted {
		return nil
	}
	for _, f := range frames {
		if err := c.conn.WriteMessage(f.messageType, f.body); err != nil {
			return err
		}
	}
	return nil
}

func (c *client) sendJSON(payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return c.send(frame{websocket.TextMessage, body})
}

func (c *client) mute() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.muted = true
}

func (c *client) isMuted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.muted
}
