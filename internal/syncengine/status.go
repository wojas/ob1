package syncengine

import (
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"time"
)

// maxProblems limits the paths listed per kind of problem in a Status.
const maxProblems = 20

// State says in one word how far the mirror can be trusted.
type State string

const (
	// StateLive: every change up to now is known and in the mirror, except for
	// files that cannot be downloaded.
	StateLive State = "live"
	// StateSyncing: connecting, catching up, or downloading files.
	StateSyncing State = "syncing"
	// StateOffline: there is no connection, but there was one not long ago.
	StateOffline State = "offline"
	// StateStale: the last sync is longer ago than Config.StaleAfter.
	StateStale State = "stale"
	// StateMirrorError: something cannot be stored here. Either there is a connection, but
	// the mirror takes no files, so it misses every change since that began. Or ob1 cannot
	// save its own state, and opens no connection until it can.
	StateMirrorError State = "mirror_error"
	// StateAuthRejected: the server does not accept the account token. Only a new
	// token helps.
	StateAuthRejected State = "auth_rejected"
)

// Status is a snapshot of the engine, meant for people and monitoring.
type Status struct {
	State     State
	Connected bool // a connection is open and authenticated
	CaughtUp  bool // every change up to now is known; writes are possible

	Cursor int64
	// LastSync is when the server last confirmed that nothing is missing.
	LastSync time.Time
	// LastFullSync is when the state was last compared with the full listing.
	LastFullSync time.Time
	StaleAfter   time.Duration // see Config
	// InitialSync is set until everything has been downloaded once.
	InitialSync bool
	// Filled says that the mirror has every file, except for what Pending, Unavailable
	// and Collisions list. It is false during the initial sync, and after a start with
	// files missing until those are back.
	Filled bool
	// Undecodable are entries from the server whose path cannot be read. What they
	// change is not in the mirror.
	Undecodable Undecodable

	Files       int
	Folders     int
	Pending     Problems // the current version is still being downloaded
	Unavailable Problems // the current version cannot be mirrored; retried later
	Collisions  Problems // the local name is taken; only reachable through Read

	// Foreign are changes of the mirror that something else made. The count is of
	// all time, the list has the last ones, oldest first. See also RecentForeign.
	ForeignCount int
	ForeignDay   int
	Foreign      []ForeignChange
	RejectedDir  string    // where the files of those changes are kept
	LastScan     time.Time // when the mirror was last checked for them
	ScanError    string    // why that was not possible, or not completely

	// Overwrites are versions of other devices that writes have replaced, see
	// Overwritten. The count is of all time, the list has the last ones, oldest first.
	OverwriteCount int
	Overwrites     []Overwrite

	// MirrorError says why the mirror takes no files at all, or why the state of ob1 cannot
	// be saved. Nothing is downloaded, or no connection is opened, until a local test
	// succeeds, the next one at MirrorRetryAt.
	MirrorError   string
	MirrorRetryAt time.Time
	// StorageError says why the state of ob1 cannot be saved. A connection that is open stays,
	// but the next one has to wait until that works.
	StorageError string

	// AuthRejected is set while the server refuses the connection, most likely
	// because of the account token.
	AuthRejected bool
	// LastError says why there is no connection, or why the last one ended.
	LastError   string
	Connections ConnectionStatus
}

// Undecodable counts entries and has the uids of the first ones.
type Undecodable struct {
	Count int
	UIDs  []int64
	Error string // of the first one
}

// Problems counts entries and lists the first ones by path.
type Problems struct {
	Count int
	List  []Problem
}

type Problem struct {
	Path    string
	Error   string
	RetryAt time.Time
}

// ConnectionStatus describes the use of the connection budget.
type ConnectionStatus struct {
	Used   int // connections opened within Window
	Max    int
	Window time.Duration
	// NextAttempt is set while waiting to connect.
	NextAttempt time.Time
	// Exhausted says that the wait is because of the budget.
	Exhausted bool
	// Reason says why the wait is longer than after a connection that just broke.
	Reason string
	// Early counts the connections since the last one that reached Config.StableAfter.
	Early int
}

// State returns the state and the time of the last sync, which is zero if there
// never was one.
func (e *Engine) State() (State, time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stateLocked(), e.lastSync
}

func (e *Engine) stateLocked() State {
	since := e.lastSync
	if since.IsZero() {
		since = e.started
	}
	switch {
	case e.storageErr != nil:
		return StateMirrorError
	case e.refused:
		return StateAuthRejected
	case e.session != nil && e.mirrorErr != nil:
		return StateMirrorError
	case e.session != nil && e.complete && len(e.downloads) == 0 && !e.downloading:
		return StateLive
	case e.session != nil:
		return StateSyncing
	case time.Since(since) > e.cfg.StaleAfter:
		return StateStale
	case e.offline:
		return StateOffline
	}
	return StateSyncing
}

func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	status := Status{
		State:          e.stateLocked(),
		InitialSync:    !e.complete,
		Filled:         e.filled,
		Connected:      e.connected,
		CaughtUp:       e.session != nil,
		LastSync:       e.lastSync,
		LastFullSync:   e.lastFull,
		StaleAfter:     e.cfg.StaleAfter,
		AuthRejected:   e.refused,
		LastError:      e.lastErr,
		ForeignCount:   e.foreignCount,
		ForeignDay:     e.recentForeignLocked(),
		Foreign:        slices.Clone(e.foreign[max(len(e.foreign)-maxForeign, 0):]),
		OverwriteCount: e.overwriteCount,
		Overwrites:     slices.Clone(e.overwrites),
		RejectedDir:    filepath.Join(e.cfg.Dir, rejectedDirName),
		LastScan:       e.lastScan,
		ScanError:      e.scanErr,
		Connections: ConnectionStatus{
			Used:        e.budget.used(now),
			Max:         e.budget.max,
			Window:      e.budget.window,
			NextAttempt: e.nextAttempt,
			Exhausted:   e.exhausted,
			Reason:      e.waiting,
			Early:       e.budget.Early,
		},
	}
	if e.mirrorErr != nil {
		status.MirrorError, status.MirrorRetryAt = e.mirrorErr.Error(), e.mirrorRetryAt
	}
	if e.saveErr != nil {
		status.StorageError = e.saveErr.Error()
	}
	if e.storageErr != nil {
		status.StorageError = e.storageErr.Error()
		status.MirrorError, status.MirrorRetryAt = "cannot save the state of ob1: "+e.storageErr.Error(), e.nextAttempt
	}
	status.Undecodable.Count = len(e.undecoded)
	if uids := slices.Sorted(maps.Keys(e.undecoded)); len(uids) != 0 {
		status.Undecodable.Error = e.undecoded[uids[0]]
		status.Undecodable.UIDs = uids[:min(len(uids), maxProblems)]
	}
	if e.state == nil {
		return status
	}
	status.Cursor = e.state.cursor
	for _, ent := range e.state.entries {
		problem := Problem{Path: ent.path, Error: ent.problem, RetryAt: ent.retryAt}
		switch {
		case ent.problem != "":
			status.Unavailable.List = append(status.Unavailable.List, problem)
		case ent.outdated():
			status.Pending.List = append(status.Pending.List, problem)
		}
		switch {
		case ent.remote.folder && !ent.remote.deleted:
			status.Folders++
		case ent.remote.isFile():
			status.Files++
			if e.state.collides(ent) {
				status.Collisions.List = append(status.Collisions.List, Problem{Path: ent.path, Error: "another file has this name on the local filesystem"})
			}
		}
	}
	for _, problems := range []*Problems{&status.Pending, &status.Unavailable, &status.Collisions} {
		problems.Count = len(problems.List)
		sort.Slice(problems.List, func(i, j int) bool { return problems.List[i].Path < problems.List[j].Path })
		if problems.Count > maxProblems {
			problems.List = append([]Problem(nil), problems.List[:maxProblems]...)
		}
	}
	return status
}
