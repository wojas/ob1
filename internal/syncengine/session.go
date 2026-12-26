package syncengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/wojas/ob1/internal/clientmeta"
	"github.com/wojas/ob1/internal/logutil"
	"github.com/wojas/ob1/internal/remotelist"
)

// defaultFileMax is what the official client assumes when the server does not
// send perFileMax.
const defaultFileMax = 199 * 1024 * 1024

// session is one websocket connection. A single goroutine reads every frame.
//
// The protocol has no request ids, so a reply can only be matched by its
// position. Whoever holds the token has the connection to itself until its
// request is answered. A late, missing or unexpected reply ends the connection;
// replies are never matched up again after a mix-up.
type session struct {
	ws     *websocket.Conn
	codec  remotelist.Codec
	logger *slog.Logger
	cfg    *Config

	// fileMax limits the encrypted size of an upload.
	fileMax int64

	token chan struct{} // holds a value while the connection is in use
	ready chan struct{} // closed when the replay after connecting is complete
	done  chan struct{} // closed when the connection has ended

	mu    sync.Mutex
	err   error // why it ended
	cur   *request
	pongs []chan struct{} // one per ping without an answer, closed in order by the pongs

	writeMu sync.Mutex // held while a message is sent
	sent    time.Time  // when the last one was, with mu held

	// The replay after connecting. Only used by the reader, with Engine.mu held.
	listing    map[string]remotelist.Push // full listing by path; nil for a resume
	unreadable map[int64]string           // errors of entries that cannot be decoded, by uid
	replayed   int64                      // highest cursor seen
}

// request is an exchange in progress. The reader passes it every frame that is
// not an event.
type request struct {
	frames chan frame
	over   chan struct{}
}

type frame struct {
	binary bool
	data   []byte
}

// handler receives the events of a connection, in order, on the reader's
// goroutine. An event has been handled completely before the next frame is read.
type handler interface {
	onPush(s *session, payload []byte)
	onReady(s *session, version int64) error
	onPong(s *session)
}

// lostError says that the connection ended. The outcome of a request that was
// in progress is unknown.
type lostError struct {
	err     error
	timeout bool
}

func (e *lostError) Error() string { return e.err.Error() }
func (e *lostError) Unwrap() error { return e.err }

// refusedError says that the server did not accept the connection, most likely
// because of the token.
type refusedError struct {
	text string
	// auth is false for a refusal that a new token would not change, such as a
	// limit on connections.
	auth bool
	// busy says that the server only asked to come back later, after at least that time.
	busy  bool
	after time.Duration
	// init is set for an error reply to init, which can also be about the cursor.
	init bool
}

func (e *refusedError) Error() string { return "server refused the connection: " + e.text }

var (
	errDeletedRemotely = errors.New("server says that the file was deleted")
	errOvertaken       = errors.New("another device changed the file during the upload")
)

// connect opens a connection and authenticates. ctx also ends the connection.
func connect(ctx context.Context, cfg *Config, logger *slog.Logger, version int64, initial bool) (*session, error) {
	codec, err := remotelist.NewCodec(cfg.Vault)
	if err != nil {
		return nil, err
	}
	url, err := remotelist.WebsocketURL(cfg.Vault.Host)
	if err != nil {
		return nil, err
	}

	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = cfg.RequestTimeout
	logger.Debug("websocket connect", "url", url)
	ws, resp, err := dialer.DialContext(ctx, url, http.Header{"User-Agent": {clientmeta.UserAgent()}})
	if err != nil {
		if resp != nil {
			auth := resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden
			busy := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable
			if resp.StatusCode >= 400 && resp.StatusCode < 500 || busy {
				return nil, &refusedError{text: resp.Status, auth: auth, busy: busy, after: retryAfter(resp.Header, time.Now())}
			}
		}
		return nil, fmt.Errorf("connect websocket: %w", err)
	}

	s := &session{
		ws:      ws,
		codec:   codec,
		logger:  logger,
		cfg:     cfg,
		fileMax: defaultFileMax,
		token:   make(chan struct{}, 1),
		ready:   make(chan struct{}),
		done:    make(chan struct{}),
		sent:    time.Now(),
	}
	stop := context.AfterFunc(ctx, func() { s.close(ctx.Err()) })
	go func() {
		<-s.done
		stop()
	}()
	if err := s.init(version, initial); err != nil {
		s.fail(err)
		return nil, s.cause()
	}
	return s, nil
}

// retryAfter returns the wait that a Retry-After header asks for, or 0. The header has
// seconds or a date.
func retryAfter(header http.Header, now time.Time) time.Duration {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if seconds, err := strconv.ParseUint(value, 10, 31); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

// init runs before the reader starts, so it reads the reply itself.
func (s *session) init(version int64, initial bool) error {
	if err := s.sendText(s.codec.Init(s.cfg.Token, version, initial)); err != nil {
		return err
	}
	deadline := time.Now().Add(s.cfg.RequestTimeout) // a pong is not a reply
	for {
		data, binary, err := s.read(time.Until(deadline))
		if err != nil {
			return err
		}
		if binary {
			return errors.New("unexpected binary reply to init")
		}
		var reply struct {
			Op         string `json:"op"`
			PerFileMax *int64 `json:"perFileMax"`
		}
		if err := json.Unmarshal(data, &reply); err != nil {
			return fmt.Errorf("decode init reply: %w", err)
		}
		if reply.Op == "pong" {
			continue
		}
		if err := s.codec.CheckInitReply(s.cfg.Token, data); err != nil {
			var refused *remotelist.RefusedError
			if errors.As(err, &refused) {
				// The official client takes every error here for a failed login.
				return &refusedError{text: refused.Text, auth: true, init: true}
			}
			return err
		}
		if reply.PerFileMax != nil && *reply.PerFileMax > 0 {
			s.fileMax = *reply.PerFileMax
		}
		return nil
	}
}

// run reads frames until the connection ends.
func (s *session) run(h handler) {
	// Until ready, only the replay itself counts as progress, and even that has a
	// limit. Otherwise a server that just sends pongs could hold everything up.
	started := time.Now()
	progress := started
	for {
		timeout := s.cfg.IdleTimeout
		replaying := !isDone(s.ready)
		if replaying {
			timeout = min(time.Until(progress.Add(s.cfg.RequestTimeout)), time.Until(started.Add(s.cfg.ReplayTimeout)))
		}
		data, binary, err := s.read(timeout)
		if err != nil {
			if replaying && errors.Is(err, os.ErrDeadlineExceeded) {
				err = &lostError{err: fmt.Errorf("the server did not finish the list of changes in time: %w", err), timeout: true}
			}
			s.fail(err)
			return
		}
		if binary {
			if !s.deliver(frame{binary: true, data: data}) {
				s.fail(errors.New("server sent a binary frame that no download asked for"))
				return
			}
			continue
		}

		var msg struct {
			Op      string `json:"op"`
			Version int64  `json:"version"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			s.fail(fmt.Errorf("decode message: %w", err))
			return
		}
		switch msg.Op {
		case "push":
			h.onPush(s, data)
			progress = time.Now()
		case "ready":
			if err := h.onReady(s, msg.Version); err != nil {
				s.fail(err)
				return
			}
			select {
			case <-s.ready:
			default:
				close(s.ready)
			}
		case "pong":
			h.onPong(s)
			s.mu.Lock()
			if len(s.pongs) != 0 {
				close(s.pongs[0])
				s.pongs = s.pongs[1:]
			}
			s.mu.Unlock()
		default:
			if s.deliver(frame{data: data}) {
				continue
			}
			if msg.Op != "" && !remotelist.IsReplyOp(msg.Op) {
				s.logger.Warn("ignoring unknown event from the server", "op", msg.Op)
				continue
			}
			text := remotelist.ErrorText(data)
			if text == "" {
				text = "a reply that no request asked for"
			}
			s.fail(fmt.Errorf("server sent: %s", text))
			return
		}
	}
}

// deliver passes a frame to the request in progress and reports false if there
// is none, or if it ends without taking the frame.
func (s *session) deliver(f frame) bool {
	s.mu.Lock()
	r := s.cur
	s.mu.Unlock()
	if r == nil {
		return false
	}
	select {
	case r.frames <- f:
		return true
	case <-s.done:
		return true
	case <-r.over:
		return false
	}
}

func (s *session) read(timeout time.Duration) (data []byte, binary bool, err error) {
	if err := s.ws.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, false, err
	}
	kind, data, err := s.ws.ReadMessage()
	if err != nil {
		return nil, false, fmt.Errorf("read websocket message: %w", err)
	}
	binary = kind == websocket.BinaryMessage
	if !binary && s.debug() {
		s.logger.Debug("websocket recv", "payload", logutil.RedactJSON(data))
	}
	return data, binary, nil
}

// acquire takes the connection for one or more requests; release gives it back.
func (s *session) acquire(ctx context.Context) error {
	select {
	case <-s.done:
		return s.cause()
	default:
	}
	select {
	case s.token <- struct{}{}:
		return nil
	case <-s.done:
		return s.cause()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *session) tryAcquire() bool {
	select {
	case s.token <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *session) release() {
	<-s.token
}

// ping returns once the server has answered. The server answers in order, so
// every event it sent before is then handled. If ctx ends first, the connection
// stays usable: the pong that is still to come does not count for a later ping.
func (s *session) ping(ctx context.Context) error {
	s.writeMu.Lock()
	pong, err := s.pingLocked()
	s.writeMu.Unlock()
	if err != nil {
		return err
	}
	timer := time.NewTimer(s.cfg.PingTimeout)
	defer timer.Stop()
	select {
	case <-pong:
		return nil
	case <-s.done:
		return s.cause()
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return s.timedOut("ping", s.cfg.PingTimeout)
	}
}

// pingLocked sends a ping. The result is closed by its pong. The caller holds writeMu,
// so that the pings are in pongs in the order in which they are sent.
func (s *session) pingLocked() (<-chan struct{}, error) {
	pong := make(chan struct{})
	s.mu.Lock()
	s.pongs = append(s.pongs, pong)
	s.mu.Unlock()
	return pong, s.sendTextLocked(map[string]string{"op": "ping"})
}

// keepAlive sends a ping if nothing was sent for KeepaliveInterval, and returns when
// to call it again. The server only looks at what it receives, so a connection on which
// it sends one change after the other, or a long download, needs that too. While the
// connection is in use, or still replaying, nothing waits for the pong: what is going on
// has deadlines of its own.
func (s *session) keepAlive(ctx context.Context) time.Duration {
	interval := s.cfg.KeepaliveInterval
	if s.unsentFor() >= interval {
		if isDone(s.ready) && s.tryAcquire() {
			_ = s.ping(ctx)
			s.release()
		} else if s.writeMu.TryLock() {
			_, _ = s.pingLocked()
			s.writeMu.Unlock()
		}
	}
	return max(interval-s.unsentFor(), interval/10)
}

// pull downloads the encrypted body of a revision. Unless the error is a
// lostError, the connection stays usable.
func (s *session) pull(uid int64) ([]byte, error) {
	r := s.begin()
	defer s.end(r)
	if err := s.sendText(s.codec.Pull(uid)); err != nil {
		return nil, err
	}
	data, err := s.reply(r, "pull", s.cfg.RequestTimeout)
	if err != nil {
		return nil, err
	}
	header, err := remotelist.DecodePullReply(data)
	if err != nil {
		return nil, s.unlessRefused(err)
	}
	if header.Deleted {
		return nil, errDeletedRemotely
	}
	if header.Size < 0 || header.Pieces < 0 {
		return nil, s.failNow(fmt.Errorf("server announced a body of %d bytes in %d pieces", header.Size, header.Pieces))
	}

	var body []byte
	received := int64(0)
	for range header.Pieces {
		f, err := s.receive(r, "a piece of a download", s.cfg.TransferTimeout)
		if err != nil {
			return nil, err
		}
		if !f.binary {
			if text := remotelist.ErrorText(f.data); text != "" {
				return nil, &remotelist.RefusedError{Text: text}
			}
			return nil, s.failNow(fmt.Errorf("unexpected text frame during a download: %.200s", f.data))
		}
		received += int64(len(f.data))
		if received <= header.Size {
			body = append(body, f.data...)
		}
	}
	if received != header.Size {
		return nil, fmt.Errorf("received %d bytes, server announced %d", received, header.Size)
	}
	return body, nil
}

// push sends one change and returns nil only when the server confirmed it. A
// RefusedError or errOvertaken means that nothing was stored, a lostError that
// the outcome is unknown. overtaken is asked before each piece, because the last
// piece is what makes the server store the file.
func (s *session) push(req remotelist.PushRequest, body []byte, overtaken func() bool) error {
	r := s.begin()
	defer s.end(r)
	if err := s.sendText(req); err != nil {
		return err
	}
	data, err := s.reply(r, "push", s.cfg.RequestTimeout)
	if err != nil {
		return err
	}
	done, err := remotelist.CheckPushReply(data)
	if err != nil {
		return s.unlessRefused(err)
	}
	if done {
		return nil
	}
	if len(body) == 0 {
		return s.failNow(fmt.Errorf("unexpected reply to a push without a body: %.200s", data))
	}

	for start := 0; start < len(body); start += remotelist.PieceSize {
		if overtaken() {
			// There is no request to cancel an upload.
			s.close(errOvertaken)
			return errOvertaken
		}
		end := min(start+remotelist.PieceSize, len(body))
		if err := s.send(websocket.BinaryMessage, body[start:end], s.cfg.TransferTimeout); err != nil {
			return err
		}
		data, err := s.reply(r, "a piece of an upload", s.cfg.TransferTimeout)
		if err != nil {
			return err
		}
		if err := remotelist.CheckPieceReply(data, end == len(body)); err != nil {
			return s.unlessRefused(err)
		}
	}
	return nil
}

func (s *session) begin() *request {
	r := &request{frames: make(chan frame), over: make(chan struct{})}
	s.mu.Lock()
	s.cur = r
	s.mu.Unlock()
	return r
}

func (s *session) end(r *request) {
	s.mu.Lock()
	s.cur = nil
	s.mu.Unlock()
	close(r.over)
}

// reply waits for a text frame.
func (s *session) reply(r *request, what string, timeout time.Duration) ([]byte, error) {
	f, err := s.receive(r, what, timeout)
	if err != nil {
		return nil, err
	}
	if f.binary {
		return nil, s.failNow(fmt.Errorf("unexpected binary reply to %s", what))
	}
	return f.data, nil
}

func (s *session) receive(r *request, what string, timeout time.Duration) (frame, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case f := <-r.frames:
		return f, nil
	case <-s.done:
		return frame{}, s.cause()
	case <-timer.C:
		return frame{}, s.timedOut(what, timeout)
	}
}

func (s *session) sendText(message any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.sendTextLocked(message)
}

func (s *session) sendTextLocked(message any) error {
	body, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("encode websocket message: %w", err)
	}
	if s.debug() {
		s.logger.Debug("websocket send", "payload", logutil.RedactJSON(body))
	}
	return s.sendLocked(websocket.TextMessage, body, s.cfg.RequestTimeout)
}

func (s *session) send(kind int, body []byte, timeout time.Duration) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.sendLocked(kind, body, timeout)
}

func (s *session) sendLocked(kind int, body []byte, timeout time.Duration) error {
	err := s.ws.SetWriteDeadline(time.Now().Add(timeout))
	if err == nil {
		err = s.ws.WriteMessage(kind, body)
	}
	if err != nil {
		return s.failNow(fmt.Errorf("send websocket message: %w", err))
	}
	s.mu.Lock()
	s.sent = time.Now()
	s.mu.Unlock()
	return nil
}

// unlessRefused ends the connection for a reply that cannot be understood. An
// error reply is an answer like any other.
func (s *session) unlessRefused(err error) error {
	var refused *remotelist.RefusedError
	if errors.As(err, &refused) {
		return err
	}
	return s.failNow(err)
}

func (s *session) timedOut(what string, timeout time.Duration) error {
	return s.failNow(&lostError{err: fmt.Errorf("no answer to %s within %s", what, timeout), timeout: true})
}

func (s *session) failNow(err error) error {
	s.fail(err)
	return s.cause()
}

// fail ends the connection. Only the first reason is kept.
func (s *session) fail(err error) {
	s.mu.Lock()
	if s.err == nil {
		var lost *lostError
		var refused *refusedError
		if !errors.As(err, &lost) && !errors.As(err, &refused) {
			var netErr net.Error
			err = &lostError{err: err, timeout: errors.As(err, &netErr) && netErr.Timeout()}
		}
		s.err = err
		close(s.done)
	}
	s.mu.Unlock()
	_ = s.ws.Close()
}

// close ends the connection with a close message, for when nothing is wrong
// with it.
func (s *session) close(reason error) {
	select {
	case <-s.done:
	default:
		message := websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")
		_ = s.ws.WriteControl(websocket.CloseMessage, message, time.Now().Add(200*time.Millisecond))
	}
	s.fail(reason)
}

func (s *session) cause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *session) unsentFor() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Since(s.sent)
}

func (s *session) debug() bool {
	return s.logger.Enabled(context.Background(), slog.LevelDebug)
}
