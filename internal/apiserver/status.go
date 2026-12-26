package apiserver

import (
	"time"

	"github.com/wojas/ob1/internal/clientmeta"
	"github.com/wojas/ob1/internal/syncengine"
)

// StatusReport is the reply to GET /api/status. Agents branch on State; the rest
// is for people and monitoring. Times that never happened are left out.
type StatusReport struct {
	State         syncengine.State `json:"state"`
	Version       string           `json:"version"`
	StartedAt     time.Time        `json:"started_at"`
	UptimeSeconds int64            `json:"uptime_seconds"`
	Sync          SyncReport       `json:"sync"`
	Mirror        MirrorReport     `json:"mirror"`
	// Journal is for what keeps a history of the mirror, see SetJournalStatus.
	Journal any `json:"journal,omitempty"`
}

type SyncReport struct {
	Connected         bool             `json:"connected"`
	CaughtUp          bool             `json:"caught_up"`
	InitialSync       bool             `json:"initial_sync"`
	AuthRejected      bool             `json:"auth_rejected"`
	Cursor            int64            `json:"cursor"`
	LastSync          time.Time        `json:"last_sync,omitzero"`
	LastFullSync      time.Time        `json:"last_full_sync,omitzero"`
	StaleAfterSeconds int64            `json:"stale_after_seconds"`
	LastError         string           `json:"last_error,omitempty"`
	Connections       ConnectionReport `json:"connections"`
}

// ConnectionReport describes the limit on new connections to the sync server.
type ConnectionReport struct {
	Used          int       `json:"used"`
	Max           int       `json:"max"`
	WindowSeconds int64     `json:"window_seconds"`
	Exhausted     bool      `json:"exhausted"`
	NextAttempt   time.Time `json:"next_attempt,omitzero"`
}

type MirrorReport struct {
	Path        string        `json:"path"`
	Files       int           `json:"files"`
	Folders     int           `json:"folders"`
	Pending     ProblemReport `json:"pending"`
	Unavailable ProblemReport `json:"unavailable"`
	Collisions  ProblemReport `json:"collisions"`
}

// ProblemReport has the number of files and the first ones by path.
type ProblemReport struct {
	Count int          `json:"count"`
	Files []ProblemDTO `json:"files"`
}

type ProblemDTO struct {
	Path    string    `json:"path"`
	Error   string    `json:"error,omitempty"`
	RetryAt time.Time `json:"retry_at,omitzero"`
}

// Report describes the API for GET /api/status.
func (m *Manager) Report() StatusReport {
	status := m.engine.Status()
	report := StatusReport{
		State:         status.State,
		Version:       clientmeta.Version(),
		StartedAt:     m.started.UTC(),
		UptimeSeconds: int64(time.Since(m.started).Seconds()),
		Sync: SyncReport{
			Connected:         status.Connected,
			CaughtUp:          status.CaughtUp,
			InitialSync:       status.InitialSync,
			AuthRejected:      status.AuthRejected,
			Cursor:            status.Cursor,
			LastSync:          status.LastSync.UTC(),
			LastFullSync:      status.LastFullSync.UTC(),
			StaleAfterSeconds: int64(status.StaleAfter.Seconds()),
			LastError:         status.LastError,
			Connections: ConnectionReport{
				Used:          status.Connections.Used,
				Max:           status.Connections.Max,
				WindowSeconds: int64(status.Connections.Window.Seconds()),
				Exhausted:     status.Connections.Exhausted,
				NextAttempt:   status.Connections.NextAttempt.UTC(),
			},
		},
		Mirror: MirrorReport{
			Path:        m.engine.FilesDir(),
			Files:       status.Files,
			Folders:     status.Folders,
			Pending:     problemReport(status.Pending),
			Unavailable: problemReport(status.Unavailable),
			Collisions:  problemReport(status.Collisions),
		},
	}
	if m.journalStatus != nil {
		report.Journal = m.journalStatus()
	}
	return report
}

func problemReport(problems syncengine.Problems) ProblemReport {
	report := ProblemReport{Count: problems.Count, Files: []ProblemDTO{}}
	for _, problem := range problems.List {
		report.Files = append(report.Files, ProblemDTO{Path: problem.Path, Error: problem.Error, RetryAt: problem.RetryAt.UTC()})
	}
	return report
}
