package apiserver

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestActionLogRotation(t *testing.T) {
	dir := t.TempDir()
	limits := LogLimits{MaxBytes: 100, MaxFiles: 3, MaxAge: time.Hour}
	line := func(i int) string { return fmt.Sprintf("%039d\n", i) }
	written := 0
	write := func(l *logFile, n int) {
		t.Helper()
		for range n {
			if _, err := l.Write([]byte(line(written))); err != nil {
				t.Fatal(err)
			}
			written++
		}
	}
	files := func(l *logFile) []string {
		t.Helper()
		names, err := l.names()
		if err != nil {
			t.Fatal(err)
		}
		return names
	}
	open := func() *logFile {
		t.Helper()
		l, err := openLogFile(dir, limits)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	unrelated := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(unrelated, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	l := open()
	write(l, 9) // two lines per file, so in the fifth one
	all := ""
	names := files(l)
	for _, name := range names {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Size() > limits.MaxBytes || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", name, info, err)
		}
		body, _ := os.ReadFile(filepath.Join(dir, name))
		all += string(body)
	}
	if want := line(4) + line(5) + line(6) + line(7) + line(8); len(names) != 3 || all != want {
		t.Fatalf("%d files with\n%s", len(names), all)
	}

	// A restart continues the last file.
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l = open()
	write(l, 1)
	if got := files(l); strings.Join(got, " ") != strings.Join(names, " ") {
		t.Fatalf("files after a restart %v, before %v", got, names)
	}

	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, names[0]), old, old); err != nil {
		t.Fatal(err)
	}
	l.pruned = time.Now().Add(-25 * time.Hour)
	l.limits.MaxBytes = 1000
	write(l, 1)
	if got := files(l); len(got) != 2 || got[0] != names[1] {
		t.Fatalf("files %v, want %v without the oldest", got, names)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}
