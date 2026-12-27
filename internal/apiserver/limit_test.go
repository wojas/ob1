package apiserver

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
)

func (h *apiHarness) limitWrites(readOnly bool, folders ...string) {
	h.t.Helper()
	limit, err := NewWriteLimit(readOnly, folders)
	requireNoError(h.t, err)
	h.stop()
	h.limit = limit
	requireNoError(h.t, h.start())
}

// This has to hold for every endpoint that is ever added.
func TestEveryWriteRouteIsLimited(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "in/b.md": []byte("beta")})
	for _, readOnly := range []bool{true, false} {
		hint := "read-only by configuration"
		if readOnly {
			h.limitWrites(true)
		} else {
			h.limitWrites(false, "in")
			hint = `\"in/\"`
		}
		h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
			if ev.Op == "push" {
				t.Errorf("a change of %s was sent", ev.Path)
			}
			return testserver.Fault{}
		})
		covered := 0
		for _, route := range routes {
			for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodPatch, "OTHER"} {
				path := route.path
				if route.below {
					path += "/a.md"
				}
				body := `{"from": "in/b.md", "to": "b.md"}`
				if route.path == "/api/properties" {
					body = `{"path": "a.md", "set": {"x": 1}}`
				}
				resp := h.requestWithHeaders(method, path, strings.NewReader(body), map[string]string{
					"Authorization": "Bearer " + testAPIToken, "If-Match": etagOf("beta"),
				})
				if !slices.Contains(route.methods, method) {
					resp.require(t, http.StatusMethodNotAllowed)
					continue
				}
				covered++
				resp.require(t, http.StatusForbidden, hint)
			}
		}
		if covered < 6 { // PUT, DELETE, append, edit, properties, rename
			t.Fatalf("only %d write routes", covered)
		}
		h.remote.SetHook(nil)
		h.requireContents(map[string]string{"a.md": "alpha", "in/b.md": "beta"})
	}
}

func TestWritesInsideTheAllowedFolders(t *testing.T) {
	const nfc, nfd = "caf\u00e9", "cafe\u0301"
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "in/b.md": []byte("beta")})
	if writes := h.status().Writes; writes != "all" {
		t.Fatalf("writes %v", writes)
	}
	h.limitWrites(true)
	if writes := h.status().Writes; writes != "none" || !h.manager.WriteLimit().ReadOnly() {
		t.Fatalf("writes %v", writes)
	}
	h.get("a.md").require(t, http.StatusOK, "alpha")

	h.limitWrites(false, "in", "deep/er/", nfd, "in")
	if writes := fmt.Sprint(h.status().Writes); writes != fmt.Sprint([]string{"in", "deep/er", nfd}) {
		t.Fatalf("writes %v", writes)
	}
	h.put("in/new.md", "1", nil).require(t, http.StatusOK)
	h.put("deep/er/new.md", "2", nil).require(t, http.StatusOK)
	h.put("caf%C3%A9/new.md", "3", nil).require(t, http.StatusOK)
	h.post("/api/append/in/b.md", "more").require(t, http.StatusOK)
	h.edit("in/b.md", "more", "less").require(t, http.StatusOK)
	h.rename("in/new.md", "deep/er/moved.md", etagOf("1")).require(t, http.StatusOK)
	h.delete("in/b.md", etagOf("beta\nless")).require(t, http.StatusNoContent)
	for _, path := range []string{"in", "inside/a.md", "In/a.md", "deep/a.md", "deep/er2/a.md", "x/in/a.md", "a.md"} {
		h.put(path, "x", nil).require(t, http.StatusForbidden, `\"in/\", \"deep/er/\"`)
		h.edit(path, "alpha", "x").require(t, http.StatusForbidden, `\"in/\", \"deep/er/\"`)
	}
	h.put("in/../a.md", "x", nil).require(t, http.StatusBadRequest)
	h.put("in%2F..%2Fa.md", "x", nil).require(t, http.StatusBadRequest)
	h.edit("in/../a.md", "alpha", "x").require(t, http.StatusBadRequest)
	h.delete("a.md", "").require(t, http.StatusForbidden) // and not 428
	h.rename("a.md", "in/a.md", etagOf("alpha")).require(t, http.StatusForbidden)
	h.rename("deep/er/new.md", "a2.md", "").require(t, http.StatusForbidden)
	h.requireContents(map[string]string{"a.md": "alpha", "deep/er/new.md": "2", "deep/er/moved.md": "1", nfc + "/new.md": "3"})
}

// Deleting an empty folder needs no ETag, so the limit is all that protects one.
func TestFolderDeletesAreLimited(t *testing.T) {
	folders := []string{"in", "in/sub", "in2", "out", "deep", "deep/er", "deep/er/sub"}
	files := make(map[string][]byte)
	for _, folder := range folders {
		files[folder+"/a.md"] = []byte("x")
	}
	h := newAPIHarness(t, files)
	for name := range files {
		h.delete(name, etagOf("x")).require(t, http.StatusNoContent)
	}
	requireFolders := func(want ...string) {
		t.Helper()
		for _, folder := range folders {
			if _, there := h.remote.Contents()[folder+"/"]; there != slices.Contains(want, folder) {
				t.Fatalf("%s: %v, want only %v", folder, there, want)
			}
		}
	}

	h.limitWrites(true)
	for _, folder := range folders {
		h.delete(folder, "").require(t, http.StatusForbidden, "read-only")
	}
	requireFolders(folders...)

	h.limitWrites(false, "in", "deep/er")
	h.delete("in/sub", "").require(t, http.StatusNoContent)
	h.delete("deep/er/sub", "").require(t, http.StatusNoContent)
	// They are empty now, but the allowed folders themselves stay.
	for _, folder := range []string{"in", "in/", "%69n", "in2", "out", "deep", "deep/er"} {
		h.delete(folder, "").require(t, http.StatusForbidden, `\"in/\"`)
	}
	requireFolders("in", "in2", "out", "deep", "deep/er")
	h.requireContents(map[string]string{})
}

// The engine refuses what an endpoint forgets.
func TestEngineChecksTheLimit(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{"a.md": []byte("alpha"), "in/b.md": []byte("beta")})
	h.limitWrites(false, "in")
	engine, ctx := h.manager.engine, t.Context()
	anything := func(*syncengine.Version) error { return nil }
	_, put := engine.Put(ctx, "a.md", nil, anything)
	_, appended := engine.Append(ctx, "a.md", []byte("x"), syncengine.AppendOptions{}, anything)
	_, out := engine.Rename(ctx, "in/b.md", "b.md", false, anything)
	_, in := engine.Rename(ctx, "a.md", "in/a.md", false, anything)
	_, deleted := engine.Delete(ctx, "a.md", anything)
	errs := []error{put, appended, out, in, deleted, engine.DeleteFolder(ctx, "out"), engine.DeleteFolder(ctx, "in")}
	for i, err := range errs {
		if httpErr, ok := err.(httpError); !ok || httpErr.status != http.StatusForbidden {
			t.Errorf("%d: %v", i, err)
		}
	}
	h.requireContents(map[string]string{"a.md": "alpha", "in/b.md": "beta"})
}
