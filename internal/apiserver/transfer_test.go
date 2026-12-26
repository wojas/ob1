package apiserver

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
)

const pdf = "%PDF-1.7\n\xff\x00\xfe binary"

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// transferHarness fails every test in which a token gets into a log or the status.
type transferHarness struct {
	*apiHarness
	server *Server
	log    *syncBuffer
	c      *mcpClient
	tokens []string
}

func newTransferHarness(t *testing.T, files map[string][]byte) *transferHarness {
	t.Helper()
	h := &transferHarness{apiHarness: newAPIHarness(t, files), log: &syncBuffer{}}
	h.logger = slog.New(slog.NewTextHandler(h.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.limitTransfers(WriteLimit{})
	t.Cleanup(func() {
		all := h.log.String()
		logs, _ := filepath.Glob(filepath.Join(h.root, ".ob1", "api-cache", "logs", "*"))
		if len(logs) == 0 || all == "" {
			t.Error("there is no log to look at")
		}
		for _, name := range append(logs, filepath.Join(h.root, ".ob1", "api-cache", "index.json")) {
			body, err := os.ReadFile(name)
			if err != nil {
				t.Error(err)
			}
			all += string(body)
		}
		status, err := json.Marshal(h.manager.Report()) // the body of GET /api/status
		if err != nil {
			t.Error(err)
		}
		all += string(status)
		for _, token := range h.tokens {
			if strings.Contains(strings.ToUpper(all), strings.ToUpper(token)) {
				t.Errorf("a token is in a log or in the status")
			}
		}
	})
	return h
}

// limitTransfers starts the API again, with the log of the test.
func (h *transferHarness) limitTransfers(limit WriteLimit) {
	h.t.Helper()
	h.stop()
	h.startLimited(limit)
	h.sync()
}

func (h *transferHarness) startLimited(limit WriteLimit) {
	h.t.Helper()
	h.limit = limit
	requireNoError(h.t, h.startOffline())
	h.httpServer.Close()
	h.server = NewServer(testAPIToken, h.manager, h.logger)
	h.httpServer = httptest.NewUnstartedServer(h.server.Handler())
	h.httpServer.Config.ErrorLog = slog.NewLogLogger(h.logger.Handler(), slog.LevelError)
	h.httpServer.Start()
	started := h.httpServer
	h.t.Cleanup(started.Close)
	h.c = h.mcp()
}

type issued struct {
	text, url, command string
}

// labelled returns the rest of every line of a result that begins with a label.
func labelled(text string, label string) []string {
	var values []string
	for _, line := range strings.Split(text, "\n") {
		if value, ok := strings.CutPrefix(line, label+": "); ok {
			values = append(values, value)
		}
	}
	return values
}

func (h *transferHarness) issue(tool string, in args) issued {
	h.t.Helper()
	result := h.c.call(tool, in)
	out := issued{text: resultText(result)}
	if result.IsError {
		h.t.Fatalf("%s %v: %s", tool, in, out.text)
	}
	for _, match := range regexp.MustCompile(`/transfer/([^/]+)/`).FindAllStringSubmatch(out.text, -1) {
		h.tokens = append(h.tokens, match[1])
	}
	urls, commands := labelled(out.text, "url"), labelled(out.text, "command")
	if len(urls) == 0 || len(urls) != len(commands) {
		h.t.Fatalf("%s %v: %s", tool, in, out.text)
	}
	for i, url := range urls {
		if !strings.Contains(commands[i], " "+shellQuote(url)) {
			h.t.Errorf("another URL than %s in %s", url, commands[i])
		}
	}
	out.url, out.command = urls[0], commands[0]
	return out
}

func (h *transferHarness) download(in args) issued {
	h.t.Helper()
	return h.issue("get_download_url", in)
}

func (h *transferHarness) upload(path string, version string) string {
	h.t.Helper()
	in := args{"path": path}
	if version != "" {
		in["version"] = version
	}
	return h.issue("get_upload_url", in).url
}

// do has no bearer token, and hides none that it finds in a reply.
func (h *transferHarness) do(method string, url string, body io.Reader, headers ...string) apiResponse {
	h.t.Helper()
	req, err := http.NewRequest(method, url, body)
	requireNoError(h.t, err)
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	requireNoError(h.t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	requireNoError(h.t, err)
	out := apiResponse{status: resp.StatusCode, header: resp.Header, body: string(got)}
	if resp.StatusCode >= 400 {
		for _, token := range h.tokens {
			if strings.Contains(out.body, token) {
				h.t.Errorf("a token is in an error: %s", out.body)
			}
		}
		if restWords.MatchString(out.body) || strings.Contains(out.body, h.root) || strings.Contains(out.body, "mirror") {
			h.t.Errorf("not for an agent: %s", out.body)
		}
	}
	return out
}

func (h *transferHarness) putBody(url string, body string) apiResponse {
	h.t.Helper()
	return h.do(http.MethodPut, url, strings.NewReader(body))
}

func TestDownload(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"docs/Mein Bericht \u00fc.pdf": []byte(pdf), "a.md": []byte("alpha"), "empty.bin": {}, "gone.pdf": []byte(pdf), "bad.pdf": []byte(pdf)})
	const name = "docs/Mein Bericht \u00fc.pdf"
	got := h.download(args{"paths": []string{name}})
	for _, part := range []string{"path: " + name, "version: " + etagOf(pdf), "type: application/pdf", fmt.Sprintf("size: %d bytes", len(pdf)), "within 10 minutes", "never put it in a note, a message or a file", "call get_download_url again", "copy for reading"} {
		if !strings.Contains(got.text, part) {
			t.Errorf("no %q in %s", part, got.text)
		}
	}
	if want := "curl -fsS -o 'Mein Bericht \u00fc.pdf' '" + got.url + "'"; got.command != want || !strings.HasPrefix(got.url, h.httpServer.URL+"/transfer/") {
		t.Fatalf("command %s", got.command)
	}
	for range 2 { // it can be used again
		resp := h.do(http.MethodGet, got.url, nil)
		if resp.status != http.StatusOK || resp.body != pdf {
			t.Fatalf("%d %q", resp.status, resp.body)
		}
		for key, want := range map[string]string{"Content-Type": "application/pdf", "Content-Length": fmt.Sprint(len(pdf)), "X-Ob1-ETag": etagOf(pdf), "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff"} {
			if resp.header.Get(key) != want {
				t.Errorf("%s is %q", key, resp.header.Get(key))
			}
		}
		if kind := resp.header.Get("Content-Disposition"); !strings.HasPrefix(kind, "attachment; filename*=utf-8''Mein%20Bericht%20%C3%BC.pdf") {
			t.Errorf("disposition %q", kind)
		}
	}
	if head := h.do(http.MethodHead, got.url, nil); head.status != http.StatusOK || head.body != "" || head.header.Get("Content-Length") != fmt.Sprint(len(pdf)) || head.header.Get("X-Ob1-ETag") != etagOf(pdf) {
		t.Fatalf("HEAD %+v", head)
	}
	for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodOptions} {
		resp := h.do(method, got.url, strings.NewReader("x"))
		resp.require(t, http.StatusMethodNotAllowed, "only for a download", "get_upload_url")
		if resp.header.Get("Allow") != "GET, HEAD" {
			t.Errorf("Allow %q", resp.header.Get("Allow"))
		}
	}
	h.do(http.MethodGet, got.url, nil, "Range", "bytes=0-3").require(t, http.StatusRequestedRangeNotSatisfiable, "complete")
	if resp := h.do(http.MethodGet, h.download(args{"paths": []string{"empty.bin"}}).url, nil); resp.status != http.StatusOK || resp.body != "" {
		t.Fatalf("empty: %+v", resp)
	}

	// Another version, no file, and a copy that something else has changed.
	requireNoError(t, h.remote.SetFileBody(name, []byte("%PDF new")))
	gone, bad := h.download(args{"paths": []string{"gone.pdf"}}).url, h.download(args{"paths": []string{"bad.pdf"}}).url
	requireNoError(t, h.remote.DeleteFile("gone.pdf"))
	h.sync()
	h.do(http.MethodGet, got.url, nil).require(t, http.StatusConflict, "has changed", "get_download_url again")
	h.do(http.MethodGet, gone, nil).require(t, http.StatusConflict, "not there any more", "get_download_url again")
	h.remote.SetHook(faultOn("pull", "bad.pdf", testserver.Fault{Reply: `{"err":"boom"}`}))
	h.tamper("bad.pdf", "other")
	if resp := h.do(http.MethodGet, bad, nil); resp.status != http.StatusServiceUnavailable || resp.header.Get("Retry-After") == "" {
		t.Fatalf("%+v", resp)
	}

	// Without a tool for that, there is no way to the content of a.md.
	h.do(http.MethodGet, strings.Replace(got.url, "Mein", "Dein", 1), nil).require(t, http.StatusNotFound)
	h.do(http.MethodGet, got.url+"/../../../api/notes/a.md", nil).require(t, http.StatusNotFound)
	c := h.c
	c.refused("get_download_url", args{}, "paths or folder is required")
	c.refused("get_download_url", args{"paths": []string{"a.md"}, "glob": "*.pdf"}, "glob needs folder")
	c.refused("get_download_url", args{"paths": []string{"a.md", "none.pdf", "no.png"}}, `not in the vault: "none.pdf", "no.png"`, "find_notes")
	c.refused("get_download_url", args{"paths": []string{"a.md", "docs"}}, `"docs" is a folder`)
	c.refused("get_download_url", args{"paths": []string{"a.md", "x/.OB1/auth.json"}}, `.OB1/auth.json`, "not allowed")
	c.refused("get_download_url", args{"folder": ".ob1"}, "not allowed")
	c.refused("get_download_url", args{"folder": "none"}, "folder does not exist")
	c.refused("get_download_url", args{"folder": "a.md"}, "path is a file")
	c.refused("get_download_url", args{"folder": "/", "glob": "*.xyz"}, "no file matches", "find_notes")
	c.refused("get_download_url", args{"folder": "/", "glob": "[a"}, "invalid glob")
}

// The vault lists files that the server has no copy of yet: one that is being downloaded, one
// that waits after a failure, and a large one whose download ended the program.
func TestDownloadBeforeTheServerHasTheFile(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"in/a.pdf": []byte(pdf)})
	h.stop()
	h.configure = func(cfg *syncengine.Config) {
		cfg.FileRetryMin, cfg.FileRetryMax, cfg.IndexInterval = time.Hour, time.Hour, 5*time.Millisecond
	}
	requireNoError(t, h.start())
	const large = 8 << 20
	var mu sync.Mutex
	silent := "in/large.bin"
	pulled := make(chan string, 10)
	h.remote.SetHook(func(ev testserver.Event) testserver.Fault {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case ev.Op != "pull":
			return testserver.Fault{}
		case ev.Path == silent:
			pulled <- ev.Path
			return testserver.Fault{Silent: true}
		case ev.Path == "in/failed.pdf":
			return testserver.Fault{Reply: `{"err":"boom"}`}
		}
		return testserver.Fault{}
	})
	requireNoError(t, h.remote.SetFileBody("in/large.bin", make([]byte, large)))
	<-pulled
	index := filepath.Join(h.root, ".ob1", "api-cache", "index.json")
	var saved []byte
	waitFor(t, testTimeout, func() bool {
		saved, _ = os.ReadFile(index)
		return strings.Contains(string(saved), `"begun"`)
	})
	h.stop()
	requireNoError(t, os.WriteFile(index, saved, 0o600)) // as if it had been killed
	mu.Lock()
	silent = "in/slow.pdf"
	mu.Unlock()
	requireNoError(t, h.remote.SetFileBody("in/failed.pdf", []byte(pdf)))
	h.startLimited(WriteLimit{})
	waitFor(t, testTimeout, func() bool { return h.manager.Report().Mirror.Unavailable.Count == 2 })
	requireNoError(t, h.remote.SetFileBody("in/slow.pdf", []byte(pdf)))
	<-pulled
	waitFor(t, testTimeout, func() bool { _, there := h.manager.fileEntry("in/slow.pdf"); return there })

	c := h.c
	for path, wait := range map[string]string{"in/slow.pdf": "retry_after_seconds: 5", "in/failed.pdf": "retry_after_seconds: 3", "in/large.bin": "retry_after_seconds: 3"} {
		c.refused("get_download_url", args{"paths": []string{path}}, "not available yet", `"`+path+`"`, "Try again later", "No URL was made", wait)
		h.get(path).require(t, http.StatusServiceUnavailable) // the same over REST
	}
	c.refused("get_download_url", args{"paths": []string{"in/a.pdf", "in/slow.pdf"}}, `not downloaded it: "in/slow.pdf"`, "Try again later")
	for _, separate := range []bool{false, true} {
		c.refused("get_download_url", args{"folder": "in", "separate": separate}, "not available yet", `"in/failed.pdf", "in/large.bin", "in/slow.pdf"`, "Try again later")
	}
	if len(h.server.transfers.tickets) != 0 {
		t.Fatal("a refused call has issued a URL")
	}
	h.do(http.MethodGet, h.download(args{"paths": []string{"in/a.pdf"}}).url, nil).require(t, http.StatusOK, "%PDF")

	// A copy can also get lost after the URL was made.
	paths, err := h.server.transfers.issue(&ticket{path: "in/slow.pdf", name: "slow.pdf"}, &ticket{paths: []string{"in/a.pdf", "in/large.bin", "in/slow.pdf"}, name: "notes-copy.tar"})
	requireNoError(t, err)
	for i, names := range []string{`\"in/slow.pdf\"`, `\"in/large.bin\", \"in/slow.pdf\"`} {
		resp := h.do(http.MethodGet, h.httpServer.URL+paths[i], nil)
		resp.require(t, http.StatusServiceUnavailable, "not available yet", names, "Nothing was transferred", "Try again later", "run the same command again")
		if resp.header.Get("Retry-After") == "" {
			t.Errorf("%v", resp.header)
		}
	}
}

func TestSomeNames(t *testing.T) {
	names := strings.Split("abcdefghijkl", "")
	if got := someNames(names[:2]); got != `"a", "b"` {
		t.Error(got)
	}
	if got := someNames(names); !strings.HasSuffix(got, `"j" and 2 more`) {
		t.Error(got)
	}
}

// digest takes a body in small pieces, so that the test itself does not need memory for it.
func digest(t *testing.T, body io.Reader) string {
	t.Helper()
	sum := sha256.New()
	_, err := io.CopyBuffer(struct{ io.Writer }{sum}, struct{ io.Reader }{body}, make([]byte, 32<<10))
	requireNoError(t, err)
	return hex.EncodeToString(sum.Sum(nil))
}

// allocated returns how many bytes the whole process has allocated during run, whether or
// not they were freed again.
func allocated(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestLargeDownloadsNeedNoMemory(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789abcdef"), 20<<20/16)
	h := newTransferHarness(t, map[string][]byte{"big.bin": big, "dir/small.bin": {0xff}})
	want := etagOf(string(big))
	const ceiling = 4 << 20
	one := h.download(args{"paths": []string{"big.bin"}}).url
	used := allocated(func() {
		resp, err := http.Get(one)
		requireNoError(t, err)
		defer resp.Body.Close()
		if got := digest(t, resp.Body); got != want {
			t.Errorf("got %s", got)
		}
	})
	t.Logf("one file: %d bytes allocated", used)
	if used > ceiling {
		t.Errorf("%d bytes were allocated for a file of %d", used, len(big))
	}
	all := h.download(args{"folder": "/"}).url
	used = allocated(func() {
		resp, err := http.Get(all)
		requireNoError(t, err)
		defer resp.Body.Close()
		archive := tar.NewReader(resp.Body)
		for range 2 {
			header, err := archive.Next()
			requireNoError(t, err)
			if got := digest(t, archive); header.Name == "big.bin" && got != want {
				t.Errorf("got %s", got)
			}
		}
	})
	t.Logf("archive: %d bytes allocated", used)
	if used > ceiling {
		t.Errorf("%d bytes were allocated for an archive", used)
	}
}

func readArchive(t *testing.T, body string) (map[string]string, []*tar.Header) {
	t.Helper()
	files := map[string]string{}
	var headers []*tar.Header
	for archive := tar.NewReader(strings.NewReader(body)); ; {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return files, headers
		}
		requireNoError(t, err)
		content, err := io.ReadAll(archive)
		requireNoError(t, err)
		files[header.Name] = string(content)
		headers = append(headers, header)
	}
}

func TestArchive(t *testing.T) {
	long := "photos/" + strings.Repeat("long name ", 20) + ".jpg"
	files := map[string][]byte{"photos/a cat.jpg": []byte("1"), "photos/2026/\u732b's.JPG": []byte("two"), "photos/list.md": []byte("# List"), long: []byte("3"), "other/x.pdf": []byte(pdf), "a.md": []byte("alpha")}
	h := newTransferHarness(t, files)
	when := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	requireNoError(t, h.remote.SetFileBodyAt("a.md", []byte("alpha 2"), when))
	h.sync()

	for _, tc := range []struct {
		in   args
		want []string
	}{
		{args{"folder": "photos"}, []string{"photos/a cat.jpg", "photos/2026/\u732b's.JPG", "photos/list.md", long}},
		{args{"folder": "photos", "glob": "*.jpg"}, []string{"photos/a cat.jpg", "photos/2026/\u732b's.JPG", long}},
		{args{"folder": "/", "glob": "!photos/**"}, []string{"other/x.pdf", "a.md"}},
		{args{"paths": []string{"a.md", "other/x.pdf", "a.md"}, "folder": "other"}, []string{"a.md", "other/x.pdf"}},
	} {
		got := h.download(tc.in)
		if !strings.HasPrefix(got.text, fmt.Sprintf("files: %d\nsize: ", len(tc.want))) || !strings.Contains(got.text, "A change to it does not reach the vault") {
			t.Errorf("%v: %s", tc.in, got.text)
		}
		resp := h.do(http.MethodGet, got.url, nil)
		if resp.status != http.StatusOK || resp.header.Get("Content-Type") != "application/x-tar" {
			t.Fatalf("%d %v", resp.status, resp.header)
		}
		contents, headers := readArchive(t, resp.body)
		var names []string
		for _, header := range headers {
			names = append(names, header.Name)
			if header.Typeflag != tar.TypeReg || header.Mode != 0o644 {
				t.Errorf("%+v", header)
			}
			if header.Name == "a.md" {
				if !header.ModTime.Equal(when) || contents["a.md"] != "alpha 2" {
					t.Errorf("a.md is of %s: %q", header.ModTime, contents["a.md"])
				}
			} else if contents[header.Name] != string(files[header.Name]) {
				t.Errorf("%s is %q", header.Name, contents[header.Name])
			}
		}
		slices.Sort(names)
		slices.Sort(tc.want)
		if !slices.Equal(names, tc.want) {
			t.Errorf("%v: %q", tc.in, names)
		}
		if head := h.do(http.MethodHead, got.url, nil); head.status != http.StatusOK || head.header.Get("Content-Length") != "" {
			t.Errorf("HEAD %+v", head)
		}
	}

	// A selection does not change, but its files are sent as they are now.
	got := h.download(args{"folder": "photos"})
	requireNoError(t, h.remote.SetFileBody("photos/list.md", []byte("# New list")))
	requireNoError(t, h.remote.SetFileBody("photos/new.jpg", []byte("new")))
	h.sync()
	contents, _ := readArchive(t, h.do(http.MethodGet, got.url, nil).body)
	if _, there := contents["photos/new.jpg"]; there || contents["photos/list.md"] != "# New list" {
		t.Fatalf("%q", contents)
	}
	requireNoError(t, h.remote.DeleteFile("photos/a cat.jpg"))
	h.sync()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if resp := h.do(method, got.url, nil); resp.status != http.StatusConflict {
			t.Fatalf("%s: %d", method, resp.status)
		}
	}
	h.do(http.MethodGet, got.url, nil).require(t, http.StatusConflict, `a cat.jpg\" is not there any more`, "get_download_url again")
}

func TestArchiveLimits(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"in/a.bin": []byte("aaaa"), "in/b.bin": []byte("bbbb"), "in/c.bin": []byte("cccc")})
	if tr := newTransfers(); tr.maxFiles != 1000 || tr.maxBytes != 256<<20 || tr.lifetime != 10*time.Minute {
		t.Fatalf("limits %+v", tr)
	}
	h.server.transfers.maxFiles, h.server.transfers.maxBytes = 2, 100
	h.c.refused("get_download_url", args{"folder": "in"}, "3 files with 12 bytes match", "at most 2 files", "glob")
	h.server.transfers.maxFiles, h.server.transfers.maxBytes = 3, 11
	h.c.refused("get_download_url", args{"folder": "in"}, "3 files with 12 bytes match", "11 bytes")
	h.server.transfers.maxBytes = 12
	url := h.download(args{"folder": "in"}).url
	requireNoError(t, h.remote.SetFileBody("in/c.bin", []byte("ccccc")))
	h.sync()
	h.do(http.MethodGet, url, nil).require(t, http.StatusConflict, "grown to 13 bytes")
}

// slowDownload returns after the header of the reply. The rest does not fit in the buffers
// of the connection, so the server cannot have sent it.
func slowDownload(t *testing.T, url string) *http.Response {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			err = conn.(*net.TCPConn).SetReadBuffer(16 << 10)
		}
		return conn, err
	}}}
	resp, err := client.Get(url)
	requireNoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	return resp
}

func (h *transferHarness) changeInPlace(path string, offset int64) {
	h.t.Helper()
	requireNoError(h.t, os.Chmod(h.mirrorPath(path), 0o600))
	file, err := os.OpenFile(h.mirrorPath(path), os.O_WRONLY, 0)
	requireNoError(h.t, err)
	defer file.Close()
	_, err = file.WriteAt([]byte("CHANGED"), offset)
	requireNoError(h.t, err)
}

func TestAFileThatChangesDuringADownload(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789abcdef"), 20<<20/16)
	h := newTransferHarness(t, map[string][]byte{"dir/big.bin": big, "dir/z.bin": []byte("last")})
	resp := slowDownload(t, h.download(args{"paths": []string{"dir/big.bin"}}).url)
	h.changeInPlace("dir/big.bin", int64(len(big)-100))
	if n, err := io.Copy(io.Discard, resp.Body); err == nil || n >= int64(len(big)) {
		t.Fatalf("a wrong file arrived completely: %d bytes, %v", n, err)
	}
	waitFor(t, testTimeout, func() bool { return h.get("dir/big.bin").status == http.StatusOK })

	for _, tc := range []struct {
		name   string
		change func()
	}{
		{"changed on disk", func() { h.changeInPlace("dir/big.bin", int64(len(big)-100)) }},
		{"next file deleted", func() {
			requireNoError(t, h.remote.DeleteFile("dir/z.bin"))
			h.sync()
		}},
	} {
		resp := slowDownload(t, h.download(args{"folder": "dir"}).url)
		tc.change()
		body, err := io.ReadAll(resp.Body)
		if err == nil {
			t.Fatalf("%s: the archive arrived completely", tc.name)
		}
		// Also for someone who does not look at the error of curl.
		archive := tar.NewReader(bytes.NewReader(body))
		for err = nil; err == nil; {
			if _, err = archive.Next(); err == nil {
				_, err = io.Copy(io.Discard, archive)
			}
		}
		if errors.Is(err, io.EOF) {
			t.Errorf("%s: the archive looks complete", tc.name)
		}
		for _, name := range []string{"tar", "gtar"} {
			if _, err := exec.LookPath(name); err != nil {
				continue
			}
			cmd := exec.Command(name, "-xf", "-")
			cmd.Dir, cmd.Stdin = t.TempDir(), bytes.NewReader(body)
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Errorf("%s: %s sees nothing wrong: %s", tc.name, name, out)
			}
		}
		waitFor(t, testTimeout, func() bool { return h.get("dir/big.bin").status == http.StatusOK })
	}
}

func TestUpload(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"a.pdf": []byte("old"), "dir/x.md": []byte("x")})
	got := h.issue("get_upload_url", args{"path": "photos/new cat.jpg"})
	if want := "curl -sS --fail-with-body -T 'new cat.jpg' '" + got.url + "'"; got.command != want {
		t.Fatalf("command %s", got.command)
	}
	for _, part := range []string{"path: photos/new cat.jpg", "This creates the file", "within 10 minutes", "with your local file instead of new cat.jpg", "never put it in a note", "at most 64 MiB", `"ok": true`, "works for one upload"} {
		if !strings.Contains(got.text, part) {
			t.Errorf("no %q in %s", part, got.text)
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodDelete} {
		if resp := h.do(method, got.url, nil); resp.status != http.StatusMethodNotAllowed || resp.header.Get("Allow") != http.MethodPut {
			t.Errorf("%s: %+v", method, resp)
		}
	}
	h.putBody(got.url, "").require(t, http.StatusBadRequest, "the upload is empty", "Nothing was changed")
	resp := h.putBody(got.url, "\xff\xd8 cat")
	var reply map[string]any
	requireNoError(t, json.Unmarshal([]byte(resp.body), &reply))
	if want := map[string]any{"ok": true, "path": "photos/new cat.jpg", "version": etagOf("\xff\xd8 cat"), "size": 6.0}; resp.status != http.StatusOK || fmt.Sprint(reply) != fmt.Sprint(want) {
		t.Fatalf("%d %s", resp.status, resp.body)
	}
	h.putBody(got.url, "again").require(t, http.StatusGone, "used already", etagOf("\xff\xd8 cat"))

	c := h.c
	c.refused("get_upload_url", args{"path": "a.pdf"}, `"a.pdf" exists already`, "Nothing was changed", "get_download_url")
	c.refused("get_upload_url", args{"path": "a.pdf", "version": etagOf("x")}, "not the version that you gave", "new version")
	c.refused("get_upload_url", args{"path": "none.pdf", "version": etagOf("x")}, "does not exist any more")
	c.refused("get_upload_url", args{"path": "dir"}, "path is a folder")
	c.refused("get_upload_url", args{"path": "photos/"}, "ends with a slash")
	c.refused("get_upload_url", args{"path": ".ob1/api-auth.json"}, "not allowed")
	c.refused("get_upload_url", args{"path": "../x"}, "invalid path")

	// Both versions are good now, and only one of them is when they are used.
	create, first, second := h.upload("b.pdf", ""), h.upload("a.pdf", etagOf("old")), h.upload("a.pdf", etagOf("old"))
	h.putBody(first, "new").require(t, http.StatusOK, etagOf("new"))
	for range 2 { // a refusal does not use the URL up
		h.putBody(second, "newer").require(t, http.StatusPreconditionFailed, `\"a.pdf\" is not the version that you gave`, "Nothing was changed", "get_upload_url with the new version")
	}
	requireNoError(t, h.remote.SetFileBody("b.pdf", []byte("theirs")))
	h.sync()
	h.putBody(create, "mine").require(t, http.StatusPreconditionFailed, "exists already", "Nothing was changed")
	requireNoError(t, h.remote.DeleteFile("b.pdf"))
	h.sync()
	h.putBody(create, "mine").require(t, http.StatusOK)
	third := h.upload("a.pdf", etagOf("new"))
	requireNoError(t, h.remote.DeleteFile("a.pdf"))
	h.sync()
	h.putBody(third, "x").require(t, http.StatusPreconditionFailed, "does not exist any more")
	h.putBody(h.upload("dir/x.md/y.pdf", ""), "x").require(t, http.StatusConflict, "is a file")
	h.requireContents(map[string]string{"b.pdf": "mine", "dir/x.md": "x", "photos/new cat.jpg": "\xff\xd8 cat"})
}

func TestUploadProblems(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"a.pdf": []byte("old")})
	// Another device is faster by less than a round trip.
	h.remote.SetDevice("phone")
	h.atTheEnd("a.pdf", func(n int) {
		if n == 1 {
			requireNoError(t, h.remote.SetFileBody("a.pdf", []byte("theirs")))
		}
	})
	h.putBody(h.upload("a.pdf", etagOf("old")), "mine").require(t, http.StatusOK, `"overwrote"`, "phone", "Tell the user")

	// A lost reply.
	url := h.upload("lost.pdf", "")
	h.remote.SetHook(func(ev testserver.Event) testserver.Fault { return testserver.Fault{LoseReply: ev.Op == "chunk"} })
	h.putBody(url, "lost").require(t, http.StatusBadGateway, "OUTCOME UNKNOWN", `"uploaded_version": "`+etagOf("lost")+`"`, "get_download_url with this path")
	h.remote.SetHook(nil)
	h.sync()
	h.putBody(url, "lost").require(t, http.StatusGone, "not known whether")
	if text := h.download(args{"paths": []string{"lost.pdf"}}).text; !strings.Contains(text, etagOf("lost")) {
		t.Fatal(text)
	}

	// Something else changed files of the server.
	h.tamper("a.pdf", "by hand")
	waitFor(t, testTimeout, func() bool { return h.get("a.pdf").body == "mine" })
	h.putBody(h.upload("b.pdf", ""), "b").require(t, http.StatusOK, `"rejected_changes"`, "notes_status")

	// No connection. The URL works again later.
	url = h.upload("later.pdf", "")
	h.remote.SetHook(refuseConnections)
	h.remote.DropConnections()
	waitFor(t, testTimeout, func() bool { return !h.manager.Status().Connected })
	if resp := h.putBody(url, "x"); resp.status != http.StatusServiceUnavailable || resp.header.Get("Retry-After") == "" || !strings.Contains(resp.body, "the same command works again") {
		t.Fatalf("%+v", resp)
	}
	h.remote.SetHook(nil)
	h.sync()
	h.putBody(url, "x").require(t, http.StatusOK)
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestUploadSize(t *testing.T) {
	h := newTransferHarness(t, nil)
	url := h.upload("a.bin", "")
	// Only the header is sent, so the answer comes before the body.
	conn := h.rawPut(url, "Content-Length: 67108865")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	requireNoError(t, err)
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(body), "at most 64 MiB") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	resp2 := h.do(http.MethodPut, url, struct{ io.Reader }{io.LimitReader(zeros{}, maxBodySize+1)})
	resp2.require(t, http.StatusRequestEntityTooLarge, "at most 64 MiB", "Nothing was changed")
	h.do(http.MethodPut, url, struct{ io.Reader }{strings.NewReader("")}).require(t, http.StatusBadRequest, "empty")
	h.requireContents(map[string]string{})
	h.do(http.MethodPut, url, struct{ io.Reader }{strings.NewReader("chunked")}).require(t, http.StatusOK)

	// An upload that breaks off.
	url = h.upload("b.bin", "")
	conn = h.rawPut(url, "Content-Length: 10")
	_, err = conn.Write([]byte("12345"))
	requireNoError(t, err)
	requireNoError(t, conn.(*net.TCPConn).CloseWrite())
	_, _ = io.ReadAll(conn)
	h.requireContents(map[string]string{"a.bin": "chunked"})
	h.putBody(url, "1234567890").require(t, http.StatusOK)
}

// rawPut sends only the header of a request.
func (h *transferHarness) rawPut(url string, header string) net.Conn {
	h.t.Helper()
	address := strings.TrimPrefix(h.httpServer.URL, "http://")
	conn, err := net.Dial("tcp", address)
	requireNoError(h.t, err)
	h.t.Cleanup(func() { _ = conn.Close() })
	_, err = fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: %s\r\n%s\r\n\r\n", strings.TrimPrefix(url, h.httpServer.URL), address, header)
	requireNoError(h.t, err)
	return conn
}

func TestThreeTransfersAtTheSameTime(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"a.pdf": []byte(pdf)})
	h.server.transfers.wait = 2 * time.Second
	first, second := h.upload("1.bin", ""), h.upload("2.bin", "")
	conns := []net.Conn{h.rawPut(first, "Content-Length: 2"), h.rawPut(second, "Content-Length: 2")}
	waitFor(t, testTimeout, func() bool { return len(h.server.transfers.slots) == 2 })
	down, up := h.download(args{"paths": []string{"a.pdf"}}).url, h.upload("3.bin", "")
	for _, resp := range []apiResponse{h.do(http.MethodGet, down, nil), h.putBody(up, "3")} {
		resp.require(t, http.StatusServiceUnavailable, "2 other transfers are in progress", "Nothing was transferred or changed")
		if resp.header.Get("Retry-After") != "5" {
			t.Errorf("Retry-After %q", resp.header.Get("Retry-After"))
		}
	}
	h.putBody(first, "x").require(t, http.StatusConflict, "in progress")

	// A third one waits for a place.
	done := make(chan apiResponse, 1)
	go func() {
		resp, err := http.Get(down)
		if err != nil {
			done <- apiResponse{}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		done <- apiResponse{status: resp.StatusCode, body: string(body)}
	}()
	for i, conn := range conns {
		_, err := fmt.Fprintf(conn, "%02d", i)
		requireNoError(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%v %v", resp, err)
		}
	}
	if resp := <-done; resp.status != http.StatusOK || resp.body != pdf {
		t.Fatalf("%+v", resp)
	}
	h.requireContents(map[string]string{"a.pdf": pdf, "1.bin": "00", "2.bin": "01"})
	if len(h.server.transfers.slots) != 0 {
		t.Fatal("a place is still taken")
	}
}

func TestURLsExpire(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"a.pdf": []byte(pdf), "b.pdf": []byte(pdf)})
	down, up, archive := h.download(args{"paths": []string{"a.pdf"}}).url, h.upload("n.pdf", ""), h.download(args{"folder": "/"}).url
	h.server.transfers.mu.Lock()
	for _, ticket := range h.server.transfers.tickets {
		ticket.expires = time.Now()
	}
	h.server.transfers.mu.Unlock()
	const again = "Call get_download_url or get_upload_url again"
	h.do(http.MethodGet, down, nil).require(t, http.StatusGone, "expired", again)
	h.do(http.MethodGet, archive, nil).require(t, http.StatusGone, "expired", again)
	h.putBody(up, "x").require(t, http.StatusGone, "expired", again)
	h.server.transfers.lifetime = 100 * time.Millisecond
	short := h.download(args{"paths": []string{"a.pdf"}}).url
	waitFor(t, testTimeout, func() bool { return h.do(http.MethodGet, short, nil).status == http.StatusGone })

	h.server.transfers.lifetime = transferLifetime
	down = h.download(args{"paths": []string{"a.pdf"}}).url
	for _, wrong := range []string{h.httpServer.URL + "/transfer/ABCDEFGHIJKLMNOPQRSTUVWXYZ/a.pdf", h.httpServer.URL + "/transfer/", h.httpServer.URL + "/transfer//a.pdf", down + "x", strings.ToLower(down[:len(down)-6]) + "/a.pdf"} {
		h.do(http.MethodGet, wrong, nil).require(t, http.StatusNotFound)
		h.putBody(wrong, "x").require(t, http.StatusNotFound)
	}
	// Mistakes in the rest of the URL do not bring the token into the log either.
	for _, wrong := range []string{"/Transfer/", "//transfer/", "/x/transfer/"} {
		resp, err := http.Get(strings.Replace(down, "/transfer/", wrong, 1))
		requireNoError(t, err)
		if _ = resp.Body.Close(); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d", wrong, resp.StatusCode)
		}
	}

	// A restart ends all.
	path := strings.TrimPrefix(down, h.httpServer.URL)
	h.do(http.MethodGet, h.httpServer.URL+path, nil).require(t, http.StatusOK)
	h.limitTransfers(WriteLimit{})
	h.do(http.MethodGet, h.httpServer.URL+path, nil).require(t, http.StatusNotFound, "restarted", again)
	h.requireContents(map[string]string{"a.pdf": pdf, "b.pdf": pdf})
}

func TestNumberOfURLs(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"a.pdf": []byte(pdf), "b.pdf": []byte(pdf)})
	one := args{"paths": []string{"a.pdf"}}
	used := h.upload("n.pdf", "")
	first := h.download(one).url
	for range maxTransferURLs - 3 {
		h.download(one)
	}
	if n := len(h.server.transfers.tickets); n != maxTransferURLs-1 {
		t.Fatalf("%d URLs", n)
	}
	// Two are too many, and then there is not one of them.
	both := args{"paths": []string{"a.pdf", "b.pdf"}, "separate": true}
	h.c.refused("get_download_url", both, "99 URLs for transfers are in use", "at most 100", "No URL was made", "retry_after_seconds: ")
	if n := len(h.server.transfers.tickets); n != maxTransferURLs-1 {
		t.Fatalf("%d URLs", n)
	}
	h.putBody(used, "x").require(t, http.StatusOK) // which gives its place up
	h.download(both)
	h.c.refused("get_download_url", one, "100 URLs")
	h.c.refused("get_upload_url", args{"path": "m.pdf"}, "100 URLs")
	h.do(http.MethodGet, first, nil).require(t, http.StatusOK)
	h.server.transfers.mu.Lock()
	h.server.transfers.tickets[0].expires = time.Now()
	h.server.transfers.mu.Unlock()
	h.download(one)
	h.do(http.MethodGet, first, nil).require(t, http.StatusNotFound)
}

func TestTransfersWithAWriteLimit(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"a.pdf": []byte(pdf), "in/b.pdf": []byte(pdf)})
	readOnly, err := NewWriteLimit(true, nil)
	requireNoError(t, err)
	inside, err := NewWriteLimit(false, []string{"in"})
	requireNoError(t, err)

	h.limitTransfers(readOnly)
	if _, err := h.c.session.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_upload_url", Arguments: args{"path": "x.pdf"}}); err == nil {
		t.Fatal("there is a tool for uploads")
	}
	h.do(http.MethodGet, h.download(args{"paths": []string{"a.pdf"}}).url, nil).require(t, http.StatusOK, "%PDF")
	contents, _ := readArchive(t, h.do(http.MethodGet, h.download(args{"folder": "/"}).url, nil).body)
	if len(contents) != 2 {
		t.Fatalf("%q", contents)
	}

	h.limitTransfers(inside)
	h.c.refused("get_upload_url", args{"path": "x.pdf"}, `may not change "x.pdf"`, `"in/"`)
	url := h.upload("in/x.pdf", "")
	// As if the limit were another one than when the URL was made.
	h.manager.writes = readOnly
	h.putBody(url, "x").require(t, http.StatusForbidden, "read-only")
	h.manager.writes = inside
	paths, err := h.server.transfers.issue(&ticket{upload: true, path: "y.pdf", name: "y.pdf"})
	requireNoError(t, err)
	h.putBody(h.httpServer.URL+paths[0], "x").require(t, http.StatusForbidden, `may not change \"y.pdf\"`)
	h.putBody(url, "x").require(t, http.StatusOK)
	h.requireContents(map[string]string{"a.pdf": pdf, "in/b.pdf": pdf, "in/x.pdf": "x"})
}

// Everything but a transfer needs the bearer token, also what is ever added.
func TestOnlyTransfersNeedNoBearerToken(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"a.md": []byte("alpha")})
	var open []string
	paths := []string{"/api/nothing", "/api/notes/a.md"}
	for _, front := range fronts {
		if front.ownToken {
			open = append(open, front.path)
		} else {
			paths = append(paths, front.path)
		}
	}
	if !slices.Equal(open, []string{transferPath}) {
		t.Fatalf("without a bearer token: %v", open)
	}
	for _, route := range routes {
		paths = append(paths, route.path)
		if route.below {
			paths = append(paths, route.path+"/a.md")
		}
	}
	for _, path := range paths {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodPatch} {
			for _, token := range []string{"", "wrong"} {
				if resp := h.request(method, path, strings.NewReader("x"), token); resp.status != http.StatusUnauthorized {
					t.Errorf("%s %s with token %q: %d", method, path, token, resp.status)
				}
			}
		}
	}
	// The other way round, the bearer token opens no transfer.
	for _, path := range []string{"/transfer", "/transfer/", "/transfer/" + testAPIToken + "/a.md", "/", "/x"} {
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPost, http.MethodDelete} {
			for _, token := range []string{"", testAPIToken} {
				h.request(method, path, strings.NewReader("x"), token).require(t, http.StatusNotFound)
			}
		}
	}
	// The token of a transfer opens only that transfer, which needs no other token.
	url := h.download(args{"paths": []string{"a.md"}}).url
	for _, path := range []string{mcpPath, "/api", "/api/notes/a.md"} {
		h.request(http.MethodGet, path, nil, h.tokens[0]).require(t, http.StatusUnauthorized)
	}
	h.do(http.MethodGet, url, nil).require(t, http.StatusOK, "alpha")
	h.requireContents(map[string]string{"a.md": "alpha"})
}

func TestTransferBase(t *testing.T) {
	for _, tc := range []struct{ local, host, want string }{
		{"127.0.0.1:27123", "127.0.0.1:27123", "http://127.0.0.1:27123"},
		{"127.0.0.1:27123", "localhost:27123", "http://127.0.0.1:27123"},
		{"[::1]:27123", "localhost:27123", "http://[::1]:27123"},
		{"192.0.2.7:27123", "192.0.2.7:27123", "http://192.0.2.7:27123"},
		{"[::ffff:192.0.2.7]:27123", "192.0.2.7:27123", "http://192.0.2.7:27123"},
		{"192.0.2.7:80", "192.0.2.7", "http://192.0.2.7:80"},
		{"[2001:db8::7]:27123", "[2001:db8::7]:27123", "http://[2001:db8::7]:27123"},
		// A name is never taken over, whatever it is.
		{"192.0.2.7:27123", "server.example:27123", "http://192.0.2.7:27123"},
		{"192.0.2.7:27123", "x'$(id)':27123", "http://192.0.2.7:27123"},
		// Another address than that of the server.
		{"127.0.0.1:27123", "127.0.0.1:9000", ""},
		{"127.0.0.1:27123", "localhost", ""},
		{"127.0.0.1:27123", "192.0.2.7:27123", ""},
		{"192.0.2.7:27123", "192.0.2.8:27123", ""},
		{"192.0.2.7:27123", "127.0.0.1:27123", ""},
		{"192.0.2.7:27123", "server.example:9000", ""},
		{"192.0.2.7:27123", "", ""},
	} {
		addr, err := net.ResolveTCPAddr("tcp", tc.local)
		requireNoError(t, err)
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		r.Host = tc.host
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(addr)))
		if got := transferBase(r); got != tc.want {
			t.Errorf("%s, Host %q: %q, want %q", tc.local, tc.host, got, tc.want)
		}
	}

	h := newTransferHarness(t, map[string][]byte{"a.pdf": []byte(pdf)})
	port := h.httpServer.URL[strings.LastIndex(h.httpServer.URL, ":"):]
	for host, want := range map[string]string{"localhost" + port: h.httpServer.URL + "/transfer/", "localhost:1": "address of the server is not known", "evil.example" + port: "Forbidden"} {
		req, err := http.NewRequest(http.MethodPost, h.httpServer.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_download_url","arguments":{"paths":["a.pdf"]}}}`))
		requireNoError(t, err)
		req.Host = host
		for key, value := range map[string]string{"Authorization": "Bearer " + testAPIToken, "Content-Type": "application/json", "Accept": "application/json, text/event-stream"} {
			req.Header.Set(key, value)
		}
		resp, err := http.DefaultClient.Do(req)
		requireNoError(t, err)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.Contains(string(body), want) || strings.Contains(string(body), "evil.example"+port+"/transfer") {
			t.Errorf("Host %s: %s", host, body)
		}
	}
}

func (h *transferHarness) sh(dir string, command string) (string, error) {
	h.t.Helper()
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func requireCurl(t *testing.T, more ...string) {
	t.Helper()
	for _, name := range append(more, "sh") {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(name + " is required")
		}
	}
	if help, _ := exec.Command("curl", "--help", "all").Output(); !strings.Contains(string(help), "--fail-with-body") {
		t.Skip("curl 7.76 or later is required")
	}
}

// The commands work exactly as the tools print them.
func TestTransferCommands(t *testing.T) {
	requireCurl(t)
	names := []string{"report.pdf", "it's $(touch pwned) `x`.pdf", "-o x.pdf", "[a-c] {x,y} #1.pdf", "\u732b \u00fc.pdf", `back\slash "q".pdf`}
	names = slices.DeleteFunc(names, func(name string) bool { return strings.Contains(name, `\`) }) // not possible in a vault
	files := map[string][]byte{}
	for _, name := range names {
		files["docs/"+name] = []byte(pdf + name)
	}
	h := newTransferHarness(t, files)
	dir := t.TempDir()
	want := map[string]string{}
	for _, name := range names {
		got := h.download(args{"paths": []string{"docs/" + name}})
		if out, err := h.sh(dir, got.command); err != nil || out != "" {
			t.Fatalf("%s: %v %s", got.command, err, out)
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(body) != pdf+name {
			t.Fatalf("%s: %v %q", name, err, body)
		}
		out, err := h.sh(dir, h.issue("get_upload_url", args{"path": "up/" + name}).command)
		if err != nil || !strings.Contains(out, `"ok": true`) || !strings.Contains(out, etagOf(pdf+name)) {
			t.Fatalf("%s: %v %s", name, err, out)
		}
		want["docs/"+name], want["up/"+name] = pdf+name, pdf+name
	}
	h.requireContents(want)
	if entries, _ := os.ReadDir(dir); len(entries) != len(names) {
		t.Fatalf("files %v", entries)
	}

	// Refusals.
	up := h.issue("get_upload_url", args{"path": "up/more.pdf"}).command
	requireNoError(t, os.WriteFile(filepath.Join(dir, "more.pdf"), nil, 0o600))
	if out, err := h.sh(dir, up); err == nil || !strings.Contains(out, "the upload is empty") {
		t.Fatalf("%v %s", err, out)
	}
	down := h.download(args{"paths": []string{"docs/report.pdf"}}).command
	requireNoError(t, h.remote.SetFileBody("docs/report.pdf", []byte("new")))
	h.sync()
	if out, err := h.sh(t.TempDir(), down); err == nil || !strings.Contains(out, "409") {
		t.Fatalf("%v %s", err, out)
	}
}

// The names that an agent gives are for the command only, and are what a shell would make of
// them, but without running anything.
func TestTransferCommandsWithLocalNames(t *testing.T) {
	requireCurl(t, "tar")
	h := newTransferHarness(t, map[string][]byte{"p/a.pdf": []byte("1"), "p/deep/b.pdf": []byte("2"), "q/a.pdf": []byte("3"), "one/c.pdf": []byte("4")})
	home := t.TempDir()
	t.Setenv("HOME", home)
	const odd = "it's $(touch pwned) `x` [a-c] {x,y} #1"
	one, all := args{"paths": []string{"p/a.pdf"}}, args{"folder": "p"}
	both := args{"paths": []string{"p/a.pdf", "p/deep/b.pdf"}, "separate": true}
	for _, tc := range []struct {
		in   args
		to   string
		want map[string]string
		home bool
	}{
		{one, "x.pdf", map[string]string{"x.pdf": "1"}, false},
		{one, odd, map[string]string{odd: "1"}, false},
		{one, "-new/-x", map[string]string{"-new/-x": "1"}, false},
		{one, "-", map[string]string{"-": "1"}, false},
		{one, odd + "/x", map[string]string{odd + "/x": "1"}, false},
		{one, "new/", map[string]string{"new/a.pdf": "1"}, false},
		{one, ".", map[string]string{"a.pdf": "1"}, false},
		{one, "~/new/" + odd, map[string]string{"new/" + odd: "1"}, true},
		{one, "~", map[string]string{"a.pdf": "1"}, true},
		{one, home + "/x.pdf", map[string]string{"x.pdf": "1"}, true},
		{all, "new", map[string]string{"new/p/a.pdf": "1", "new/p/deep/b.pdf": "2"}, false},
		{all, "-C " + odd, map[string]string{"-C " + odd + "/p/a.pdf": "1", "-C " + odd + "/p/deep/b.pdf": "2"}, false},
		{all, ".", map[string]string{"p/a.pdf": "1", "p/deep/b.pdf": "2"}, false},
		{all, "~/new", map[string]string{"new/p/a.pdf": "1", "new/p/deep/b.pdf": "2"}, true},
		{args{"folder": "one"}, "new", map[string]string{"new/one/c.pdf": "4"}, false},
		{both, odd, map[string]string{odd + "/a.pdf": "1", odd + "/b.pdf": "2"}, false},
		{both, "~/new/", map[string]string{"new/a.pdf": "1", "new/b.pdf": "2"}, true},
		{args{"paths": []string{"p/a.pdf"}, "separate": true}, "new", map[string]string{"new/a.pdf": "1"}, false},
		{args{"paths": []string{"p/a.pdf", "q/a.pdf"}, "separate": true}, "new", map[string]string{"new/p/a.pdf": "1", "new/q/a.pdf": "3"}, false},
	} {
		dir := t.TempDir()
		requireNoError(t, os.RemoveAll(home))
		requireNoError(t, os.Mkdir(home, 0o700))
		in := maps.Clone(tc.in)
		in["to"] = tc.to
		for _, command := range labelled(h.download(in).text, "command") {
			if out, err := h.sh(dir, command); err != nil || out != "" {
				t.Errorf("%s: %v %s", command, err, out)
			}
		}
		there, empty := dir, home
		if tc.home {
			there, empty = home, dir
		}
		if got := readFolder(t, there); fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%v: %q", in, got)
		}
		if got := readFolder(t, empty); len(got) != 0 {
			t.Errorf("%v: %q", in, got)
		}
	}

	dir := t.TempDir()
	for i, name := range []string{"x.pdf", odd, "-", "-x", "new/" + odd, "~/x.pdf"} {
		file := filepath.Join(dir, name)
		if rest, ok := strings.CutPrefix(name, "~/"); ok {
			file = filepath.Join(home, rest)
		}
		requireNoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
		requireNoError(t, os.WriteFile(file, []byte(name), 0o600))
		got := h.issue("get_upload_url", args{"path": fmt.Sprintf("up/%d.pdf", i), "local_file": name})
		if strings.Contains(got.text, "instead of") {
			t.Errorf("%s", got.text)
		}
		if out, err := h.sh(dir, got.command); err != nil || !strings.Contains(out, etagOf(name)) {
			t.Errorf("%s: %v %s", got.command, err, out)
		}
	}
	// The server does not look at the file.
	h.issue("get_upload_url", args{"path": "up/new.pdf", "local_file": "/nowhere/x.pdf"})

	before := len(h.server.transfers.tickets)
	for _, name := range []string{"a\nb", "a\x00b", "a\rb"} {
		h.c.refused("get_upload_url", args{"path": "up/bad.pdf", "local_file": name}, "local_file has a line break or a NUL", "No URL was made")
		h.c.refused("get_download_url", args{"folder": "p", "to": name}, "to has a line break or a NUL", "No URL was made")
	}
	if len(h.server.transfers.tickets) != before {
		t.Fatal("a refused call has issued a URL")
	}
}

func readFolder(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	requireNoError(t, filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		body, err := os.ReadFile(name)
		relative, _ := filepath.Rel(dir, name)
		out[filepath.ToSlash(relative)] = string(body)
		return err
	}))
	return out
}

func TestArchiveCommand(t *testing.T) {
	requireCurl(t, "tar")
	h := newTransferHarness(t, map[string][]byte{"p/a b.pdf": []byte("1"), "p/deep/it's.pdf": []byte("2"), "p/ascii.md": []byte("3")})
	got := h.download(args{"folder": "p"})
	dir := t.TempDir()
	if out, err := h.sh(dir, got.command); err != nil || out != "" {
		t.Fatalf("%v %s", err, out)
	}
	want := map[string]string{"notes-copy/p/a b.pdf": "1", "notes-copy/p/deep/it's.pdf": "2", "notes-copy/p/ascii.md": "3"}
	if files := readFolder(t, dir); fmt.Sprint(files) != fmt.Sprint(want) {
		t.Fatalf("%q", files)
	}
	requireNoError(t, h.remote.DeleteFile("p/a b.pdf"))
	h.sync()
	dir = t.TempDir()
	if out, err := h.sh(dir, got.command); err == nil || !strings.Contains(out, "409") {
		t.Fatalf("%v %s", err, out)
	}
	if files := readFolder(t, dir); len(files) != 0 {
		t.Fatalf("%q", files)
	}
}

func TestSeparateDownloads(t *testing.T) {
	files := map[string][]byte{"a/cat.jpg": []byte("1"), "b/it's/Cat.jpg": []byte("2"), "b/dog.jpg": []byte("3")}
	for i := range maxSeparate + 1 {
		files[fmt.Sprintf("many/%02d.jpg", i)] = []byte("x")
	}
	h := newTransferHarness(t, files)
	commands := func(in args) []string {
		in["separate"] = true
		got := h.download(in)
		versions := labelled(got.text, "version")
		for i, path := range labelled(got.text, "path") {
			if versions[i] != etagOf(string(files[path])) {
				t.Errorf("%s: %s", path, got.text)
			}
		}
		return labelled(got.text, "command")
	}
	list := commands(args{"paths": []string{"a/cat.jpg", "b/dog.jpg"}})
	if len(list) != 2 || !strings.HasPrefix(list[0], "curl -fsS -o 'cat.jpg' '") || !strings.HasPrefix(list[1], "curl -fsS -o 'dog.jpg' '") {
		t.Fatalf("%q", list)
	}
	if one := h.download(args{"paths": []string{"b/dog.jpg"}, "separate": true}); !strings.HasPrefix(one.command, "curl -fsS -o 'dog.jpg' '") {
		t.Fatalf("%+v", one)
	}
	before := len(h.server.transfers.tickets)
	h.c.refused("get_download_url", args{"folder": "many", "separate": true}, "21 files are too many", "one archive")
	if len(h.server.transfers.tickets) != before {
		t.Fatal("a refused call has issued URLs")
	}
	if n := len(commands(args{"folder": "many", "glob": "!*20.jpg"})); n != maxSeparate {
		t.Fatalf("%d commands", n)
	}

	requireCurl(t)
	dir := t.TempDir()
	list = commands(args{"paths": []string{"a/cat.jpg"}, "folder": "b"})
	if len(list) != 3 {
		t.Fatalf("%q", list)
	}
	for _, command := range list {
		if out, err := h.sh(dir, command); err != nil || out != "" {
			t.Fatalf("%s: %v %s", command, err, out)
		}
	}
	want := map[string]string{"notes-copy/a/cat.jpg": "1", "notes-copy/b/it's/Cat.jpg": "2", "notes-copy/b/dog.jpg": "3"}
	if got := readFolder(t, dir); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%q", got)
	}
}

// Whatever the system of the test does with such names, an archive with both is refused.
func TestArchiveWithNamesThatAreEqualElsewhere(t *testing.T) {
	const nfc, nfd = "u/caf\u00e9.pdf", "u/cafe\u0301.pdf"
	files := map[string][]byte{"c/Note.pdf": []byte("1"), "c/note.pdf": []byte("2"), "c/x.pdf": []byte("3"), nfc: []byte("4"), nfd: []byte("5"),
		"d/A/x.pdf": []byte("6"), "d/a/y.pdf": []byte("7"), "e/Plan": []byte("8"), "e/plan/z.pdf": []byte("9")}
	h := newTransferHarness(t, files)
	for folder, pair := range map[string][]string{"c": {"c/Note.pdf", "c/note.pdf"}, "u": {nfc, nfd}, "e": {"e/Plan", "e/plan/z.pdf"}} {
		h.c.refused("get_download_url", args{"folder": folder}, `"`+pair[0]+`"`, `"`+pair[1]+`"`, "one archive cannot have both", "No URL was made", "separate", "fewer files")
		h.c.refused("get_download_url", args{"paths": pair}, "one archive cannot have both")
	}
	h.c.refused("get_download_url", args{"folder": "/"}, "one archive cannot have both")
	if len(h.server.transfers.tickets) != 0 {
		t.Fatal("a refused call has issued a URL")
	}
	// Folders with such names are no problem, and neither is one file of a pair.
	for _, in := range []args{{"folder": "d"}, {"paths": []string{nfd, "c/note.pdf", "c/x.pdf"}}} {
		contents, _ := readArchive(t, h.do(http.MethodGet, h.download(in).url, nil).body)
		if len(contents) < 2 {
			t.Errorf("%v: %q", in, contents)
		}
		for name, body := range contents {
			if body != string(files[name]) {
				t.Errorf("%s is %q", name, body)
			}
		}
	}

	// separate has all of them, as the refusal says.
	requireCurl(t)
	for _, folder := range []string{"c", "u", "e"} {
		dir, want := t.TempDir(), map[string]bool{}
		text := h.download(args{"folder": folder, "separate": true}).text
		list := labelled(text, "command")
		for i, path := range labelled(text, "path") {
			want[string(files[path])] = true
			if out, err := h.sh(dir, list[i]); err != nil || out != "" {
				t.Fatalf("%s: %v %s", path, err, out)
			}
		}
		for _, body := range readFolder(t, dir) {
			delete(want, body)
		}
		if len(list) < 2 || len(want) != 0 {
			t.Errorf("%s: %d files, missing %v", folder, len(list), want)
		}
	}
}

func TestLocalNames(t *testing.T) {
	for _, tc := range [][2]string{
		{"a/x.jpg b/y.jpg", "x.jpg y.jpg"},
		{"a/x.jpg b/X.jpg", "notes-copy/a/x.jpg notes-copy/b/X.jpg"},
		{"a/x.jpg A/x.jpg", "notes-copy/1/x.jpg notes-copy/2/x.jpg"},
	} {
		var files []EntryDTO
		for _, name := range strings.Fields(tc[0]) {
			files = append(files, EntryDTO{Path: name, Name: name[strings.LastIndex(name, "/")+1:]})
		}
		if got := strings.Join(localNames(files, ""), " "); got != tc[1] {
			t.Errorf("%s: %s", tc[0], got)
		}
	}
}

// A transfer has the same outcome as the request for the same thing over REST.
func TestTransfersAgreeWithREST(t *testing.T) {
	files := map[string][]byte{"a.pdf": []byte("one"), "dir/b.md": []byte("b"), "caf\u00e9.pdf": []byte("c")}
	one := etagOf("one")
	rest, tools := newTransferHarness(t, files), newTransferHarness(t, files)
	for _, tc := range []struct{ path, version, body string }{
		{"a.pdf", "", "x"},
		{"a.pdf", etagOf("old"), "x"},
		{"none.pdf", one, "x"},
		{"A.pdf", "", "x"},
		{"cafe\u0301.pdf", etagOf("c"), "x"},
		{"a.pdf/c.pdf", "", "x"},
		{"dir", "", "x"},
		{".ob1/c.pdf", "", "x"},
		{"new.pdf", "", ""},
		{"new.pdf", "", "\xff"},
		{"a.pdf", one, "two"},
		{"a.pdf", etagOf("two"), " "},
		{"sub/dir/c.pdf", "", "c"},
	} {
		headers := map[string]string{"If-None-Match": "*"}
		if tc.version != "" {
			headers = map[string]string{"If-Match": tc.version}
		}
		want := rest.put(escapePath(tc.path), tc.body, headers)
		// The tool can refuse earlier what the request refuses.
		var got apiResponse
		if result := tools.c.call("get_upload_url", args{"path": tc.path, "version": tc.version}); result.IsError {
			got = apiResponse{status: 400, body: resultText(result)}
		} else {
			url := labelled(resultText(result), "url")[0]
			tools.tokens = append(tools.tokens, strings.Split(url, "/")[4])
			got = tools.putBody(url, tc.body)
		}
		if (want.status >= 400) != (got.status >= 400) {
			t.Errorf("%+v: REST %d %s, transfer %d %s", tc, want.status, want.body, got.status, got.body)
		}
		if a, b := fmt.Sprint(rest.remote.Contents()), fmt.Sprint(tools.remote.Contents()); a != b {
			t.Fatalf("%+v: REST made %s, the transfer %s", tc, a, b)
		}
	}
	for path := range tools.remote.Contents() {
		if strings.HasSuffix(path, "/") {
			continue
		}
		got, want := tools.do(http.MethodGet, tools.download(args{"paths": []string{path}}).url, nil), rest.get(escapePath(path))
		if got.status != http.StatusOK || got.body != want.body || got.header.Get("X-Ob1-ETag") != want.header.Get("X-Ob1-ETag") {
			t.Errorf("%s: REST %+v, transfer %+v", path, want, got)
		}
	}
}

// What another device or the server does during an upload is in the reply, as over REST.
func TestTransfersAgreeWithRESTAboutOtherDevices(t *testing.T) {
	files := map[string][]byte{"a.pdf": []byte("one")}
	theirs := func(path string) func(h *transferHarness) {
		return func(h *transferHarness) {
			h.remote.SetDevice("phone")
			h.atTheEnd(path, func(int) { requireNoError(t, h.remote.SetFileBody(path, []byte("theirs"))) })
		}
	}
	fault := func(fault testserver.Fault) func(h *transferHarness) {
		return func(h *transferHarness) { h.remote.SetHook(faultOn("push", "new/deep/b.pdf", fault)) }
	}
	// The folders are there already when the last check finds the file.
	exists := func(h *transferHarness) {
		h.remote.SetHook(faultOn("push", "new/deep", testserver.Fault{Before: func() {
			requireNoError(t, h.remote.SetFileBody("new/deep/b.pdf", []byte("theirs")))
		}}))
	}
	type reply struct {
		Error     string         `json:"error"`
		Hint      string         `json:"hint"`
		Folders   []string       `json:"created_folders"`
		Overwrote map[string]any `json:"overwrote"`
	}
	for _, tc := range []struct {
		name          string
		prepare       func(h *transferHarness)
		path, version string
		overwrote     bool
		folders       string
		hint          string
	}{
		{"replace", theirs("a.pdf"), "a.pdf", etagOf("one"), true, "[]", ""},
		{"create", theirs("b.pdf"), "b.pdf", "", true, "[]", ""},
		{"refused", fault(testserver.Fault{Reply: `{"err":"boom"}`}), "new/deep/b.pdf", "", false, "[new new/deep]", createdFoldersHint},
		{"unknown outcome", fault(testserver.Fault{Drop: true}), "new/deep/b.pdf", "", false, "[new new/deep]", createdFoldersHint},
		{"exists by then", exists, "new/deep/b.pdf", "", false, "[new new/deep]", createdFoldersHint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rest, tools := newTransferHarness(t, files), newTransferHarness(t, files)
			url := tools.upload(tc.path, tc.version)
			tc.prepare(rest)
			tc.prepare(tools)
			headers := map[string]string{"If-None-Match": "*"}
			if tc.version != "" {
				headers = map[string]string{"If-Match": tc.version}
			}
			want, got := rest.put(tc.path, "mine", headers), tools.putBody(url, "mine")
			var inREST, inTransfer reply
			requireNoError(t, json.Unmarshal([]byte(want.body), &inREST))
			requireNoError(t, json.Unmarshal([]byte(got.body), &inTransfer))
			if want.status != got.status {
				t.Errorf("REST %d %s, transfer %d %s", want.status, want.body, got.status, got.body)
			}
			for _, reply := range []reply{inREST, inTransfer} {
				if fmt.Sprint(reply.Folders) != tc.folders || (reply.Overwrote != nil) != tc.overwrote || !strings.Contains(reply.Hint, tc.hint) || strings.Count(reply.Hint, createdFoldersHint) > 1 {
					t.Errorf("%+v", reply)
				}
			}
			for _, name := range []string{"path", "device", "deleted", "hint"} {
				if a, b := inREST.Overwrote[name], inTransfer.Overwrote[name]; a != b {
					t.Errorf("overwrote.%s: REST %v, transfer %v", name, a, b)
				}
			}
			rest.remote.SetHook(nil)
			tools.remote.SetHook(nil)
			if a, b := fmt.Sprint(rest.remote.Contents()), fmt.Sprint(tools.remote.Contents()); a != b {
				t.Errorf("REST made %s, the transfer %s", a, b)
			}
		})
	}
}

func TestFindNotesShowsWhatCanBeDownloaded(t *testing.T) {
	h := newTransferHarness(t, map[string][]byte{"photos/cat.JPG": make([]byte, 1234567), "photos/2026/dog.jpg": make([]byte, 999), "photos/list.md": []byte("# List"), "a.pdf": make([]byte, 12345)})
	c := h.c
	if got := c.ok("find_notes", args{"folder": "photos"}); got != "photos/2026/\nphotos/2026/dog.jpg  999 B\nphotos/cat.JPG  1.2 MB\nphotos/list.md" {
		t.Fatalf("%s", got)
	}
	for _, in := range []args{{"folder": "photos", "glob": "*.jpg"}, {"folder": "/", "glob": "photos/**"}, {"folder": "/"}, {"folder": "/", "glob": "*.{jpg,pdf}"}, {"folder": "photos", "glob": "!*.jpg"}} {
		var listed []string
		for _, line := range strings.Split(c.ok("find_notes", in), "\n") {
			if name, _, _ := strings.Cut(line, "  "); !strings.HasSuffix(name, "/") {
				listed = append(listed, name)
			}
		}
		in["separate"] = true
		text := h.download(in).text
		var got []string
		for _, match := range regexp.MustCompile(`(?m)^path: (.*)$`).FindAllStringSubmatch(text, -1) {
			got = append(got, match[1])
		}
		if !slices.Equal(got, listed) {
			t.Errorf("%v: find_notes has %q, get_download_url %q", in, listed, got)
		}
	}
	if got := c.ok("find_notes", args{"regexp": "cat", "glob": "*.jpg"}); got != "photos/cat.JPG  1.2 MB" {
		t.Fatalf("%s", got)
	}
	if got := c.ok("find_notes", args{"folder": "photos", "sizes": true}); got != "photos/2026/\nphotos/2026/dog.jpg  999 B\nphotos/cat.JPG  1.2 MB\nphotos/list.md  6 B" {
		t.Fatalf("%s", got)
	}
	c.refused("find_notes", args{"glob": "{a"}, "invalid glob")
}

// A client that stops sending must not keep a place forever.
func TestATransferThatStandsStillEnds(t *testing.T) {
	h := newTransferHarness(t, nil)
	h.server.transfers.idle = 100 * time.Millisecond
	url := h.upload("a.bin", "")
	conn := h.rawPut(url, "Content-Length: 10")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("%v %v", resp, err)
	}
	h.server.transfers.idle = testTimeout
	h.putBody(url, "x").require(t, http.StatusOK)

	// The same for one that is refused before its body is read.
	conn = h.rawPut(url, "Content-Length: 10")
	resp, err = http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != http.StatusGone {
		t.Fatalf("%v %v", resp, err)
	}
}
