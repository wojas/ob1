package syncengine

import (
	"log/slog"
	"os"
	"time"

	"github.com/wojas/ob1/internal/vaultstore"
)

// Config says what to mirror. Only Dir, Token and Vault are required; every
// other zero value means the default.
type Config struct {
	Dir    string // holds the mirror, unless MirrorDir is set, and everything else
	Token  string
	Vault  vaultstore.VaultState
	Logger *slog.Logger
	// Action records what the engine does, for diagnosis. It never gets
	// credentials or file contents.
	Action func(action string, args ...any)
	// Observer is told about changes to the mirror after they were made, outside
	// all locks and one batch at a time. What is found or repaired at startup,
	// before the first connection, is not reported. A slow observer delays
	// nothing but its next batch, and Close waits for it for CloseGrace.
	Observer func([]Change)

	// AllowWrite is asked before every change, with all paths that it is about, and
	// can refuse it with an error. Nil allows everything.
	AllowWrite func(paths ...string) error

	// MirrorDir is a folder for the mirror outside of Dir, where others may read
	// it. It must be empty or not exist the first time. MirrorMoved confirms that
	// the mirror is another folder than before: either it was moved or restored, or
	// that folder is empty, and is to be filled again.
	MirrorDir   string
	MirrorMoved bool
	// Protected are folders that must neither contain MirrorDir nor be in it.
	Protected []string

	RequestTimeout  time.Duration // for connecting and for each reply (60 s)
	PingTimeout     time.Duration // for the reply to a ping (20 s)
	TransferTimeout time.Duration // for each 2 MiB piece (2 min)
	ReplayTimeout   time.Duration // for everything from connecting to being up to date (15 min)
	WriteWait       time.Duration // how long a write waits for its turn (1 min)
	CloseGrace      time.Duration // how long Close lets a write continue (5 s)

	KeepaliveInterval time.Duration // send a ping if nothing was sent for so long (20 s)
	IdleTimeout       time.Duration // give up a connection after this much silence (5 min)
	RetryMin          time.Duration // first wait before connecting again (2 s)
	RetryMax          time.Duration // the wait doubles up to this (1 min)
	RetrySlowMax      time.Duration // the same after 10 connections in a row that did not reach StableAfter (10 min)
	RefusedRetryMax   time.Duration // the same after a refusal, starting at RetryMax; also limits what the server asks for (1 h)
	StableAfter       time.Duration // a connection that is caught up and this old resets the wait (5 min)
	MaxConnections    int           // budget of new connections per ConnectionWindow (12)
	ConnectionWindow  time.Duration // (10 min)

	StaleAfter       time.Duration // the mirror is stale this long after the last sync (2 min)
	FullSyncInterval time.Duration // compare with the full listing this often (24 h)
	StartListingAge  time.Duration // at a start, do that if the last time is longer ago than this (1 h)
	ScanInterval     time.Duration // look this often for foreign changes of the mirror (5 min)
	FileRetryMin     time.Duration // first wait after a failed download (1 min)
	FileRetryMax     time.Duration // the wait doubles up to this (1 h)
	IndexInterval    time.Duration // write a changed index at most this often (5 s)

	// ProbeNames finds out which names the mirror filesystem confuses.
	ProbeNames func(files *os.Root) (NameRules, error)

	writeError func(size int64) error // for tests, see mirror
}

func (c Config) withDefaults() Config {
	for _, d := range []struct {
		value    *time.Duration
		fallback time.Duration
	}{
		{&c.RequestTimeout, time.Minute},
		{&c.PingTimeout, 20 * time.Second},
		{&c.TransferTimeout, 2 * time.Minute},
		{&c.ReplayTimeout, 15 * time.Minute},
		{&c.WriteWait, time.Minute},
		{&c.CloseGrace, 5 * time.Second},
		{&c.KeepaliveInterval, 20 * time.Second},
		{&c.IdleTimeout, 5 * time.Minute},
		{&c.RetryMin, 2 * time.Second},
		{&c.RetryMax, time.Minute},
		{&c.RetrySlowMax, 10 * time.Minute},
		{&c.RefusedRetryMax, time.Hour},
		{&c.StableAfter, 5 * time.Minute},
		{&c.ConnectionWindow, 10 * time.Minute},
		{&c.StaleAfter, 2 * time.Minute},
		{&c.FullSyncInterval, 24 * time.Hour},
		{&c.StartListingAge, time.Hour},
		{&c.ScanInterval, 5 * time.Minute},
		{&c.FileRetryMin, time.Minute},
		{&c.FileRetryMax, time.Hour},
		{&c.IndexInterval, 5 * time.Second},
	} {
		if *d.value <= 0 {
			*d.value = d.fallback
		}
	}
	c.RetrySlowMax = max(c.RetrySlowMax, c.RetryMax)
	if c.MaxConnections <= 0 {
		c.MaxConnections = 12
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.ProbeNames == nil {
		c.ProbeNames = probeNameRules
	}
	return c
}

// Source says who made a change.
type Source string

const (
	SourceSync Source = "sync" // another device
	SourceAPI  Source = "api"  // Put or Delete
)

// Change is a file that was written to the mirror or removed from it. A file that the
// mirror did not have is also reported when it is deleted from the vault.
type Change struct {
	Path    string
	Deleted bool
	Source  Source
}
