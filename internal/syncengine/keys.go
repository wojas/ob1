package syncengine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/wojas/ob1/internal/vaultcrypto"
)

const (
	keysFileName = "keys.json"
	keysSchema   = 1

	// maxKeys and keyLifetime limit how many keys are remembered, and for how long.
	maxKeys     = 256
	keyLifetime = 24 * time.Hour
)

var (
	// ErrKeyReused is returned for a key that was used for another operation, path or
	// text.
	ErrKeyReused = errors.New("the key was used for another request")
	// ErrKeyNotSaved says that a key could not be written to the disk, so nothing was
	// sent: a repeated request could make the change twice after a restart.
	ErrKeyNotSaved = errors.New("cannot record the key")
)

// KeyRecord is what a change with a key has done, or may have done. It is written before
// the change is sent, so that a repeated request can find out after a restart whether that
// was stored. It has no text of a note, only hashes.
type KeyRecord struct {
	Operation string    `json:"operation"` // "append", "edit" or "rename"
	Request   string    `json:"request"`   // hash of all arguments
	Path      string    `json:"path"`
	Base      string    `json:"base"` // hash of the file before; empty if there was none
	Before    Snapshot  `json:"before"`
	Result    string    `json:"result"` // hash of the file after it
	Size      int64     `json:"size"`   // of the same
	Done      bool      `json:"done"`   // the server has confirmed it
	At        time.Time `json:"at"`
	// Overwrote and Merged are for the reply to a repeated request.
	Overwrote *Overwritten `json:"overwrote,omitempty"`
	Merged    bool         `json:"merged,omitempty"`
}

// Snapshot identifies what the server had for a path. As long as it is the same,
// nobody has changed the file, or created and deleted one.
type Snapshot struct {
	Known       bool  `json:"known"` // the path is in the state, maybe as a deleted one
	Exists      bool  `json:"exists"`
	UID         int64 `json:"uid"`
	Unconfirmed bool  `json:"unconfirmed,omitempty"` // the uid is not known, see version
	// Listed is when the state was last compared with the full listing, which has no
	// deleted files. Only used for a file that does not exist. There is always a new
	// listing after a restart.
	Listed time.Time `json:"listed,omitzero"`
}

func (e *Engine) snapshotLocked(path string) Snapshot {
	ent := e.state.entries[path]
	if ent == nil {
		return Snapshot{Listed: e.lastFull}
	}
	if ent.remote.deleted {
		return Snapshot{Known: true, UID: ent.remote.uid, Listed: e.lastFull}
	}
	return Snapshot{Known: true, Exists: true, UID: ent.remote.uid, Unconfirmed: ent.remote.unconfirmed}
}

// Snapshot returns the one of a path as known now.
func (e *Engine) Snapshot(path string) Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.snapshotLocked(path)
}

// Same reports whether nothing has happened between two snapshots.
func (s Snapshot) Same(now Snapshot) bool {
	if s.Exists && now.Exists && s.Unconfirmed {
		return true // the uid can only have become known; the caller compares the contents
	}
	return s == now
}

// Keys has the records of the last changes with a key, also in a file. Appends and edits
// share it, and renames, which make up their own keys.
type Keys struct {
	name string

	mu      sync.Mutex
	records []savedKey // oldest first
}

type savedKey struct {
	// Key is a hash, because agents put pieces of their text in a key.
	Key string `json:"key"`
	KeyRecord
}

type keysFile struct {
	SchemaVersion int        `json:"schema_version"`
	Keys          []savedKey `json:"keys"`
}

// Keys returns the records of changes with a key.
func (e *Engine) Keys() *Keys { return &e.keys }

// loadKeys reads the file. One that cannot be read is moved aside, for diagnosis.
func (e *Engine) loadKeys() error {
	k := &e.keys
	k.name = filepath.Join(e.cfg.Dir, keysFileName)
	body, err := os.ReadFile(k.name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var file keysFile
	if err == nil {
		err = json.Unmarshal(body, &file)
	}
	if err == nil && file.SchemaVersion != keysSchema {
		err = fmt.Errorf("schema version %d is not known to this program", file.SchemaVersion)
	}
	if err != nil {
		aside := k.name + ".corrupt-" + time.Now().UTC().Format("20060102T150405.000000000Z")
		if renameErr := os.Rename(k.name, aside); renameErr != nil {
			return fmt.Errorf("set aside corrupt key records (%w): %w", err, renameErr)
		}
		e.logger.Warn("the records of idempotency keys are corrupt; a change that is repeated with an earlier key would be made again", "kept_as", aside, "error", err)
		e.action("load_keys_corrupt", "kept_as", aside, "error", err.Error())
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.records = file.Keys
	k.pruneLocked()
	return nil
}

// Find returns the record of a key, or nil. It fails with ErrKeyReused if the key belongs
// to another request.
func (k *Keys) Find(key string, operation string, request string) (*KeyRecord, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.pruneLocked()
	at := k.indexLocked(key)
	if at < 0 {
		return nil, nil
	}
	record := k.records[at].KeyRecord
	if record.Operation != operation || record.Request != request {
		return nil, ErrKeyReused
	}
	return &record, nil
}

// Begin records a change that is about to be sent, in place of an earlier attempt. If it
// fails, the change must not be sent.
func (k *Keys) Begin(key string, record KeyRecord) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	before := k.records
	if at := k.indexLocked(key); at >= 0 && (before[at].Operation != record.Operation || before[at].Request != record.Request) {
		return ErrKeyReused // since Find
	}
	k.putLocked(key, &record)
	if err := k.saveLocked(); err != nil {
		k.records = before
		return fmt.Errorf("%w: %w", ErrKeyNotSaved, err)
	}
	return nil
}

// End replaces the record of Begin when the outcome is known. Nil is for a change that was
// not made: then the key is free again. If the file cannot be written, it still has the
// record of Begin, which is true as well.
func (k *Keys) End(key string, record *KeyRecord) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.putLocked(key, record)
	return k.saveLocked()
}

func (k *Keys) indexLocked(key string) int {
	id := vaultcrypto.PlaintextHash([]byte(key))
	return slices.IndexFunc(k.records, func(saved savedKey) bool { return saved.Key == id })
}

func (k *Keys) putLocked(key string, record *KeyRecord) {
	records := slices.Clone(k.records)
	if at := k.indexLocked(key); at >= 0 {
		records = slices.Delete(records, at, at+1)
	}
	if record != nil {
		saved := savedKey{Key: vaultcrypto.PlaintextHash([]byte(key)), KeyRecord: *record}
		saved.At = time.Now().UTC()
		records = append(records, saved)
	}
	k.records = records
	k.pruneLocked()
}

func (k *Keys) pruneLocked() {
	records := slices.DeleteFunc(slices.Clone(k.records), func(saved savedKey) bool { return time.Since(saved.At) >= keyLifetime })
	k.records = records[max(len(records)-maxKeys, 0):]
}

func (k *Keys) saveLocked() error {
	body, err := json.MarshalIndent(keysFile{SchemaVersion: keysSchema, Keys: k.records}, "", " ")
	if err != nil {
		return err
	}
	return replaceFile(k.name, append(body, '\n'))
}

// endKey is End for a caller that can only report a problem.
func (e *Engine) endKey(key string, record *KeyRecord) {
	if err := e.keys.End(key, record); err != nil {
		e.logger.Warn("cannot update the record of an idempotency key", "error", err)
	}
}
