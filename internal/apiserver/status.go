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
	// Writes is "all", "none", or the list of folders in which files may be changed.
	Writes any          `json:"writes"`
	Sync   SyncReport   `json:"sync"`
	Mirror MirrorReport `json:"mirror"`
	Search SearchReport `json:"search"`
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
	StorageError      string           `json:"storage_error,omitempty"` // why ob1 cannot save its state
	Connections       ConnectionReport `json:"connections"`
	// Undecodable is left out if every entry from the server could be read.
	Undecodable *UndecodableReport `json:"undecodable,omitempty"`
	Overwrites  OverwriteReport    `json:"overwrites"`
}

// OverwriteReport is about versions of other devices that a change of the API replaced,
// because both came at the same moment. They are in the version history of the notes.
type OverwriteReport struct {
	Count  int                    `json:"count"`
	Recent []syncengine.Overwrite `json:"recent"` // newest last
}

// SearchReport says whether GET /api/ripgrep works.
type SearchReport struct {
	Available bool   `json:"available"`
	Error     string `json:"error,omitempty"`
}

// UndecodableReport is about entries from the server that do not tell which file
// they are about.
type UndecodableReport struct {
	Count int     `json:"count"`
	UIDs  []int64 `json:"uids"` // the first ones
	Error string  `json:"error"`
}

// ConnectionReport describes the limit on new connections to the sync server.
type ConnectionReport struct {
	Used          int       `json:"used"`
	Max           int       `json:"max"`
	WindowSeconds int64     `json:"window_seconds"`
	Exhausted     bool      `json:"exhausted"`
	NextAttempt   time.Time `json:"next_attempt,omitzero"`
	// WaitReason says why the wait until NextAttempt is a long one.
	WaitReason string `json:"wait_reason,omitempty"`
	// Early counts the connections since the last one that was stable for five minutes,
	// with the one that is open now, if that is not stable yet.
	Early int `json:"early"`
}

type MirrorReport struct {
	Path string `json:"path"`
	// Readable says that agents may read the files at Path directly. It is false
	// until all files have been downloaded once, while a lost one is not back, and while
	// there is an Error, because that can be another folder then. Nobody may ever change
	// them.
	Readable bool `json:"readable"`
	// Error says why the mirror takes no files at all, and RetryAt when that is
	// tested again. Until then, nothing is downloaded.
	Error       string        `json:"error,omitempty"`
	RetryAt     time.Time     `json:"retry_at,omitzero"`
	Files       int           `json:"files"`
	Folders     int           `json:"folders"`
	Pending     ProblemReport `json:"pending"`
	Unavailable ProblemReport `json:"unavailable"`
	Collisions  ProblemReport `json:"collisions"`
	Foreign     ForeignReport `json:"foreign_changes"`
	LastScan    time.Time     `json:"last_scan,omitzero"`
	ScanError   string        `json:"scan_error,omitempty"`
}

// ForeignReport is about changes of the mirror that something else made. All of
// them were undone, and what was changed or added is kept in RejectedDir.
type ForeignReport struct {
	Count       int                        `json:"count"`
	LastDay     int                        `json:"last_24_hours"`
	RejectedDir string                     `json:"rejected_dir"`
	Recent      []syncengine.ForeignChange `json:"recent"` // newest last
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
		Writes:        m.writes,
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
			StorageError:      status.StorageError,
			Overwrites:        OverwriteReport{Count: status.OverwriteCount, Recent: append([]syncengine.Overwrite{}, status.Overwrites...)},
			Connections: ConnectionReport{
				Used:          status.Connections.Used,
				Max:           status.Connections.Max,
				WindowSeconds: int64(status.Connections.Window.Seconds()),
				Exhausted:     status.Connections.Exhausted,
				NextAttempt:   status.Connections.NextAttempt.UTC(),
				WaitReason:    status.Connections.Reason,
				Early:         status.Connections.Early,
			},
		},
		Mirror: MirrorReport{
			Path:        m.engine.FilesDir(),
			Readable:    m.readable(status),
			Error:       status.MirrorError,
			RetryAt:     status.MirrorRetryAt.UTC(),
			Files:       status.Files,
			Folders:     status.Folders,
			Pending:     problemReport(status.Pending),
			Unavailable: problemReport(status.Unavailable),
			Collisions:  problemReport(status.Collisions),
			Foreign: ForeignReport{
				Count:       status.ForeignCount,
				LastDay:     status.ForeignDay,
				RejectedDir: status.RejectedDir,
				Recent:      append([]syncengine.ForeignChange{}, status.Foreign...),
			},
			LastScan:  status.LastScan.UTC(),
			ScanError: status.ScanError,
		},
	}
	if _, err := findRipgrep(); err != nil {
		report.Search.Error = err.Error()
	} else {
		report.Search.Available = true
	}
	if undecodable := status.Undecodable; undecodable.Count != 0 {
		report.Sync.Undecodable = &UndecodableReport{Count: undecodable.Count, UIDs: undecodable.UIDs, Error: undecodable.Error}
	}
	if m.journalStatus != nil {
		report.Journal = m.journalStatus()
	}
	return report
}

// readable reports whether agents may read the files of the mirror directly.
func (m *Manager) readable(status syncengine.Status) bool {
	return m.config.MirrorDir != "" && status.Filled && status.MirrorError == ""
}

func problemReport(problems syncengine.Problems) ProblemReport {
	report := ProblemReport{Count: problems.Count, Files: []ProblemDTO{}}
	for _, problem := range problems.List {
		report.Files = append(report.Files, ProblemDTO{Path: problem.Path, Error: problem.Error, RetryAt: problem.RetryAt.UTC()})
	}
	return report
}
