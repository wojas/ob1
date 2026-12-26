package probe

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	mib = 1 << 20
	// sealSize is what the encryption adds to a body.
	sealSize = 28
	bigSize  = 5 * mib // encrypted: pieces of 2, 2 and 1 MiB
)

// Items of spec/open-questions.md.
const (
	qRename    = "2026-03-09 no. 3"
	qPieces    = "2026-12-26 no. 1"
	qPull      = "2026-12-26 no. 2"
	qEmpty     = "2026-12-26 no. 3"
	qReplay    = "2026-12-26 no. 4"
	qOrder     = "2026-12-26 no. 5"
	qCursor    = "2026-12-26 no. 6"
	qRefused   = "2026-12-26 no. 7"
	qLimit     = "2026-12-26 no. 8"
	qCancel    = "2026-12-26 no. 9"
	qRenameAPI = "2026-12-26 no. 11"
	qHistory   = "2026-12-26 no. 13"
	qFolder    = "2026-12-26 no. 14"
)

// script is what the steps remember for each other.
type script struct {
	id string
	a  *conn // stands for the daemon
	b  *conn // stands for another device

	firstListing map[string]int64
	firstCursor  int64

	// historyRefused is set after a history request that the server did not answer
	// with a history. The probe does not ask again.
	historyRefused bool

	note      version // the note of steps 3 and 4, newest version
	empty     version
	cutOff    string // the path of the upload that is broken off
	folder    string
	source    version // the note that is renamed, newest version
	target    version // the same under its new name
	oldCursor int64   // of B, before step 10

	sameListing bool
}

type step struct {
	title    string
	connects string // the connections it opens
	run      func(*prober)
}

var steps []step

func init() { // a variable that refers to its own users needs this
	steps = []step{
		{"Connect A with initial:true", "A1", (*prober).step1},
		{"Connect B with initial:true", "B1", (*prober).step2},
		{"A uploads a 1 KB note", "", (*prober).step3},
		{"A uploads a new version, B pulls the old uid, history of the note", "one more A or B for each of the two requests that the server answers by closing the connection", (*prober).step4},
		{"A uploads an empty note, B pulls it", "", (*prober).step5},
		{"A uploads 5 MiB; while B pulls it, A uploads a 1 KB note", "", (*prober).step6},
		{"B pulls a uid that does not exist", "B2, only if the server closes B1 after the error", (*prober).step7},
		{"A breaks off a three-piece upload after the first piece and reconnects", "A2 (initial:true)", (*prober).step8},
		{"A deletes the empty note and reconnects with initial:false and the cursor of step 1", "A3 (initial:false)", (*prober).step9},
		{"A creates a folder and a note with two versions, and renames the note with relatedpath", "", (*prober).step10},
		{"A deletes the source of the rename, history of both paths", "", (*prober).step11},
		{"A deletes the renamed note and the folder; B reconnects with its cursor from before step 10", "the next B (initial:false)", (*prober).step12},
		{"A sends nothing for the idle time, then pings", "", (*prober).step13},
		{"Delete everything that is left and compare the listing with that of step 1", "the next A (initial:true)", (*prober).step14},
	}
}

// maxConnections is what the steps use if B has to connect again in step 7. If the
// server also closes the connection after the history request and after the pull of
// the old uid of step 4, they use all 8 that the limit allows, and step 14 has to
// do without a new listing.
const maxConnections = 7

func describe(steps []step) string {
	var out strings.Builder
	out.WriteString("Steps, and the connections they open:\n\n")
	for i, step := range steps {
		fmt.Fprintf(&out, "%3d. %s\n", i+1, step.title)
		if step.connects != "" {
			fmt.Fprintf(&out, "       opens %s\n", step.connects)
		}
	}
	return out.String()
}

func plan(idle time.Duration) string {
	var out strings.Builder
	out.WriteString(describe(steps))
	l := defaultLimits
	fmt.Fprintf(&out, `
Expected: %d connections, or %d if the server closes B after the error of step 7;
about 55 messages sent, 7 MiB of file bodies uploaded, and %s of
silence plus about one minute.

Hard limits: %d connections, %d messages sent, %d MiB of file bodies uploaded,
%s of run time. Reaching one ends the run before the action that would go over it.

The probe works only on a vault called exactly %q, and changes only paths that
start with %q. It ends at the first error reply, closed connection or missing
reply that the step is not about. A refusal of the pull of an old uid, of a history
request (it then sends no more of those) or of the pull of step 7 is a finding and
does not end it. It never retries, and does not clean up after that: use
"ob1-probe cleanup".
`, maxConnections-1, maxConnections, idle, l.Connections, l.Messages, l.UploadBytes/mib, l.Duration, VaultName, PathPrefix)
	return out.String()
}

func (p *prober) name(suffix string) string {
	return PathPrefix + p.script.id + "-" + suffix
}

// text returns a body of 1 KB that differs in each run, so that the server cannot
// know it already.
func (p *prober) text(title string) []byte {
	line := fmt.Sprintf("%s of probe run %s\n", title, p.script.id)
	return []byte(strings.Repeat(line, 1024/len(line)+1)[:1024])
}

func (p *prober) randomBody(size int) []byte {
	body := make([]byte, size)
	if _, err := rand.Read(body); err != nil {
		p.stop(err)
	}
	return body
}

// listing returns the paths and uids that a connection was told about before ready.
func (c *conn) listing() map[string]int64 {
	out := make(map[string]int64)
	for _, f := range c.replay {
		if f.push.Deleted {
			delete(out, f.push.Path)
		} else {
			out[f.push.Path] = f.push.UID
		}
	}
	return out
}

func (p *prober) recordConnection(c *conn) {
	names := make(map[string]bool)
	tombstones := 0
	for _, f := range c.replay {
		for name := range f.message {
			names[name] = true
		}
		if f.push.Deleted {
			tombstones++
		}
	}
	p.fact(qRefused, "reply to init on "+c.label, c.initReply)
	p.fact(qLimit, "perFileMax", c.initReply.message["perFileMax"])
	p.fact(qCursor, "ready", c.ready)
	p.fact(qReplay, "events before ready", len(c.replay))
	p.fact(qReplay, "tombstones among them", tombstones)
	p.fact(qReplay, "fields seen in the events", slices.Sorted(maps.Keys(names)))
	p.fact(qOrder, "events in uid order", inOrder(c.replay))
}

func inOrder(events []*frame) bool {
	return slices.IsSortedFunc(events, func(a, b *frame) int { return int(a.push.UID - b.push.UID) })
}

// watch is a position on both connections, before a change.
type watch struct {
	p            *prober
	from, other  *conn
	fromAt, atBy int
}

func (p *prober) watch(from *conn, other *conn) watch {
	return watch{p, from, other, from.mark(), other.mark()}
}

// record waits for the event of a change on both connections and records what they
// received since. final is the last reply to the change. It returns the uid of the
// change, or 0 if there was no event.
func (w watch) record(name string, path string, deleted bool, final *frame) int64 {
	p := w.p
	echo := w.from.event(w.fromAt, path, deleted)
	event := w.other.event(w.atBy, path, deleted)
	p.fact(qReplay, name+": "+w.from.label+" gets an echo", echo)
	if echo != nil {
		p.fact(qOrder, name+": the echo comes before the final reply", echo.index < final.index)
	}
	p.fact(qReplay, name+": "+w.other.label+" receives", event)
	p.fact(qOrder, name+": all frames on "+w.from.label+" in order", w.from.since(w.fromAt))
	p.fact(qOrder, name+": all frames on "+w.other.label+" in order", w.other.since(w.atBy))
	for _, f := range []*frame{echo, event} {
		if f != nil {
			p.fact(qCursor, name+": uid", f.push.UID)
			return f.push.UID
		}
	}
	p.fact(qCursor, name+": uid", "not known, there was no event")
	return 0
}

func (p *prober) recordUpload(name string, u uploaded) {
	p.fact(qPieces, name+": reply to the metadata", u.metadata)
	for i, reply := range u.pieces {
		p.fact(qPieces, fmt.Sprintf("%s: reply to piece %d of %d", name, i+1, u.total), reply)
	}
	if len(u.pieces) == 0 {
		p.fact(qPieces, name+": pieces sent", 0)
	}
}

// uploadFromA uploads a file on A and records everything about it.
func (p *prober) uploadFromA(name string, v version) int64 {
	w := p.watch(p.script.a, p.script.b)
	u := w.from.upload(v, "", allPieces)
	p.recordUpload(name, u)
	return w.record(name, v.path, false, u.final())
}

func (p *prober) removeFromA(name string, path string, folder bool, v version) {
	w := p.watch(p.script.a, p.script.b)
	reply := w.from.remove(path, folder, v.ctime, v.mtime)
	p.fact(qPieces, name+": reply", reply)
	w.record(name, path, true, reply)
}

func (p *prober) recordPull(q string, name string, d downloaded, want []byte) {
	p.fact(q, name+": reply", d.reply)
	if d.reply.refused() || d.reply.message["deleted"] == true {
		return
	}
	p.fact(qPull, name+": bytes received", d.received)
	p.fact(qPull, name+": size in the reply equals the bytes received", d.reply.number("size") == int64(d.received))
	if d.err != nil {
		p.fact(q, name+": the body cannot be decrypted", d.err.Error())
		return
	}
	p.fact(q, name+": the body is the expected one", bytes.Equal(d.body, want))
}

// attempt sends a request that the server may refuse: that is a finding and does
// not end the run. request returns the reply. After a refusal a ping shows whether
// the connection still works. attempt returns the connection to go on with, which
// is a new one if the server closed this one. role is the letter of the connection,
// and name starts the facts.
func (p *prober) attempt(c *conn, role string, q string, name string, request func() *frame) (*conn, *frame) {
	c.set(func(c *conn) { c.mayRefuse, c.mayClose = true, true })
	reply := request()
	if reply.refused() {
		outcome, err := c.ping()
		p.fact(q, name+"a ping after it on the same connection", outcome)
		if err != nil {
			p.stop(err)
		}
	}
	c.set(func(c *conn) { c.mayRefuse, c.mayClose = false, false })
	if _, closed := c.isClosed(); !closed {
		return c, reply
	}
	next := p.connect(role, c.cursor, false)
	p.fact(q, name+"connected again as "+next.label+", events replayed", next.replay)
	return next, reply
}

// recordHistory asks A for the history of a path. The format of the request is a
// guess, so a refusal does not end the run, and the probe then does not ask again.
func (p *prober) recordHistory(q string, name string, path string) {
	s := &p.script
	if s.historyRefused {
		p.fact(q, name, "not asked, the server refused the first history request")
		return
	}
	var reply *frame
	s.a, reply = p.attempt(s.a, "A", q, name+": ", func() *frame { return s.a.history(path) })
	p.fact(q, name+": reply", reply)
	if reply.refused() {
		s.historyRefused = true
		return
	}
	if items, ok := reply.message["items"].([]any); ok {
		p.fact(qHistory, name+": number of items", len(items))
	}
}

func now() int64 { return time.Now().UnixMilli() }

func (p *prober) step1() {
	s := &p.script
	s.a = p.connect("A", 0, true)
	p.recordConnection(s.a)
	s.firstListing = s.a.listing()
	s.firstCursor = s.a.ready.number("version")
	left := []string{}
	for path := range s.firstListing {
		if strings.HasPrefix(path, PathPrefix) {
			left = append(left, path)
		}
	}
	slices.Sort(left)
	p.fact("", "paths of earlier probe runs in the vault", left)
}

func (p *prober) step2() {
	s := &p.script
	s.b = p.connect("B", 0, true)
	p.recordConnection(s.b)
	p.fact(qReplay, "the listing has the same paths and uids as that of A1", maps.Equal(s.firstListing, s.b.listing()))
}

func (p *prober) step3() {
	s := &p.script
	at := now()
	s.note = version{path: p.name("note.md"), body: p.text("first version"), ctime: at, mtime: at}
	p.uploadFromA("first version", s.note)
}

func (p *prober) step4() {
	s := &p.script
	p.mu.Lock()
	var oldUID int64
	if known := p.state[s.note.path]; known != nil {
		oldUID = known.UID
	}
	p.mu.Unlock()
	old := s.note.body
	s.note.body, s.note.mtime = p.text("second version"), now()
	newUID := p.uploadFromA("second version", s.note)

	if oldUID == 0 || newUID == 0 {
		p.fact(qCursor, "the new version has a new uid", "not known, there was no event")
	} else {
		p.fact(qCursor, "the new version has a new uid", newUID != oldUID)
	}
	p.recordHistory(qRenameAPI, "history of the note", s.note.path)
	if oldUID == 0 {
		p.fact(qReplay, "pull of the old uid", "skipped, the uid is not known")
		return
	}
	var d downloaded
	s.b, _ = p.attempt(s.b, "B", qReplay, "pull of the old uid: ", func() *frame {
		d = s.b.pull(oldUID)
		return d.reply
	})
	p.recordPull(qReplay, "pull of the old uid", d, old)
}

func (p *prober) step5() {
	s := &p.script
	at := now()
	s.empty = version{path: p.name("empty.md"), ctime: at, mtime: at}
	uid := p.uploadFromA("empty note", s.empty)

	if uid == 0 {
		p.fact(qEmpty, "pull of the empty note", "skipped, the uid is not known")
		return
	}
	event := findFrame(append(s.a.since(0), s.b.since(0)...), func(f *frame) bool { return f.push != nil && f.push.UID == uid })
	encoded, _ := event.message["hash"].(string)
	p.fact(qEmpty, "the event has a hash", encoded != "")
	if encoded != "" {
		p.fact(qEmpty, "it is the hash of an empty file", event.push.Hash == hashOf(nil))
	}
	p.recordPull(qEmpty, "pull of the empty note", s.b.pull(uid), nil)
}

func (p *prober) step6() {
	s := &p.script
	at := now()
	big := version{path: p.name("big.bin"), body: p.randomBody(bigSize - sealSize), ctime: at, mtime: at}
	uid := p.uploadFromA("5 MiB file", big)
	small := version{path: p.name("small.md"), body: p.text("note during a pull"), ctime: at, mtime: at}
	if uid == 0 {
		p.fact(qOrder, "the event comes between two pieces", "inconclusive, the uid of the file is not known")
		p.uploadFromA("note", small)
		return
	}

	w := p.watch(s.a, s.b)
	mark := s.b.request(p.codec.Pull(uid))
	reply := s.b.reply(mark, "pull")
	if reply.number("pieces") > 0 {
		s.b.piece(mark)
	}
	u := s.a.upload(small, "", allPieces)
	pull := s.b.finishPull(mark, reply)
	p.recordPull(qPull, "pull of the file", pull, big.body)
	p.recordUpload("note during the pull", u)
	w.record("note during the pull", small.path, false, u.final())

	event, last, pieces := -1, -1, 0
	for _, f := range s.b.since(mark) {
		switch {
		case f.binary != nil:
			last = f.index
			pieces++
		case f.push != nil && f.push.Path == small.path && event < 0:
			event = f.index
		}
	}
	p.fact(qOrder, "pieces of the pull", pieces)
	switch {
	case event < 0:
		p.fact(qOrder, "the event comes between two pieces", "inconclusive, B received no event")
	case event > last:
		p.fact(qOrder, "the event comes between two pieces", "inconclusive, it came after the last piece")
	default:
		p.fact(qOrder, "the event comes between two pieces", true)
	}
}

func (p *prober) step7() {
	s := &p.script
	p.mu.Lock()
	uid := p.highest + 1_000_000_000
	p.mu.Unlock()
	p.fact(qPull, "uid asked for", uid)
	var d downloaded
	s.b, _ = p.attempt(s.b, "B", qPull, "", func() *frame {
		d = s.b.pull(uid)
		p.fact(qPull, "reply", d.reply)
		p.fact(qPull, "it is an error reply", d.reply.isError())
		return d.reply
	})
}

func (p *prober) step8() {
	s := &p.script
	at := now()
	s.cutOff = p.name("cut-off.bin")
	mark := s.b.mark()
	u := s.a.upload(version{path: s.cutOff, body: p.randomBody(bigSize - sealSize), ctime: at, mtime: at}, "", 1)
	s.a.close()
	p.recordUpload("upload broken off", u)
	p.sleep(p.pace.Abandon)
	isPath := func(f *frame) bool { return f.push != nil && f.push.Path == s.cutOff }
	p.fact(qCancel, fmt.Sprintf("B receives an event for the path within %s", p.pace.Abandon), findFrame(s.b.since(mark), isPath) != nil)

	s.a = p.connect("A", 0, true)
	_, listed := s.a.listing()[s.cutOff]
	p.fact(qCancel, "the path is in a new listing", listed)
	if !listed {
		p.mu.Lock()
		delete(p.remains, s.cutOff)
		p.mu.Unlock()
	}
}

func (p *prober) recordReplay(c *conn, deleted map[string]string) {
	p.fact(qCursor, "ready", c.ready)
	p.fact(qReplay, "events replayed, in order", c.replay)
	p.fact(qOrder, "they are in uid order", inOrder(c.replay))
	events := make(map[string]int)
	tombstones := make(map[string]bool)
	for _, f := range c.replay {
		events[f.push.Path]++
		tombstones[f.push.Path] = tombstones[f.push.Path] || f.push.Deleted
	}
	p.fact(qReplay, "events per path", events)
	for _, path := range slices.Sorted(maps.Keys(deleted)) {
		p.fact(qReplay, "the replay has a tombstone for "+deleted[path], tombstones[path])
	}
}

func (p *prober) step9() {
	s := &p.script
	p.removeFromA("delete of the empty note", s.empty.path, false, s.empty)
	s.a.close()
	s.a = p.connect("A", s.firstCursor, false)
	p.fact(qCursor, "cursor sent", s.firstCursor)
	p.fact(qReplay, "versions of the note uploaded since that cursor", 2)
	p.recordReplay(s.a, map[string]string{s.empty.path: "the empty note"})
	count := 0
	for _, f := range s.a.replay {
		if f.push.Path == s.note.path {
			count++
		}
	}
	p.fact(qReplay, "events for that note", count)
}

func (p *prober) step10() {
	s := &p.script
	p.mu.Lock()
	s.oldCursor = s.b.cursor
	p.mu.Unlock()
	p.fact(qCursor, "cursor of B before this step", s.oldCursor)

	s.folder = p.name("dir")
	w := p.watch(s.a, s.b)
	reply := s.a.createFolder(s.folder)
	p.fact(qPieces, "new folder: reply", reply)
	w.record("new folder", s.folder, false, reply)

	at := now()
	s.source = version{path: s.folder + "/before.md", body: p.text("renamed note, first version"), ctime: at, mtime: at}
	p.uploadFromA("first version", s.source)
	s.source.body, s.source.mtime = p.text("renamed note, second version"), now()
	p.uploadFromA("second version", s.source)

	// The engine sends a ping before the rename and one before the delete.
	s.target = s.source
	s.target.path = s.folder + "/after.md"
	p.pingA()
	w = p.watch(s.a, s.b)
	u := s.a.upload(s.target, s.source.path, allPieces)
	p.recordUpload("rename", u)
	p.fact(qRename, "the server asks for the body", !u.metadata.isOK())
	p.pingA()
	w.record("rename", s.target.path, false, u.final())
	p.fact(qRename, "the server deletes the old path by itself, seen by A", s.a.event(w.fromAt, s.source.path, true))
	p.fact(qRename, "the server deletes the old path by itself, seen by B", s.b.event(w.atBy, s.source.path, true))
	p.fact(qRename, "paths in the folder according to the events", p.existing(s.folder+"/"))
	p.recordHistory(qRenameAPI, "history of the old path", s.source.path)
	p.recordHistory(qRenameAPI, "history of the new path", s.target.path)
}

func (p *prober) pingA() {
	if _, err := p.script.a.ping(); err != nil {
		p.stop(err)
	}
}

// existing returns the paths with a prefix that exist according to all events.
func (p *prober) existing(prefix string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := []string{}
	for path, push := range p.state {
		if strings.HasPrefix(path, prefix) && !push.Deleted {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

func (p *prober) step11() {
	s := &p.script
	p.mu.Lock()
	known := p.state[s.source.path]
	p.mu.Unlock()
	if known != nil && known.Deleted {
		p.fact(qRename, "delete of the old path", "not sent, the server did it already")
	} else {
		p.removeFromA("delete of the old path", s.source.path, false, s.source)
	}
	p.fact(qRename, "paths in the folder according to the events", p.existing(s.folder+"/"))
	p.recordHistory(qRenameAPI, "history of the new path", s.target.path)
	p.recordHistory(qRenameAPI, "history of the old path", s.source.path)
}

func (p *prober) step12() {
	s := &p.script
	p.removeFromA("delete of the note", s.target.path, false, s.target)
	p.removeFromA("delete of the folder", s.folder, true, version{})
	s.b.close()
	s.b = p.connect("B", s.oldCursor, false)
	p.fact(qCursor, "cursor sent", s.oldCursor)
	p.recordReplay(s.b, map[string]string{
		s.source.path: "the old path of the rename",
		s.target.path: "the new path of the rename",
		s.folder:      "the folder",
	})
}

func (p *prober) step13() {
	s := &p.script
	a := s.a
	a.set(func(c *conn) { c.silent, c.mayClose, c.mayRefuse = true, true, true })
	mark := a.mark()
	p.sleep(p.opts.Idle)
	p.fact(qRefused, "seconds without a message from A", p.opts.Idle.Seconds())
	p.fact(qRefused, "frames that the server sent by itself", a.since(mark))
	if reason, closed := a.isClosed(); closed {
		p.fact(qRefused, "the connection", "was closed "+reason)
		return
	}
	outcome, err := a.ping()
	p.fact(qRefused, "a ping after the silence", outcome)
	if err != nil {
		p.stop(err)
	}
	a.set(func(c *conn) { c.silent, c.mayClose, c.mayRefuse = false, false, false })
}

func (p *prober) step14() {
	s := &p.script
	from, other := s.a, s.b
	if _, closed := s.a.isClosed(); closed {
		from, other = s.b, nil
	}
	mark := 0
	if other != nil {
		mark = other.mark()
	}
	for _, path := range p.remaining() {
		p.mu.Lock()
		folder, known := p.remains[path], p.state[path]
		p.mu.Unlock()
		var ctime, mtime int64
		if known != nil {
			ctime, mtime = known.CTime, known.MTime
		}
		at := from.mark()
		reply := from.remove(path, folder, ctime, mtime)
		p.fact(qPieces, "delete of "+path+": reply", reply)
		p.fact(qReplay, "delete of "+path+": echo", from.event(at, path, true) != nil)
		if other != nil {
			p.fact(qReplay, "delete of "+path+": event on "+other.label, other.event(mark, path, true) != nil)
		}
	}

	before := slices.Sorted(maps.Keys(s.firstListing))
	p.compare("events of all connections", before, p.existing(""))
	p.mu.Lock()
	spare := p.totals.Connections < p.limits.Connections
	p.mu.Unlock()
	if !spare {
		s.sameListing = slices.Equal(before, p.existing(""))
		p.fact("", "new listing", "skipped, no connection left")
		return
	}
	if other != nil {
		from.close()
	}
	s.a = p.connect("A", 0, true)
	after := slices.Sorted(maps.Keys(s.a.listing()))
	p.fact(qCursor, "ready of the new listing", s.a.ready)
	s.sameListing = p.compare("a new listing", before, after)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, path := range after {
		if strings.HasPrefix(path, PathPrefix+s.id) {
			p.remains[path] = false
		}
	}
}

func (p *prober) compare(name string, before []string, after []string) bool {
	missing := func(from []string, in []string) []string {
		out := []string{}
		for _, path := range from {
			if !slices.Contains(in, path) {
				out = append(out, path)
			}
		}
		return out
	}
	same := slices.Equal(before, after)
	p.fact("", name+": the same paths as in step 1", same)
	if !same {
		p.fact("", name+": paths that are new", missing(after, before))
		p.fact("", name+": paths that are gone", missing(before, after))
	}
	return same
}
