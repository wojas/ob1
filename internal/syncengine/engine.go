// Package syncengine keeps a local mirror of an Obsidian Sync vault and changes
// the vault on behalf of callers.
//
// All traffic goes over one long-lived websocket. The goroutine that reads it
// applies every change to one state, in memory. A worker brings the mirror in
// line with that state, downloading over the same connection. Writes use that
// connection too, so that a write sees every change the server sent before it.
//
// Locks are taken in this order: writing, the token of the session, mirrorMu,
// mu. No network call is made with mirrorMu or mu held.
package syncengine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/wojas/ob1/internal/remotelist"
)

type Engine struct {
	cfg    Config
	logger *slog.Logger
	files  string // the directory of mirror
	mirror *mirror
	budget budget

	cancel   context.CancelFunc
	running  sync.WaitGroup
	stopping chan struct{} // closed when nothing can change the mirror any more
	notified chan struct{} // closed when the observer has seen everything

	writing  chan struct{} // holds a value during Put and Delete
	mirrorMu sync.Mutex    // held while mirror files change

	mu      sync.Mutex
	state   *state
	dirty   bool // the index file is out of date
	closing bool

	settling  []string // paths to pass to settle
	downloads []string // paths to download
	busy      bool     // the worker is handling a path
	// downloading is set while busy with a download.
	downloading bool
	failing     map[string]bool // paths with a problem that wait for a retry
	// pullFailures counts the downloads that failed since the last one that worked, and
	// pullRetryAt is when the next one may start; see maxPullFailures.
	pullFailures int
	pullRetryAt  time.Time

	mirrorErr      error // why the mirror takes no files at all; see pauseLocked
	mirrorFailures int
	mirrorRetryAt  time.Time
	blocked        map[string]bool // paths that wait for the mirror
	noRoom         int64           // smallest file that did not fit on the disk; 0 if all did

	storageErr      error // why no connection may be opened; see recordConnection
	storageFailures int
	saving          sync.Mutex // held while the index is saved
	saveErr         error      // why the index was not saved the last time

	// unclean says that the earlier run did not end with Close, or lost its index.
	// Files in the mirror that are not in the index can then be its own, so the
	// first scan waits until everything is up to date.
	unclean      bool
	foreign      []ForeignChange // the last ones
	foreignCount int
	lastScan     time.Time
	scanErr      string

	keys    Keys
	created []string // folders made by the current write; only used by the holder of writing

	overwrites     []Overwrite // the last ones
	overwriteCount int

	own     *ownWrite
	changes []Change // not yet passed to the observer

	// undecoded has the errors of entries whose path could not be read, by uid. No
	// one knows which file they are about, so the cursor stays before them until a
	// full listing has none.
	undecoded map[int64]string

	session     *session // nil unless connected and caught up
	connected   bool
	needFull    bool // the next connection asks for the full listing
	everSynced  bool
	listed      bool // the vault contents are known, now or from an earlier run
	complete    bool // the mirror has had everything at least once
	filled      bool // the same, and no file that was lost since then is still missing
	offline     bool // the last attempt to connect, or the last connection, failed
	refused     bool // the server did not accept the account token
	exhausted   bool
	waiting     string // why there is no connection attempt before nextAttempt
	lastErr     string
	firstErr    error // set if the first connection failed
	started     time.Time
	lastSync    time.Time
	lastFull    time.Time
	knownSince  time.Time // from when on deleted files are remembered; see Snapshot
	savedSync   time.Time // lastSync in the index file
	nextAttempt time.Time

	changed    chan struct{} // closed and replaced when waiters should look again
	workerWake chan struct{}
	notifyWake chan struct{}
	resync     chan struct{}
	scanNow    chan struct{}
	saveNow    chan struct{} // the index is worth saving before IndexInterval is over
}

// ErrStillRunning is returned by Close if something did not end in time, and can
// still change the files of the engine.
var ErrStillRunning = errors.New("sync engine did not stop in time")

// errResync ends a connection to get the full listing on a new one.
var errResync = errors.New("full listing needed")

func New(cfg Config) *Engine {
	cfg = cfg.withDefaults()
	return &Engine{
		cfg:        cfg,
		logger:     cfg.Logger,
		budget:     budget{max: cfg.MaxConnections, window: cfg.ConnectionWindow, file: filepath.Join(cfg.Dir, "connections.json"), retryMin: cfg.RetryMin, retryMax: cfg.RetryMax, slowMax: cfg.RetrySlowMax, pauseMax: cfg.RefusedRetryMax},
		needFull:   true,
		failing:    make(map[string]bool),
		blocked:    make(map[string]bool),
		undecoded:  make(map[int64]string),
		stopping:   make(chan struct{}),
		notified:   make(chan struct{}),
		writing:    make(chan struct{}, 1),
		changed:    make(chan struct{}),
		workerWake: make(chan struct{}, 1),
		notifyWake: make(chan struct{}, 1),
		resync:     make(chan struct{}, 1),
		scanNow:    make(chan struct{}, 1),
		saveNow:    make(chan struct{}, 1),
	}
}

// FilesDir returns the directory that holds the mirrored files under their own
// names. Call it after Start.
func (e *Engine) FilesDir() string {
	return e.files
}

// Start loads the mirror and starts to synchronize in the background. It does
// not wait for the network. Cancelling ctx ends everything at once; Close is the
// clean way to stop, and is needed in either case.
func (e *Engine) Start(ctx context.Context) error {
	if err := os.MkdirAll(e.cfg.Dir, dirPerm); err != nil {
		return err
	}
	index, err := e.readIndex()
	if err != nil {
		return err
	}
	place, lock, err := e.setLocation(index)
	if err != nil {
		return err
	}
	m, err := openMirror(e.cfg.Dir, place, e.cfg.ProbeNames)
	if err != nil {
		return errors.Join(err, lock.Unlock())
	}
	m.lock = lock
	m.writeError = e.cfg.writeError
	e.files = place.dir
	e.mirror = m
	e.started = time.Now()
	e.state = newState(m.rules)
	if err := e.loadKeys(); err != nil {
		_ = m.close()
		return err
	}
	if err := e.loadIndex(index); err != nil {
		_ = m.close()
		return err
	}
	if e.unclean {
		e.lockFolders()
	} else if e.scan() {
		e.needFull = true
	}
	if info, err := m.files.Load().Lstat("."); locksFolders && err == nil && info.Mode().Perm()&0o222 != 0 {
		e.logger.Warn("cannot make the folders of the mirror read-only, so agents get no error when they change files there", "path", e.files, "mode", info.Mode().Perm())
	}
	if e.budget.load(time.Now()) {
		if err := e.budget.save(e.budget.file); err != nil {
			e.logger.Warn("cannot save the connection history", "error", err)
		}
	}
	e.action("mirror_opened", "path", e.files, "folds_case", m.rules.FoldsCase, "folds_unicode", m.rules.FoldsUnicode)

	for path := range e.state.entries {
		e.settleLocked(path)
	}
	sort.Strings(e.settling)
	// From now on the index on disk must not say that the last run ended well.
	e.dirty = true
	if err := e.saveIndex(false); err != nil {
		e.logger.Warn("cannot save the index; trying again later", "error", err)
	}

	ctx, e.cancel = context.WithCancel(ctx)
	for _, loop := range []func(context.Context){e.connectLoop, e.workLoop, e.indexLoop, e.scanLoop} {
		e.running.Go(func() { loop(ctx) })
	}
	go e.notifyLoop()
	return nil
}

// Close stops the engine and writes the index. A write in progress gets
// CloseGrace to finish; everything else is cut off. It returns within a few
// times CloseGrace, whatever the network does.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closing || e.cancel == nil {
		e.mu.Unlock()
		return nil
	}
	e.closing = true
	e.wakeLocked()
	e.mu.Unlock()

	idle := e.waitForWrite(e.cfg.CloseGrace)
	e.cancel()
	if !idle {
		idle = e.waitForWrite(e.cfg.CloseGrace)
	}
	finished := make(chan struct{})
	go func() {
		e.running.Wait()
		close(e.stopping)
		<-e.notified
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(e.cfg.CloseGrace):
		idle = false
	}

	e.mu.Lock()
	e.dirty = true // for the time of the last sync
	e.mu.Unlock()
	err := e.saveIndex(idle && !e.unclean)
	if !idle {
		return errors.Join(err, ErrStillRunning)
	}
	return errors.Join(err, e.mirror.close())
}

func (e *Engine) waitForWrite(limit time.Duration) bool {
	select {
	case e.writing <- struct{}{}:
		return true
	case <-time.After(limit):
		return false
	}
}

// WaitSynced waits until every change the server has now is known and in the
// mirror, except for files that cannot be downloaded: those are retried later
// and do not hold it up. It fails if the very first connection fails.
func (e *Engine) WaitSynced(ctx context.Context) error {
	var asked *session
	for {
		e.mu.Lock()
		s, changed := e.session, e.changed
		idle := e.idleLocked()
		closing, firstErr := e.closing, e.firstErr
		e.mu.Unlock()

		switch {
		case closing:
			return errors.New("sync engine is closed")
		case firstErr != nil:
			return firstErr
		case s != nil && s != asked:
			if err := s.acquire(ctx); err == nil {
				if s.ping(ctx) == nil {
					asked = s
				}
				s.release()
			}
			if asked != s && !sleep(ctx, 10*time.Millisecond) {
				return ctx.Err()
			}
			continue
		case s != nil && idle:
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// idleLocked reports whether there is nothing to do for the mirror, except to
// retry what failed.
func (e *Engine) idleLocked() bool {
	return len(e.settling) == 0 && len(e.downloads) == 0 && !e.busy && e.own == nil
}

// connectLoop keeps one connection open.
func (e *Engine) connectLoop(ctx context.Context) {
	refusals := 0
	for ctx.Err() == nil {
		if !e.waitForTurn(ctx) {
			return
		}
		started := time.Now()
		accepted, err := e.connectOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if accepted {
			refusals = 0
		}

		var refused *refusedError
		planned := errors.Is(err, errResync) || errors.Is(err, errOvertaken)
		e.mu.Lock()
		delay, reason, stable := e.budget.delay(), e.budget.slowReason(), e.budget.Early == 0
		switch {
		case errors.As(err, &refused):
			refusals++
			delay, reason = retryDelay(refusals, e.cfg.RetryMax, e.cfg.RefusedRetryMax), "the server refused the last connection"
			if refused.busy {
				// The next run of the program has to know that too.
				delay, reason = max(delay, min(refused.after, e.cfg.RefusedRetryMax)), "the server asked to wait"
				e.budget.NotBefore = time.Now().Add(delay)
			}
		case planned && reason == "":
			delay = e.cfg.RetryMin
		}
		history := e.budget.snapshot()
		e.mu.Unlock()
		if refused != nil && refused.busy {
			if err := history.save(e.budget.file); err != nil {
				e.logger.Warn("cannot save how long the server asked to wait", "error", err)
			}
		}

		level := slog.LevelWarn
		if errors.Is(err, errResync) || stable {
			level = slog.LevelInfo
		}
		e.logger.Log(ctx, level, "sync connection ended", "error", err, "retry_in", delay, "duration", time.Since(started).Round(time.Millisecond))
		e.action("disconnected", "error", err.Error(), "refused", refused != nil, "retry_in", delay.String())

		e.mu.Lock()
		e.lastErr = err.Error()
		e.refused = refused != nil && refused.auth
		e.offline = !planned
		if !e.everSynced {
			e.firstErr = err
		}
		e.nextAttempt, e.waiting = time.Now().Add(delay), reason
		e.broadcastLocked()
		e.mu.Unlock()
		if !sleep(ctx, delay) {
			return
		}
	}
}

// waitForTurn returns when a connection may be opened, and has recorded that one is. It
// reports false if ctx ended first.
func (e *Engine) waitForTurn(ctx context.Context) bool {
	for {
		e.mu.Lock()
		now := time.Now()
		wait, reason, exhausted := e.budget.wait(now)
		e.exhausted = exhausted
		e.waiting = reason
		if wait <= 0 {
			e.nextAttempt = time.Time{}
			e.mu.Unlock()
			if e.recordConnection(now) {
				return true
			}
			e.mu.Lock()
			wait = time.Until(e.nextAttempt)
			e.mu.Unlock()
			if !sleep(ctx, wait) {
				return false
			}
			continue
		}
		e.nextAttempt = now.Add(wait)
		e.broadcastLocked()
		e.mu.Unlock()
		e.logger.Warn("waiting before connecting again, to spare the server", "reason", reason, "retry_in", wait.Round(time.Second))
		e.action("connection_delayed", "reason", reason, "budget_exhausted", exhausted, "retry_in", wait.String())
		if !sleep(ctx, wait) {
			return false
		}
	}
}

// recordConnection saves that a connection is about to be opened, and everything else
// that is not on the disk yet. If that is not possible, there must be no connection: the
// next run of the program would know neither of it nor of what it brought, and a program
// that is restarted over and over would then connect, and ask for the full listing, as
// often as it is started.
func (e *Engine) recordConnection(now time.Time) bool {
	err := e.saveIndex(false)
	if err == nil {
		e.mu.Lock()
		before := e.budget.take(now)
		history := e.budget.snapshot()
		e.mu.Unlock()
		if err = history.save(e.budget.file); err != nil {
			err = fmt.Errorf("write the connection history: %w", err)
			e.mu.Lock()
			e.budget.history = before
			e.mu.Unlock()
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if err == nil {
		if e.storageErr != nil {
			e.logger.Info("the state of ob1 can be saved again")
			e.action("storage_usable")
		}
		e.storageErr, e.storageFailures = nil, 0
		return true
	}
	e.storageErr = err
	e.storageFailures++
	delay := retryDelay(e.storageFailures, e.cfg.FileRetryMin, e.cfg.FileRetryMax)
	e.nextAttempt, e.waiting = time.Now().Add(delay), "ob1 cannot save its state"
	if !e.everSynced {
		e.firstErr = err
	}
	e.logger.Warn("cannot save the state of ob1; there is no connection until that works", "path", e.cfg.Dir, "error", err, "retry_in", delay)
	e.action("storage_error", "failures", e.storageFailures, "retry_in", delay.String(), "error", err.Error())
	e.broadcastLocked()
	return false
}

// connectionLasted is called when a connection has reached StableAfter.
func (e *Engine) connectionLasted() {
	e.mu.Lock()
	e.budget.Early = 0
	history := e.budget.snapshot()
	e.mu.Unlock()
	if err := history.save(e.budget.file); err != nil {
		e.logger.Warn("cannot save the connection history", "error", err)
	}
}

// connectOnce opens a connection and uses it until it ends. accepted says that the server
// did not refuse it.
func (e *Engine) connectOnce(ctx context.Context) (accepted bool, err error) {
	e.mu.Lock()
	full := e.needFull || !e.listedWithinLocked(e.cfg.FullSyncInterval)
	version := e.state.cursor
	if full {
		version = 0
	}
	select {
	case <-e.resync: // meant for the connection before
	default:
	}
	e.mu.Unlock()

	e.logger.Info("connecting to the sync server", "full_listing", full, "from_version", version)
	e.action("connect", "full", full, "from_version", version)
	opened := time.Now()
	s, err := connect(ctx, &e.cfg, e.logger, version, full)
	if err != nil {
		var refused *refusedError
		if errors.As(err, &refused) && refused.init && !full {
			// Maybe it is not the token, but the server does not know the cursor any more.
			e.mu.Lock()
			e.needFull, e.dirty = true, true
			e.mu.Unlock()
		}
		return false, err
	}
	if full {
		s.listing = make(map[string]remotelist.Push)
	}
	s.unreadable = make(map[int64]string)
	e.mu.Lock()
	e.connected = true
	e.offline = false
	e.refused = false
	e.mu.Unlock()
	reading := make(chan struct{})
	go func() {
		defer close(reading)
		s.run(e)
	}()
	defer func() {
		s.close(errors.New("done")) // unless it has ended already
		<-reading
		e.mu.Lock()
		e.connected = false
		e.session = nil
		e.broadcastLocked()
		e.mu.Unlock()
	}()

	keepalive := time.NewTimer(e.cfg.KeepaliveInterval)
	defer keepalive.Stop()
	for !isDone(s.ready) {
		select {
		case <-s.ready:
		case <-s.done:
			return true, s.cause()
		case <-keepalive.C:
			keepalive.Reset(s.keepAlive(ctx))
		}
	}
	e.mu.Lock()
	due := time.NewTimer(time.Until(e.lastFull.Add(e.cfg.FullSyncInterval)))
	e.mu.Unlock()
	defer due.Stop()
	lasted := time.NewTimer(time.Until(opened.Add(e.cfg.StableAfter)))
	defer lasted.Stop()
	for {
		select {
		case <-s.done:
			return true, s.cause()
		case <-keepalive.C:
			keepalive.Reset(s.keepAlive(ctx))
		case <-lasted.C:
			e.connectionLasted()
		case <-due.C:
			e.mu.Lock()
			e.resyncLocked("scheduled")
			e.mu.Unlock()
		case <-e.resync:
			if err := s.acquire(ctx); err != nil {
				return true, err
			}
			s.close(errResync)
			s.release()
		}
	}
}

// listedWithinLocked reports whether the last full listing is not older than age. One in
// the future, by a clock that was wrong, does not count.
func (e *Engine) listedWithinLocked(age time.Duration) bool {
	since := time.Since(e.lastFull)
	return since >= 0 && since < age
}

// resyncLocked asks for a comparison with the full listing on a new connection.
// Writes and downloads stop until that is done.
func (e *Engine) resyncLocked(reason string) {
	e.logger.Info("full listing requested", "reason", reason)
	e.action("full_listing_requested", "reason", reason)
	e.needFull, e.dirty = true, true
	e.session = nil
	select {
	case e.resync <- struct{}{}:
	default:
	}
	e.broadcastLocked()
}

// onPush, onReady and onPong are called by the reader of a session.
func (e *Engine) onPush(s *session, payload []byte) {
	push, err := s.codec.DecodePush(payload)
	e.mu.Lock()
	defer e.mu.Unlock()

	defer func() {
		if isDone(s.ready) {
			e.advanceLocked(push.Cursor)
			e.lastSync = time.Now()
		} else {
			s.replayed = max(s.replayed, push.Cursor)
		}
	}()

	if err != nil {
		e.logger.Warn("cannot decode a remote entry", "uid", push.UID, "path", push.Path, "error", err)
		e.action("undecodable_entry", "uid", push.UID, "path", push.Path, "error", err.Error())
		if push.Path == "" {
			s.unreadable[push.UID] = err.Error()
			if s.listing == nil {
				e.undecoded[push.UID] = err.Error()
			}
			return
		}
		// Without its hash, the file is downloaded to find out.
	}
	if push.Path == "" && push.Deleted && push.UID != 0 {
		// A delete that only names the uid.
		for _, ent := range e.state.entries {
			if ent.remote.uid == push.UID && !ent.remote.deleted {
				push.Path = ent.path
			}
		}
	}
	if push.Path == "" {
		return
	}
	if err := CheckPath(push.Path); err != nil {
		e.logger.Warn("skipping unsafe remote path", "path", push.Path, "error", err)
		e.action("skip_unsafe_remote_path", "path", push.Path, "error", err.Error())
		return
	}

	if s.listing != nil {
		if known, ok := s.listing[push.Path]; !ok || versionOf(push).uid >= versionOf(known).uid {
			s.listing[push.Path] = push
		}
		return
	}
	e.applyLocked(push)
}

func (e *Engine) onReady(s *session, version int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if isDone(s.ready) {
		e.advanceLocked(version)
		return nil
	}

	full := s.listing != nil
	cursor := max(version, s.replayed)
	if full {
		if len(s.listing) == 0 && len(s.unreadable) != 0 {
			return fmt.Errorf("none of the %d entries in the listing can be decoded", len(s.unreadable))
		}
		// An entry that cannot be read may be about any file that seems to be
		// missing, so such a listing proves no deletion.
		e.applyListingLocked(s.listing, len(s.unreadable) == 0)
		s.listing = nil
		e.undecoded = s.unreadable
		if len(e.undecoded) == 0 {
			e.state.cursor = cursor
		} else {
			e.state.cursor = min(e.state.cursor, cursor) // a server that was set back can be behind it
			e.logger.Warn("the listing has entries that cannot be decoded; keeping everything that seems to be missing", "count", len(e.undecoded))
			e.action("incomplete_listing", "undecodable", len(e.undecoded), "version", e.state.cursor)
		}
		e.lastFull = time.Now()
		e.knownSince = e.lastFull
		e.needFull = false
		e.listed = true
		e.saveSoonLocked() // so that a restart from now on does not ask for it again
	} else {
		if version > 0 && cursor < e.state.cursor {
			// The server was set back, or is another one. There can be changes that have a
			// lower uid than the cursor.
			e.resyncLocked("the server is behind the cursor")
			return errResync
		}
		e.advanceLocked(cursor)
	}
	e.dirty = true
	e.session = s
	e.everSynced = true
	e.firstErr = nil
	e.lastErr = ""
	e.lastSync = time.Now()
	e.logger.Info("caught up with the sync server", "full_listing", full, "version", e.state.cursor, "entries", len(e.state.entries))
	e.action("caught_up", "full", full, "version", e.state.cursor, "entries", len(e.state.entries), "to_check", len(e.settling))
	e.wakeLocked()
	e.broadcastLocked()
	return nil
}

func (e *Engine) onPong(s *session) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.session == s {
		e.lastSync = time.Now()
	}
}

func (e *Engine) advanceLocked(cursor int64) {
	if cursor > e.state.cursor && len(e.undecoded) == 0 {
		e.state.cursor = cursor
		e.dirty = true
	}
}

// applyLocked applies one change, unless something newer is known for the path.
func (e *Engine) applyLocked(push remotelist.Push) {
	v := versionOf(push)
	known := e.state.entries[push.Path]
	if known != nil && v.uid < known.remote.uid {
		e.action("ignore_old_event", "path", push.Path, "uid", v.uid, "known_uid", known.remote.uid)
		return
	}
	source := SourceSync
	if own := e.own; own != nil && own.path == push.Path {
		switch {
		case own.matches(v):
			own.echoed = true
			own.replaced = own.other
			source = SourceAPI
		case known == nil || !known.remote.sameContent(v):
			own.overtaken = true
			own.other = overwrittenBy(push, v)
		}
	}
	e.action("remote_change", "path", push.Path, "uid", v.uid, "deleted", v.deleted, "folder", v.folder, "source", string(source))
	e.setLocked(push.Path, v, source)
}

// applyListingLocked makes the state equal to a full listing. The listing was
// read on the only connection there is, so it is newer than anything known from
// before, even in the unexpected case that it has a lower uid. What is not in it
// was deleted, but only if the listing is complete.
func (e *Engine) applyListingLocked(listing map[string]remotelist.Push, complete bool) {
	paths := make([]string, 0, len(listing))
	for path, push := range listing {
		if !push.Deleted {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	listed := make(map[string]bool, len(paths))
	for _, path := range paths {
		listed[path] = true
		v := versionOf(listing[path])
		known := e.state.entries[path]
		if known != nil && !known.remote.deleted && v.uid < known.remote.uid {
			e.logger.Warn("the listing has an older version than known here", "path", path, "uid", v.uid, "known_uid", known.remote.uid)
		}
		if known == nil || known.remote != v {
			e.setLocked(path, v, SourceSync)
		}
	}
	if !complete {
		return
	}
	for path, ent := range e.state.entries {
		if listed[path] {
			continue
		}
		if !ent.remote.deleted {
			e.action("missing_in_listing", "path", path)
			e.setLocked(path, version{uid: ent.remote.uid, deleted: true}, SourceSync)
		}
		ent.expired = true
		e.settleLocked(path)
	}
}

func (e *Engine) setLocked(path string, v version, source Source) *entry {
	known := e.state.entries[path]
	missing := known != nil && known.remote.isFile() && known.copy.hash == ""
	ent, affected := e.state.set(path, v)
	ent.source = source
	if missing && !v.isFile() {
		// There is no copy whose removal would tell the observer.
		e.reportLocked(Change{Path: path, Deleted: true, Source: source})
	}
	for _, path := range affected {
		e.settleLocked(path)
	}
	e.dirty = true
	return ent
}

// saveSoonLocked has the index saved at once instead of after IndexInterval, if it changed.
func (e *Engine) saveSoonLocked() {
	select {
	case e.saveNow <- struct{}{}:
	default:
	}
}

func (e *Engine) indexLoop(ctx context.Context) {
	failures := 0
	for {
		timer := time.NewTimer(retryDelay(failures+1, e.cfg.IndexInterval, max(e.cfg.IndexInterval, e.cfg.FileRetryMin)))
		select {
		case <-timer.C:
		case <-e.saveNow:
		case <-ctx.Done():
			timer.Stop()
			return
		}
		timer.Stop()
		e.mu.Lock()
		if e.lastSync.Sub(e.savedSync) >= time.Hour {
			e.dirty = true
		}
		e.mu.Unlock()
		if err := e.saveIndex(false); err != nil {
			failures++
			e.logger.Warn("cannot save the index; trying again later", "error", err)
		} else {
			failures = 0
		}
	}
}

// notifyLoop passes changes to the observer until the engine has stopped.
func (e *Engine) notifyLoop() {
	defer close(e.notified)
	for stopping := false; !stopping; {
		select {
		case <-e.notifyWake:
		case <-e.stopping:
			stopping = true
		}
		e.mu.Lock()
		batch := e.changes
		e.changes = nil
		e.mu.Unlock()
		if len(batch) != 0 {
			e.cfg.Observer(batch)
		}
	}
}

func (e *Engine) reportLocked(change Change) {
	if e.cfg.Observer == nil {
		return
	}
	e.changes = append(e.changes, change)
	select {
	case e.notifyWake <- struct{}{}:
	default:
	}
}

func (e *Engine) broadcastLocked() {
	close(e.changed)
	e.changed = make(chan struct{})
}

func (e *Engine) wakeLocked() {
	select {
	case e.workerWake <- struct{}{}:
	default:
	}
}

func (e *Engine) action(name string, args ...any) {
	if e.cfg.Action != nil {
		e.cfg.Action(name, args...)
	}
}

func isDone(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// sleep reports false if ctx ended first.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func retryDelay(attempt int, minDelay time.Duration, maxDelay time.Duration) time.Duration {
	delay := minDelay
	for ; attempt > 1 && delay < maxDelay; attempt-- {
		delay *= 2
	}
	return max(minDelay, min(delay, maxDelay))
}
