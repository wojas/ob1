package syncengine

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"time"
)

// slowAfter is how many connections in a row may end early before the waits get longer
// than RetryMax.
const slowAfter = 10

// budget decides when the next connection may be opened. What it needs to know is kept
// in a file, so that a program that crashes and is restarted over and over cannot open
// more connections than one that keeps running.
type budget struct {
	max    int
	window time.Duration
	file   string

	retryMin, retryMax, slowMax time.Duration // see Config
	pauseMax                    time.Duration

	history
}

// history is the contents of the file.
type history struct {
	Opened []time.Time `json:"opened"` // within the window, and the last one
	// Early counts the connections since the last one that reached StableAfter.
	Early int `json:"early"`
	// NotBefore is set if the server asked to wait.
	NotBefore time.Time `json:"not_before,omitzero"`
}

// load reads the file. The result says that it has times that cannot be true, so that it
// should be written again: otherwise every start would wait from the beginning.
func (b *budget) load(now time.Time) (wrong bool) {
	body, err := os.ReadFile(b.file)
	if err != nil {
		return false
	}
	var saved history
	if json.Unmarshal(body, &saved) != nil {
		saved = history{}
		if json.Unmarshal(body, &saved.Opened) != nil { // the whole file in earlier versions
			return false
		}
	}
	saved.Early = max(saved.Early, 0)
	b.history = saved
	return b.expire(now)
}

// snapshot is a copy of the history that does not change.
func (b *budget) snapshot() history {
	h := b.history
	h.Opened = slices.Clone(h.Opened)
	return h
}

// expire forgets what is too old to matter. The clock can have been set back since a time
// was recorded. Such a time counts as now: to forget it would allow too many connections,
// and to believe it would mean to wait until the clock is there again.
func (b *budget) expire(now time.Time) (wrong bool) {
	for i, at := range b.Opened {
		if at.After(now) {
			b.Opened[i], wrong = now, true
		}
	}
	for len(b.Opened) > 1 && now.Sub(b.Opened[0]) >= b.window {
		b.Opened = b.Opened[1:]
	}
	if limit := now.Add(b.pauseMax); b.NotBefore.After(limit) {
		b.NotBefore, wrong = limit, true
	}
	return wrong
}

// used returns the number of connections in the window.
func (b *budget) used(now time.Time) int {
	b.expire(now)
	if len(b.Opened) == 1 && now.Sub(b.Opened[0]) >= b.window {
		return 0
	}
	return len(b.Opened)
}

// delay returns how long to wait after a connection that was not refused has ended.
func (b *budget) delay() time.Duration {
	if b.Early <= slowAfter {
		return retryDelay(b.Early, b.retryMin, b.retryMax)
	}
	return retryDelay(b.Early-slowAfter+1, b.retryMax, b.slowMax)
}

// wait returns how long to wait until a connection may be opened, and why. exhausted says
// that it is because of the maximum in the window.
func (b *budget) wait(now time.Time) (wait time.Duration, reason string, exhausted bool) {
	if b.used(now) >= b.max {
		wait = b.Opened[len(b.Opened)-b.max].Add(b.window).Sub(now)
		reason, exhausted = fmt.Sprintf("%d connections were opened within %s", b.max, b.window), true
	}
	// In one run, the wait after the end of a connection covers this. After a restart, only
	// the time when it was opened is known.
	if b.Early > slowAfter && len(b.Opened) != 0 {
		if slow := b.Opened[len(b.Opened)-1].Add(b.delay()).Sub(now); slow > wait {
			wait, reason, exhausted = slow, b.slowReason(), false
		}
	}
	if asked := b.NotBefore.Sub(now); asked > wait {
		wait, reason, exhausted = asked, "the server asked to wait", false
	}
	return wait, reason, exhausted
}

// slowReason is empty as long as the waits are the usual ones.
func (b *budget) slowReason() string {
	if b.Early <= slowAfter {
		return ""
	}
	return fmt.Sprintf("the last %d connections failed or ended early", b.Early)
}

// take counts a connection that is about to be opened. It must be saved before that.
// The result is the history before that.
func (b *budget) take(now time.Time) (before history) {
	before = b.snapshot()
	b.Opened = append(b.Opened, now)
	b.Early++
	return before
}

// save writes the file.
func (h history) save(file string) error {
	body, err := json.Marshal(h)
	if err != nil {
		return err
	}
	return replaceFile(file, body)
}
