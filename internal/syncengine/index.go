package syncengine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"
)

const (
	indexFileName = "index.json"

	// indexSchema 1 is the listing of a mirror in which every file has the
	// listed version. Since schema 2 each file says what the mirror has.
	indexSchema = 2
)

type indexFile struct {
	SchemaVersion int       `json:"schema_version"`
	Vault         string    `json:"vault,omitempty"` // see vaultOf
	Version       int64     `json:"version"`
	SavedAt       time.Time `json:"saved_at"`
	LastSync      time.Time `json:"last_sync"`
	LastFullSync  time.Time `json:"last_full_sync"`
	// Resumable says that Version and Entries belong together, and that nothing is in doubt,
	// so that the changes after Version are all that is missing. Earlier versions did not
	// write it.
	Resumable bool `json:"resumable,omitempty"`
	// Complete says that the first sync has come to its end.
	Complete bool `json:"complete"`
	// Filled says that no file was missing from the mirror that it once had. Without it,
	// the entries tell; earlier versions did not write it.
	Filled *bool `json:"filled,omitempty"`
	// Clean says that this describes the mirror exactly, because the engine was
	// closed after it.
	Clean          bool            `json:"clean"`
	Foreign        []ForeignChange `json:"foreign,omitempty"`
	ForeignCount   int             `json:"foreign_count,omitempty"`
	Overwrites     []Overwrite     `json:"overwrites,omitempty"`
	OverwriteCount int             `json:"overwrite_count,omitempty"`
	Entries        []indexEntry    `json:"entries"`
}

type indexEntry struct {
	Path        string     `json:"path"`
	UID         int64      `json:"uid"`
	Unconfirmed bool       `json:"unconfirmed,omitempty"`
	Size        int64      `json:"size"`
	CTime       int64      `json:"ctime"`
	MTime       int64      `json:"mtime"`
	Hash        string     `json:"hash"`
	Folder      bool       `json:"folder"`
	Mirror      *indexCopy `json:"mirror,omitempty"`
	// Retry is there if the current version could not be mirrored, so that a program that is
	// restarted over and over does not download the same file each time.
	Retry *indexRetry `json:"retry,omitempty"`
}

type indexRetry struct {
	Failures int       `json:"failures"`
	Lost     int       `json:"lost,omitempty"` // see entry
	At       time.Time `json:"at,omitzero"`
	Error    string    `json:"error,omitempty"`
	Local    bool      `json:"local,omitempty"`
	Begun    bool      `json:"begun,omitempty"` // the program ended during the download
}

type indexCopy struct {
	Hash  string `json:"hash"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
	Side  bool   `json:"side,omitempty"`
	// The modification time is not here, because loadIndex reads every file. The size is
	// not used: earlier versions wrote that of the encrypted body for some files.
}

// loadIndex restores the state of the previous run. Every copy is checked
// against its hash; what is missing or damaged is downloaded again. It leaves
// damaged files, and those that belong to no entry, for scan.
func (e *Engine) loadIndex(index indexFile) error {
	missing, invalid, without := 0, 0, 0
	for _, saved := range index.Entries {
		if err := CheckPath(saved.Path); err != nil {
			e.logger.Warn("skipping unsafe path in the index", "path", saved.Path, "error", err)
			continue
		}
		ent, _ := e.state.set(saved.Path, version{
			uid:         saved.UID,
			unconfirmed: saved.Unconfirmed,
			hash:        saved.Hash,
			size:        saved.Size,
			ctime:       saved.CTime,
			mtime:       saved.MTime,
			folder:      saved.Folder,
		})
		if index.SchemaVersion < 2 && !saved.Folder && saved.Hash != "" {
			saved.Mirror = &indexCopy{Hash: saved.Hash, Size: saved.Size, MTime: saved.MTime}
		}
		e.loadRetry(ent, saved.Retry)
		if saved.Folder || saved.Mirror == nil || saved.Mirror.Hash == "" {
			if !saved.Folder {
				without++
			}
			continue
		}
		if !saved.Mirror.Side && e.state.slots[ent.key] != "" {
			continue // two entries claim one file
		}
		info, err := e.mirror.verify(saved.Path, saved.Mirror.Side, saved.Mirror.Hash)
		switch {
		case errors.Is(err, os.ErrNotExist):
			missing++
			e.action("load_index_missing_file", "path", saved.Path)
		case err != nil:
			invalid++
			e.logger.Warn("mirrored file does not match the index", "path", saved.Path, "error", err)
			e.action("load_index_invalid_file", "path", saved.Path, "error", err.Error())
		default:
			e.state.setCopy(ent, localCopy{hash: saved.Mirror.Hash, size: info.Size(), mtime: saved.Mirror.MTime, side: saved.Mirror.Side, modified: info.ModTime().UnixNano()})
		}
	}
	e.state.cursor = index.Version
	e.complete = index.Complete || index.SchemaVersion == 1
	filled := without == 0
	if index.Filled != nil {
		filled = *index.Filled
	}
	e.filled = e.complete && filled && missing == 0 && invalid == 0
	e.listed = e.complete || index.Version != 0 || len(index.Entries) != 0
	e.lastSync, e.savedSync, e.lastFull = index.LastSync, index.LastSync, index.LastFullSync
	e.knownSince = time.Now()
	e.unclean = !index.Clean

	// A start does not need the full listing, which is by far the largest thing that the
	// server sends, if the index is good. The index was saved in one piece, so its entries
	// are what the server had at the cursor, and maybe some later changes. The server
	// replays the newest event of every path that has changed after the cursor, tombstones
	// included (seen in spec/real-server-probe.md). So after the replay nothing is missing:
	// the same as after a lost connection. It does not matter if the last run was killed,
	// because what it knew beyond the index comes again, and files that it had downloaded are
	// found in the mirror by their hash.
	//
	// The listing is still the only thing that repairs a state that is wrong for another
	// reason. So it is asked for if there is any sign of that, and if the last one is not
	// recent, which includes that the program did not run for a longer time: nobody knows
	// how old a cursor may be. If the server refuses the cursor or is behind it, connectOnce and onReady see to
	// it. Whatever they miss is repaired by the next one after FullSyncInterval.
	e.needFull = !index.Resumable || index.Vault != e.vaultOf() || index.Version == 0 ||
		missing != 0 || invalid != 0 || !e.listedWithinLocked(e.cfg.StartListingAge)
	e.foreign, e.foreignCount = index.Foreign, index.ForeignCount
	e.overwrites, e.overwriteCount = index.Overwrites, index.OverwriteCount

	side := make(map[string]bool)
	for _, ent := range e.state.entries {
		if ent.copy.side {
			_, name := e.mirror.locate(ent.path, true)
			side[name] = true
		}
	}
	err := e.mirror.pruneSide(func(name string) bool { return side[name] })
	e.action("load_index", "version", index.Version, "entries", len(e.state.entries), "missing_files", missing, "invalid_files", invalid, "clean", index.Clean)
	return err
}

func saveRetry(ent *entry) *indexRetry {
	if !ent.outdated() || ent.failures == 0 && ent.lost == 0 && !ent.local && !ent.begun {
		return nil
	}
	return &indexRetry{Failures: ent.failures, Lost: ent.lost, At: ent.retryAt.UTC(), Error: ent.problem, Local: ent.local, Begun: ent.begun}
}

// loadRetry restores what is known about failed downloads of an entry.
func (e *Engine) loadRetry(ent *entry, saved *indexRetry) {
	if saved == nil || !ent.remote.isFile() {
		return
	}
	ent.failures, ent.lost = max(saved.Failures, 0), max(saved.Lost, 0)
	switch {
	case saved.Begun:
		e.problemLocked(ent, errors.New("ob1 ended during the last download of this file"))
	case saved.Local:
		// Try again at once, because the operator can have solved it. That is first tested
		// here, with a file of that size.
		ent.local = true
	case saved.Failures > 0:
		now := time.Now()
		ent.problem, ent.retryAt = saved.Error, saved.At
		if limit := now.Add(e.cfg.FileRetryMax); ent.retryAt.After(limit) {
			ent.retryAt = limit // by a clock that was wrong
		}
		e.failing[ent.path] = true
	}
}

// vaultOf says which vault, on which server, the cursor and the uids of an index are from.
func (e *Engine) vaultOf() string {
	return e.cfg.Vault.VaultID + "@" + e.cfg.Vault.Host
}

func (e *Engine) readIndex() (indexFile, error) {
	name := filepath.Join(e.cfg.Dir, indexFileName)
	body, err := os.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return indexFile{}, nil
	}
	if err != nil {
		return indexFile{}, fmt.Errorf("read api cache index: %w", err)
	}

	var index indexFile
	err = json.Unmarshal(body, &index)
	if err == nil && index.SchemaVersion > indexSchema {
		err = fmt.Errorf("schema version %d is newer than this program", index.SchemaVersion)
	}
	if err == nil {
		return index, nil
	}
	// The index only repeats what the server knows. Keep it for diagnosis and
	// start from an empty mirror.
	aside := name + ".corrupt-" + time.Now().UTC().Format("20060102T150405.000000000Z")
	if renameErr := os.Rename(name, aside); renameErr != nil {
		return indexFile{}, fmt.Errorf("set aside corrupt api cache index (%w): %w", err, renameErr)
	}
	e.logger.Warn("api cache index is corrupt; downloading the vault again", "kept_as", aside, "error", err)
	e.action("load_index_corrupt", "kept_as", aside, "error", err.Error())
	return indexFile{}, nil
}

// saveIndex writes the index if anything changed since the last time. clean says
// that nothing can change the mirror any more.
func (e *Engine) saveIndex(clean bool) error {
	// One after the other, so that an older one never replaces a newer one, and so that nil
	// means that everything is on the disk.
	e.saving.Lock()
	defer e.saving.Unlock()
	e.mu.Lock()
	if !e.dirty {
		e.mu.Unlock()
		return nil
	}
	e.dirty = false
	filled := e.filled
	index := indexFile{
		SchemaVersion:  indexSchema,
		Vault:          e.vaultOf(),
		Version:        e.state.cursor,
		SavedAt:        time.Now().UTC(),
		LastSync:       e.lastSync.UTC(),
		LastFullSync:   e.lastFull.UTC(),
		Resumable:      !e.needFull && len(e.undecoded) == 0,
		Complete:       e.complete,
		Filled:         &filled,
		Clean:          clean,
		Foreign:        e.foreign,
		ForeignCount:   e.foreignCount,
		Overwrites:     slices.Clone(e.overwrites),
		OverwriteCount: e.overwriteCount,
		Entries:        make([]indexEntry, 0, len(e.state.entries)),
	}
	e.savedSync = e.lastSync
	for _, ent := range e.state.entries {
		if ent.remote.deleted {
			continue
		}
		saved := indexEntry{
			Path:        ent.path,
			UID:         ent.remote.uid,
			Unconfirmed: ent.remote.unconfirmed,
			Size:        ent.remote.size,
			CTime:       ent.remote.ctime,
			MTime:       ent.remote.mtime,
			Hash:        ent.remote.hash,
			Folder:      ent.remote.folder,
			Retry:       saveRetry(ent),
		}
		if ent.copy.hash != "" {
			saved.Mirror = &indexCopy{Hash: ent.copy.hash, Size: ent.copy.size, MTime: ent.copy.mtime, Side: ent.copy.side}
		}
		index.Entries = append(index.Entries, saved)
	}
	e.mu.Unlock()
	sort.Slice(index.Entries, func(i, j int) bool { return index.Entries[i].Path < index.Entries[j].Path })

	body, err := json.MarshalIndent(index, "", " ")
	if err == nil {
		err = replaceFile(filepath.Join(e.cfg.Dir, indexFileName), append(body, '\n'))
	}
	e.mu.Lock()
	e.saveErr = err
	e.dirty = e.dirty || err != nil
	e.mu.Unlock()
	if err != nil {
		e.action("write_index_error", "error", err.Error())
		return fmt.Errorf("write api cache index: %w", err)
	}
	e.action("write_index", "version", index.Version, "entries", len(index.Entries))
	return nil
}

func replaceFile(name string, body []byte) error {
	file, err := os.CreateTemp(filepath.Dir(name), filepath.Base(name)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name()) // fails after the rename
	_, err = file.Write(body)
	if err == nil {
		err = file.Chmod(filePerm)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(file.Name(), name)
}
