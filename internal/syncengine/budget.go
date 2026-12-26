package syncengine

import (
	"encoding/json"
	"os"
	"time"
)

// budget limits how many connections are opened in a rolling window. It is kept
// in a file, so that a program that crashes and is restarted over and over
// cannot exceed it either.
type budget struct {
	max    int
	window time.Duration
	file   string
	opened []time.Time
}

func (b *budget) load(now time.Time) {
	var opened []time.Time
	body, err := os.ReadFile(b.file)
	if err != nil || json.Unmarshal(body, &opened) != nil {
		return
	}
	for _, at := range opened {
		// Ignore what a clock that was wrong has left in the future.
		if !at.After(now) {
			b.opened = append(b.opened, at)
		}
	}
	b.expire(now)
}

func (b *budget) expire(now time.Time) {
	for len(b.opened) > 0 && now.Sub(b.opened[0]) >= b.window {
		b.opened = b.opened[1:]
	}
}

// wait returns how long to wait until a connection may be opened.
func (b *budget) wait(now time.Time) time.Duration {
	b.expire(now)
	if len(b.opened) < b.max {
		return 0
	}
	return b.opened[len(b.opened)-b.max].Add(b.window).Sub(now)
}

// take counts a connection that is about to be opened. The result is for save,
// which can be called without a lock.
func (b *budget) take(now time.Time) []time.Time {
	b.opened = append(b.opened, now)
	return append([]time.Time(nil), b.opened...)
}

func (b *budget) save(opened []time.Time) error {
	body, err := json.Marshal(opened)
	if err != nil {
		return err
	}
	return replaceFile(b.file, body)
}
