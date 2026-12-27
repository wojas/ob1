package probe

import (
	"context"
	"time"
)

// The script of "ob1-probe folder": what the server does when a folder is deleted that has
// a note in it. The API can cause that if another device adds the note at the same moment.

var folderLimits = limits{
	Connections: 2,
	Messages:    20,
	UploadBytes: 4 << 10,
	Duration:    3 * time.Minute,
}

var folderSteps []step

func init() {
	folderSteps = []step{
		{"Connect A with initial:true", "A1", (*prober).folderStep1},
		{"A creates a folder and uploads a 1 KB note into it", "", (*prober).folderStep2},
		{"A deletes the folder, but not the note", "", (*prober).folderStep3},
		{"Connect B with initial:true, for a new listing", "B1", (*prober).folderStep4},
		{"Delete what is left, the note first", "", (*prober).folderStep5},
	}
}

func runFolder(ctx context.Context, opts options) (*Report, error) {
	return runScript(ctx, opts, folderSteps, func(*script) error { return nil })
}

func (p *prober) folderStep1() {
	s := &p.script
	s.a = p.connect("A", 0, true)
	p.fact(qReplay, "events before ready", len(s.a.replay))
	s.folder = p.name("folder")
	at := now()
	s.note = version{path: s.folder + "/note.md", body: p.text("note in a folder"), ctime: at, mtime: at}
}

func (p *prober) folderStep2() {
	s := &p.script
	mark := s.a.mark()
	p.fact(qFolder, "new folder: reply", s.a.createFolder(s.folder))
	p.fact(qFolder, "new folder: event", s.a.event(mark, s.folder, false))
	mark = s.a.mark()
	p.recordUpload("note", s.a.upload(s.note, "", allPieces))
	p.fact(qFolder, "note: event", s.a.event(mark, s.note.path, false))
}

func (p *prober) folderStep3() {
	s := &p.script
	s.a.set(func(c *conn) { c.mayRefuse, c.mayClose = true, true })
	mark := s.a.mark()
	reply := s.a.remove(s.folder, true, 0, 0)
	p.fact(qFolder, "delete of the folder: reply", reply)
	p.fact(qFolder, "the server refuses it", reply.refused())
	// Everything that comes, also if the server deletes the note a bit later.
	p.sleep(p.pace.Settle)
	p.fact(qFolder, "all frames on "+s.a.label+" since the delete, in order", s.a.since(mark))
	p.fact(qFolder, "an event says that the folder is deleted", s.a.event(mark, s.folder, true) != nil)
	p.fact(qFolder, "an event says that the note is deleted", s.a.event(mark, s.note.path, true) != nil)
	s.a.set(func(c *conn) { c.mayRefuse, c.mayClose = false, false })
}

func (p *prober) folderStep4() {
	s := &p.script
	s.b = p.connect("B", 0, true)
	listing := s.b.listing()
	left := make(map[string]bool)
	for path, isFolder := range map[string]bool{s.folder: true, s.note.path: false} {
		if _, listed := listing[path]; listed {
			left[path] = isFolder
		}
	}
	_, folder := left[s.folder]
	_, note := left[s.note.path]
	p.fact(qFolder, "the folder is in a new listing", folder)
	p.fact(qFolder, "the note is in a new listing", note)
	p.mu.Lock()
	p.remains = left
	p.mu.Unlock()
}

func (p *prober) folderStep5() {
	s := &p.script
	from, other := s.b, s.a
	if _, closed := s.a.isClosed(); closed {
		other = nil
	}
	paths := p.remaining()
	p.fact(qFolder, "paths to delete", paths)
	for _, path := range paths {
		var v version
		if path == s.note.path {
			v = s.note
		}
		mark, seen := from.mark(), 0
		if other != nil {
			seen = other.mark()
		}
		p.fact(qFolder, "delete of "+path+": reply", from.remove(path, path == s.folder, v.ctime, v.mtime))
		p.fact(qFolder, "delete of "+path+": echo", from.event(mark, path, true) != nil)
		if other != nil {
			p.fact(qFolder, "delete of "+path+": event on "+other.label, other.event(seen, path, true) != nil)
		}
	}
}
