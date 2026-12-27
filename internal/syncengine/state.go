package syncengine

import (
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/wojas/ob1/internal/remotelist"
)

// version is what the server has for a path.
type version struct {
	uid int64
	// unconfirmed is set for a change made here whose uid is not known, because
	// the server acknowledged it but did not echo it. uid is then that of the
	// version before.
	unconfirmed bool
	hash        string // of the plaintext; empty if not known, or not a file
	size        int64  // of the file itself, not of the encrypted body
	ctime       int64
	mtime       int64
	folder      bool
	deleted     bool
}

func versionOf(push remotelist.Push) version {
	uid := push.UID
	if uid == 0 {
		uid = push.Cursor
	}
	return version{
		uid:     uid,
		hash:    push.Hash,
		size:    push.PlainSize(),
		ctime:   push.CTime,
		mtime:   push.MTime,
		folder:  push.Folder,
		deleted: push.Deleted,
	}
}

func (v version) isFile() bool {
	return !v.folder && !v.deleted
}

func (v version) sameContent(other version) bool {
	if v.deleted || other.deleted {
		return v.deleted == other.deleted
	}
	return v.folder == other.folder && v.hash == other.hash
}

// localCopy is what the mirror has for a path. An empty hash means nothing.
type localCopy struct {
	hash  string
	size  int64
	mtime int64 // of the note, as the server has it
	side  bool

	modified int64 // time of the local file in nanoseconds, to notice changes
}

type entry struct {
	path   string
	key    string // see NameRules.key
	remote version
	copy   localCopy
	source Source // who made the remote version

	// Set while the remote version cannot be put in the mirror.
	problem  string
	failures int
	retryAt  time.Time
	lost     int       // downloads of this version that ended with a lost connection
	local    bool      // the mirror did not take it
	askAgain time.Time // when a write may download it again after a failure
	begun    bool      // a large download is in progress; see beginLarge

	settling bool // in Engine.settle
	waiting  bool // in Engine.downloads
	// expired marks a deleted entry that no older event can refer to any more.
	expired bool
}

// outdated reports whether the mirror misses the remote version of a file.
func (ent *entry) outdated() bool {
	return ent.remote.isFile() && (ent.remote.hash == "" || ent.copy.hash != ent.remote.hash)
}

func (ent *entry) clearProblem() {
	ent.problem, ent.failures, ent.retryAt, ent.lost, ent.local = "", 0, time.Time{}, 0, false
	ent.begun, ent.askAgain = false, time.Time{}
}

// state is everything known about the vault, by vault path. Deleted paths stay
// in it for a while, so that a late event cannot bring an old version back.
type state struct {
	rules   NameRules
	cursor  int64
	entries map[string]*entry

	files map[string][]string // paths of all files by key, sorted
	below map[string]int      // number of files below each folder key
	slots map[string]string   // whose copy is stored under a real name, by key
}

func newState(rules NameRules) *state {
	return &state{
		rules:   rules,
		entries: make(map[string]*entry),
		files:   make(map[string][]string),
		below:   make(map[string]int),
		slots:   make(map[string]string),
	}
}

// set records the remote version of a path. It returns the paths whose place in
// the mirror has to be looked at, which always includes the path itself.
func (st *state) set(vaultPath string, v version) (*entry, []string) {
	ent := st.entries[vaultPath]
	if ent == nil {
		ent = &entry{path: vaultPath, key: st.rules.key(vaultPath), remote: version{deleted: true}}
		st.entries[vaultPath] = ent
	}
	before := ent.remote
	if v.hash == "" && v.isFile() && before.isFile() && v.uid == before.uid {
		v.hash = before.hash // known since it was downloaded
	}
	ent.remote = v
	ent.expired = false
	if before.uid != v.uid || !before.sameContent(v) {
		ent.clearProblem()
	}
	if ent.copy.hash != "" && ent.copy.hash == v.hash {
		ent.copy.mtime = v.mtime
	}

	affected := []string{vaultPath}
	if before.isFile() == v.isFile() {
		return ent, affected
	}
	change := 1
	if v.isFile() {
		at, _ := slices.BinarySearch(st.files[ent.key], vaultPath)
		st.files[ent.key] = slices.Insert(st.files[ent.key], at, vaultPath)
	} else {
		change = -1
		at, _ := slices.BinarySearch(st.files[ent.key], vaultPath)
		st.files[ent.key] = slices.Delete(st.files[ent.key], at, at+1)
		if len(st.files[ent.key]) == 0 {
			delete(st.files, ent.key)
		}
	}
	for _, folder := range parents(ent.key) {
		st.below[folder] += change
		if st.below[folder] == 0 {
			delete(st.below, folder)
		}
	}
	for _, other := range st.files[ent.key] {
		if other != vaultPath {
			affected = append(affected, other)
		}
	}
	if st.below[ent.key] > 0 {
		for _, other := range st.entries {
			if other.remote.isFile() && strings.HasPrefix(other.key, ent.key+"/") {
				affected = append(affected, other.path)
			}
		}
	}
	return ent, affected
}

// collides reports whether another file has the local name of this one. The
// first path in byte order keeps the name. A file also takes the name from
// everything that would need a folder there.
func (st *state) collides(ent *entry) bool {
	for _, folder := range parents(ent.key) {
		if len(st.files[folder]) != 0 {
			return true
		}
	}
	owners := st.files[ent.key]
	return len(owners) != 0 && owners[0] != ent.path
}

// setCopy records what the mirror has for ent.
func (st *state) setCopy(ent *entry, c localCopy) {
	if st.slots[ent.key] == ent.path {
		delete(st.slots, ent.key)
	}
	ent.copy = c
	if c.hash != "" && !c.side {
		st.slots[ent.key] = ent.path
	}
}

// inTheWay returns the entries whose copies have to go before ent can be stored
// under its real name. folder says that its name is a folder now.
func (st *state) inTheWay(ent *entry, folder bool) []string {
	var out []string
	for _, key := range append(parents(ent.key), ent.key) {
		if owner := st.slots[key]; owner != "" && owner != ent.path {
			out = append(out, owner)
		}
	}
	if folder {
		for key, owner := range st.slots {
			if strings.HasPrefix(key, ent.key+"/") {
				out = append(out, owner)
			}
		}
		sort.Strings(out)
	}
	return out
}

// find returns the existing entry for a path, or for the same path in another
// Unicode form.
func (st *state) find(vaultPath string) *entry {
	if ent := st.entries[vaultPath]; ent != nil && !ent.remote.deleted {
		return ent
	}
	var found *entry
	want := norm.NFC.String(vaultPath)
	for _, ent := range st.entries {
		if !ent.remote.deleted && norm.NFC.String(ent.path) == want && (found == nil || ent.path < found.path) {
			found = ent
		}
	}
	return found
}

// alike returns another existing path that people and many filesystems cannot
// tell from vaultPath, because only letter case or the Unicode form differ. It
// does not return except.
func (st *state) alike(vaultPath string, except string) string {
	rules := NameRules{FoldsCase: true, FoldsUnicode: true}
	found, want := "", rules.key(vaultPath)
	for _, ent := range st.entries {
		if ent.path == vaultPath || ent.path == except || ent.remote.deleted || found != "" && ent.path > found {
			continue
		}
		if rules.key(ent.path) == want {
			found = ent.path
		}
	}
	return found
}

func (st *state) exists(vaultPath string) bool {
	known := st.entries[vaultPath]
	return known != nil && !known.remote.deleted
}

// target returns the path that a write to vaultPath changes: vaultPath itself if
// it exists, or for a new file the NFC form in the existing parent folder. It
// fails if there is another path like it. The path moving does not count, because
// it is about to be renamed to vaultPath.
func (st *state) target(vaultPath string, moving string) (string, error) {
	if st.exists(vaultPath) {
		return vaultPath, nil
	}
	if other := st.alike(vaultPath, moving); other != "" {
		return "", &OtherNameError{Path: vaultPath, Existing: other}
	}
	slash := strings.LastIndexByte(vaultPath, '/')
	name := norm.NFC.String(vaultPath[slash+1:])
	if slash < 0 {
		return name, nil
	}
	return st.place(vaultPath[:slash]) + "/" + name, nil
}

// place returns the path of a folder for a new file: that of the existing one in
// any Unicode form, or else the NFC form in its own parent.
func (st *state) place(folder string) string {
	if ent := st.find(folder); ent != nil {
		return ent.path
	}
	slash := strings.LastIndexByte(folder, '/')
	name := norm.NFC.String(folder[slash+1:])
	if slash < 0 {
		return name
	}
	return st.place(folder[:slash]) + "/" + name
}
