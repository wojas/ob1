package syncengine

import (
	"sort"
	"time"
)

// maxProblems limits the paths listed per kind of problem in a Status.
const maxProblems = 20

// Status is a snapshot of the engine, meant for people and monitoring.
type Status struct {
	Connected bool // a connection is open and authenticated
	CaughtUp  bool // every change up to now is known; writes are possible

	Cursor int64
	// LastSync is when the server last confirmed that nothing is missing.
	LastSync time.Time
	// LastFullSync is when the state was last compared with the full listing.
	LastFullSync time.Time

	Files       int
	Folders     int
	Pending     Problems // the current version is still being downloaded
	Unavailable Problems // the current version cannot be mirrored; retried later
	Collisions  Problems // the local name is taken; only reachable through Read

	// AuthRejected is set while the server refuses the connection, most likely
	// because of the account token.
	AuthRejected bool
	// LastError says why there is no connection, or why the last one ended.
	LastError   string
	Connections ConnectionStatus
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
}

func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	e.budget.expire(now)
	status := Status{
		Connected:    e.connected,
		CaughtUp:     e.session != nil,
		LastSync:     e.lastSync,
		LastFullSync: e.lastFull,
		AuthRejected: e.refused,
		LastError:    e.lastErr,
		Connections: ConnectionStatus{
			Used:        len(e.budget.opened),
			Max:         e.budget.max,
			Window:      e.budget.window,
			NextAttempt: e.nextAttempt,
			Exhausted:   e.exhausted,
		},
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
