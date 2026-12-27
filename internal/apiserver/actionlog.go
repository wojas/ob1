package apiserver

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// LogLimits says how much of the action log is kept. Zero values mean the
// defaults.
type LogLimits struct {
	MaxBytes int64         // start another file at this size (10 MiB)
	MaxFiles int           // including the current one (10)
	MaxAge   time.Duration // since the last line in the file (30 days)
}

func (l LogLimits) withDefaults() LogLimits {
	if l.MaxBytes <= 0 {
		l.MaxBytes = 10 << 20
	}
	if l.MaxFiles <= 0 {
		l.MaxFiles = 10
	}
	if l.MaxAge <= 0 {
		l.MaxAge = 30 * 24 * time.Hour
	}
	return l
}

const (
	logPrefix = "actions-"
	logSuffix = ".jsonl"
)

// logFile is a log that continues in a new file when the current one is full,
// and deletes the oldest files. Their names sort by age.
type logFile struct {
	dir    string
	limits LogLimits

	mu     sync.Mutex
	file   *os.File
	size   int64
	pruned time.Time
}

// openLogFile continues the newest file if it has room, so that a program that
// is restarted over and over does not push out the older files.
func openLogFile(dir string, limits LogLimits) (*logFile, error) {
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return nil, fmt.Errorf("create api cache logs directory: %w", err)
	}
	l := &logFile{dir: dir, limits: limits.withDefaults()}
	names, err := l.names()
	if err != nil {
		return nil, err
	}
	if len(names) != 0 {
		name := filepath.Join(dir, names[len(names)-1])
		if info, err := os.Lstat(name); err == nil && info.Mode().IsRegular() && info.Size() < l.limits.MaxBytes {
			if file, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, filePerm); err == nil {
				l.file, l.size = file, info.Size()
			}
		}
	}
	if l.file == nil {
		if err := l.next(); err != nil {
			return nil, err
		}
	}
	l.prune()
	return l, nil
}

func (l *logFile) Name() string { return l.file.Name() }

// Write adds one line, or more.
func (l *logFile) Write(body []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return 0, os.ErrClosed
	}
	if l.size > 0 && l.size+int64(len(body)) > l.limits.MaxBytes {
		// If this fails, for example because the disk is full, a file that is too
		// large is better than no log.
		if err := l.next(); err == nil {
			l.prune()
		}
	}
	if time.Since(l.pruned) > 24*time.Hour {
		l.prune()
	}
	n, err := l.file.Write(body)
	l.size += int64(n)
	return n, err
}

func (l *logFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

func (l *logFile) next() error {
	name := logPrefix + time.Now().UTC().Format("20060102T150405.000000000Z") + logSuffix
	file, err := os.OpenFile(filepath.Join(l.dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
	if err != nil {
		return fmt.Errorf("create api action log: %w", err)
	}
	if l.file != nil {
		_ = l.file.Close()
	}
	l.file, l.size = file, 0
	return nil
}

func (l *logFile) names() ([]string, error) {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return nil, fmt.Errorf("list api action logs: %w", err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), logPrefix) && strings.HasSuffix(entry.Name(), logSuffix) {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}

// prune deletes what is over the limits, except the current file. What cannot be
// deleted now is tried again the next time.
func (l *logFile) prune() {
	l.pruned = time.Now()
	names, err := l.names()
	if err != nil {
		return
	}
	names = slices.DeleteFunc(names, func(name string) bool { return name == filepath.Base(l.file.Name()) })
	for i, name := range names {
		name = filepath.Join(l.dir, name)
		info, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if i < len(names)-(l.limits.MaxFiles-1) || err == nil && time.Since(info.ModTime()) > l.limits.MaxAge {
			_ = os.Remove(name)
		}
	}
}
