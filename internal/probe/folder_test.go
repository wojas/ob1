package probe

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/testserver"
	"github.com/wojas/ob1/internal/userstore"
	"github.com/wojas/ob1/internal/vaultstore"
)

func TestFolderProbe(t *testing.T) {
	if want := (limits{2, 20, 4 << 10, 3 * time.Minute}); folderLimits != want {
		t.Fatalf("limits %+v", folderLimits)
	}
	for _, tc := range []struct {
		name string
		// fault is for the delete of the folder that has the note in it.
		fault    func(server *testserver.Server, folder string) testserver.Fault
		messages int
		refused  bool
		folder   bool // in the new listing
		note     bool
		events   [2]bool // of the delete of the folder, and of the note
	}{
		{"only the folder", nil, 7, false, false, true, [2]bool{true, false}},
		{"also the note", func(server *testserver.Server, folder string) testserver.Fault {
			return testserver.Fault{Before: func() { _ = server.DeleteFile(folder + "/note.md") }}
		}, 6, false, false, false, [2]bool{true, true}},
		{"refused", func(*testserver.Server, string) testserver.Fault {
			return testserver.Fault{Reply: `{"err":"not empty"}`}
		}, 8, true, true, true, [2]bool{false, false}},
		{"connection closed", func(*testserver.Server, string) testserver.Fault {
			return testserver.Fault{Drop: true}
		}, 8, true, true, true, [2]bool{false, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newServer(t, testserver.Options{InitialFiles: otherFiles})
			before := server.Contents()
			first := true
			server.SetHook(func(ev testserver.Event) testserver.Fault {
				if ev.Op == "push" && ev.Deleted && strings.HasSuffix(ev.Path, "-folder") && first {
					first = false
					if tc.fault != nil {
						return tc.fault(server, ev.Path)
					}
				}
				return testserver.Fault{}
			})
			opts, _ := newOptions(server)
			opts.Limits, opts.Idle = folderLimits, 0
			report, err := runFolder(t.Context(), opts)
			must(t, err)
			if !maps.Equal(server.Contents(), before) {
				t.Fatalf("the vault has changed: %q", server.Contents())
			}
			if report.Stopped != "" || len(report.Remaining) != 0 || len(report.Unexpected) != 0 {
				t.Fatalf("not a clean run: %+v", report)
			}
			if got := report.Totals; got.Connections != 2 || got.MessagesSent != tc.messages || got.BytesSent != 1024+sealSize {
				t.Errorf("totals %+v", got)
			}
			for _, want := range []struct {
				step  int
				what  string
				value bool
			}{
				{3, "the server refuses it", tc.refused},
				{3, "an event says that the folder is deleted", tc.events[0]},
				{3, "an event says that the note is deleted", tc.events[1]},
				{4, "the folder is in a new listing", tc.folder},
				{4, "the note is in a new listing", tc.note},
			} {
				if got := fact(t, report, want.step, want.what); got != want.value {
					t.Errorf("%s: %v, want %v", want.what, got, want.value)
				}
			}
			if text := report.markdown(); strings.Contains(text, "step 13") || !strings.Contains(text, "## Step 5:") {
				t.Errorf("report:\n%s", text)
			}
		})
	}
}

func TestFolderCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	store, err := userstore.NewDefault()
	must(t, err)
	execute := func(server *testserver.Server, name string) error {
		must(t, store.Save(userstore.UserState{Token: server.Token()}))
		vault := filepath.Join(dir, name)
		must(t, vaultstore.NewInDir(vault).Save(server.VaultState("probe-test")))
		command := newCommand(defaultLimits, fastPace)
		command.SetErr(writerFunc(func([]byte) {}))
		command.SetArgs([]string{"folder", vault, "--transcript", vault + ".jsonl", "--report", vault + ".md"})
		return command.ExecuteContext(t.Context())
	}

	other := newServer(t, testserver.Options{VaultName: "Notes"})
	if err := execute(other, "notes"); err == nil || !strings.Contains(err.Error(), "only works on a vault") {
		t.Fatalf("another vault: %v", err)
	}
	if accepted, _ := other.Connections(); accepted != 0 {
		t.Fatal("another vault was contacted")
	}

	server := newServer(t, testserver.Options{})
	must(t, execute(server, "test"))
	for _, name := range []string{"test.jsonl", "test.md", "test.json"} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Size() == 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := execute(server, "test"); err == nil {
		t.Error("the files of the first run were replaced")
	}
	if accepted, _ := server.Connections(); accepted != 2 {
		t.Errorf("%d connections", accepted)
	}
}
