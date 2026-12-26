package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wojas/ob1/internal/obsidianapi"
	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/testserver"
	"github.com/wojas/ob1/internal/vaultstore"
)

const (
	testAPIToken = "api-test-token"
	testTimeout  = 10 * time.Second
)

type apiHarness struct {
	t          *testing.T
	remote     *testserver.Server
	root       string
	logger     *slog.Logger
	userToken  string
	vaultState vaultstore.VaultState
	manager    *Manager
	httpServer *httptest.Server
	ctxCancel  context.CancelFunc
	configure  func(*syncengine.Config) // for the next start
	limit      WriteLimit               // the same
}

func TestNotesAPIRequiresAuthAndEnforcesETags(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{
		"docs/readme.md": []byte("remote note\n"),
		"docs/other.txt": []byte("other file\n"),
	})

	resp := h.request(http.MethodGet, "/api", nil, "")
	if resp.status != http.StatusUnauthorized {
		t.Fatalf("GET /api without auth status=%d body=%s", resp.status, resp.body)
	}
	if !strings.Contains(resp.body, "hint") || !strings.Contains(resp.body, "API operator") || !strings.Contains(resp.body, ".ob1/") {
		t.Fatalf("unauthorized response should tell agents how to authenticate: %s", resp.body)
	}

	resp = h.request(http.MethodGet, "/api", nil, testAPIToken)
	if resp.status != http.StatusOK || !strings.Contains(resp.body, "If-Match") {
		t.Fatalf("GET /api status=%d body=%s", resp.status, resp.body)
	}

	resp = h.request(http.MethodGet, "/api/notes/docs/readme.md", nil, testAPIToken)
	if resp.status != http.StatusOK {
		t.Fatalf("GET note status=%d body=%s", resp.status, resp.body)
	}
	if resp.body != "remote note\n" {
		t.Fatalf("unexpected note body %q", resp.body)
	}
	quotedETag := resp.header.Get("ETag")
	bareETag := resp.header.Get("X-Ob1-ETag")
	if !strings.HasPrefix(quotedETag, `"`) || !strings.HasSuffix(quotedETag, `"`) || bareETag == "" || strings.Contains(bareETag, `"`) {
		t.Fatalf("unexpected etags: ETag=%q X-Ob1-ETag=%q", quotedETag, bareETag)
	}

	resp = h.request(http.MethodGet, "/api/notes/docs", nil, testAPIToken)
	if resp.status != http.StatusOK || !strings.Contains(resp.body, "readme.md") || !strings.Contains(resp.body, "other.txt") {
		t.Fatalf("GET folder status=%d body=%s", resp.status, resp.body)
	}

	resp = h.request(http.MethodPut, "/api/notes/docs/readme.md", strings.NewReader("missing precondition\n"), testAPIToken)
	if resp.status != http.StatusPreconditionRequired {
		t.Fatalf("PUT without If-Match status=%d body=%s", resp.status, resp.body)
	}
	if !strings.Contains(resp.body, "GET the file first") {
		t.Fatalf("PUT precondition response should suggest refetching first: %s", resp.body)
	}

	resp = h.requestWithHeaders(http.MethodPut, "/api/notes/docs/readme.md", strings.NewReader("bad etag\n"), map[string]string{
		"Authorization": "Bearer " + testAPIToken,
		"If-Match":      "not-current",
	})
	if resp.status != http.StatusPreconditionFailed {
		t.Fatalf("PUT bad If-Match status=%d body=%s", resp.status, resp.body)
	}
	if !strings.Contains(resp.body, "merge") {
		t.Fatalf("stale PUT response should tell agents to merge: %s", resp.body)
	}

	resp = h.requestWithHeaders(http.MethodPut, "/api/notes/docs/readme.md", strings.NewReader("updated note\n"), map[string]string{
		"Authorization": "Bearer " + testAPIToken,
		"If-Match":      bareETag,
	})
	if resp.status != http.StatusOK {
		t.Fatalf("PUT with bare If-Match status=%d body=%s", resp.status, resp.body)
	}
	if got := resp.header.Get("ETag"); !strings.HasPrefix(got, `"`) {
		t.Fatalf("PUT did not return quoted ETag: %q", got)
	}
	var putBody struct {
		ETag string `json:"etag"`
	}
	if err := json.Unmarshal([]byte(resp.body), &putBody); err != nil {
		t.Fatalf("decode PUT body: %v", err)
	}
	if putBody.ETag == "" || strings.Contains(putBody.ETag, `"`) {
		t.Fatalf("PUT JSON etag should be bare, got %q", putBody.ETag)
	}
	if remoteBody, ok := h.remote.FileBody("docs/readme.md"); !ok || string(remoteBody) != "updated note\n" {
		t.Fatalf("remote body after PUT ok=%v body=%q", ok, string(remoteBody))
	}

	resp = h.request(http.MethodPut, "/api/notes/docs/new.md", strings.NewReader("new note\n"), testAPIToken)
	if resp.status != http.StatusOK {
		t.Fatalf("PUT new note status=%d body=%s", resp.status, resp.body)
	}
	if remoteBody, ok := h.remote.FileBody("docs/new.md"); !ok || string(remoteBody) != "new note\n" {
		t.Fatalf("remote new body ok=%v body=%q", ok, string(remoteBody))
	}

	resp = h.request(http.MethodDelete, "/api/notes/docs/readme.md", nil, testAPIToken)
	if resp.status != http.StatusPreconditionRequired {
		t.Fatalf("DELETE without If-Match status=%d body=%s", resp.status, resp.body)
	}
	resp = h.requestWithHeaders(http.MethodDelete, "/api/notes/docs/readme.md", nil, map[string]string{
		"Authorization": "Bearer " + testAPIToken,
		"If-Match":      putBody.ETag,
	})
	if resp.status != http.StatusNoContent {
		t.Fatalf("DELETE status=%d body=%s", resp.status, resp.body)
	}
	if _, ok := h.remote.FileBody("docs/readme.md"); ok {
		t.Fatal("remote file still exists after DELETE")
	}
}

func TestDeleteFolder(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{
		"docs/sub/readme.md": []byte("text"),
		"a.md":               []byte("text"),
	})
	remove := func(path string, headers ...string) apiResponse {
		all := map[string]string{"Authorization": "Bearer " + testAPIToken}
		for i := 0; i < len(headers); i += 2 {
			all[headers[i]] = headers[i+1]
		}
		return h.requestWithHeaders(http.MethodDelete, "/api/notes/"+path, nil, all)
	}
	remove("docs", "If-Match", etagOf("text")).require(t, http.StatusConflict, "path is a folder", "without If-Match")
	remove("docs").require(t, http.StatusConflict, `"entries": 2`, "/api/list?path=docs")
	remove("docs?recursive=true").require(t, http.StatusBadRequest, "unknown parameter")
	remove("a.md").require(t, http.StatusPreconditionRequired)
	remove("missing").require(t, http.StatusPreconditionRequired)
	h.requireContents(map[string]string{"docs/sub/readme.md": "text", "a.md": "text"})

	remove("docs/sub/readme.md", "If-Match", etagOf("text")).require(t, http.StatusNoContent)
	remove("docs").require(t, http.StatusConflict, `"entries": 1`)
	remove("docs/sub").require(t, http.StatusNoContent)
	h.get("docs/sub").require(t, http.StatusNotFound)
	remove("docs/").require(t, http.StatusNoContent)
	if list := h.request(http.MethodGet, "/api/list", nil, testAPIToken); strings.Contains(list.body, "docs") {
		t.Fatalf("listing %s", list.body)
	}
	if _, there := h.remote.Contents()["docs/"]; there {
		t.Fatalf("the server has %v", h.remote.Contents())
	}
	// It can be created again.
	h.put("docs/b.md", "x", nil).require(t, http.StatusOK)
	h.requireContents(map[string]string{"docs/b.md": "x", "a.md": "text"})
}

func TestPutBelowExistingFileReturnsConflictHint(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{
		"docs/readme.md": []byte("remote note\n"),
	})

	resp := h.request(http.MethodPut, "/api/notes/docs/readme.md/child.md", strings.NewReader("child\n"), testAPIToken)
	if resp.status != http.StatusConflict {
		t.Fatalf("PUT below file status=%d body=%s", resp.status, resp.body)
	}
	if !strings.Contains(resp.body, "files cannot contain child paths") {
		t.Fatalf("PUT below file response should include a useful hint: %s", resp.body)
	}
}

func TestListRegexpPathSafetyAndCache(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{
		"notes/a.md": []byte("alpha\n"),
		"notes/b.md": []byte("beta\n"),
	})

	if _, err := os.Stat(filepath.Join(h.root, ".ob1", "api-cache", "files", "notes", "a.md")); err != nil {
		t.Fatalf("api cache was not materialized: %v", err)
	}
	if err := h.manager.Close(); err != nil {
		t.Fatalf("close manager: %v", err)
	}
	logBody := readOnlyActionLog(t, h.root)
	for _, want := range []string{"manager_start", "connect", "caught_up", "write_cache_file", "write_index"} {
		if !strings.Contains(logBody, want) {
			t.Fatalf("api action log missing %q:\n%s", want, logBody)
		}
	}
	if strings.Contains(logBody, testAPIToken) || strings.Contains(logBody, "alpha\n") {
		t.Fatalf("api action log leaked token or file body:\n%s", logBody)
	}

	resp := h.request(http.MethodGet, "/api/list?regexp=notes/a", nil, testAPIToken)
	if resp.status != http.StatusOK || !strings.Contains(resp.body, "notes/a.md") || strings.Contains(resp.body, "notes/b.md") {
		t.Fatalf("regexp list status=%d body=%s", resp.status, resp.body)
	}

	resp = h.request(http.MethodGet, "/api/list?regexp=[", nil, testAPIToken)
	if resp.status != http.StatusBadRequest {
		t.Fatalf("invalid regexp status=%d body=%s", resp.status, resp.body)
	}

	resp = h.request(http.MethodGet, "/api/notes/%2e%2e/secret.md", nil, testAPIToken)
	if resp.status != http.StatusBadRequest {
		t.Fatalf("traversal status=%d body=%s", resp.status, resp.body)
	}
	if !strings.Contains(resp.body, "hint") {
		t.Fatalf("path safety response should include a recovery hint: %s", resp.body)
	}

	resp = h.request(http.MethodGet, "/api/notes/notes//a.md", nil, testAPIToken)
	if resp.status != http.StatusBadRequest {
		t.Fatalf("double slash path status=%d body=%s", resp.status, resp.body)
	}
}

func TestRipgrepSearchesMarkdownOnly(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("rg is required for ripgrep API tests")
	}

	h := newAPIHarness(t, map[string][]byte{
		"notes/a.md":    []byte("needle in markdown\n"),
		"notes/raw.txt": []byte("needle in text\n"),
	})

	resp := h.request(http.MethodGet, "/api/ripgrep?q=needle", nil, testAPIToken)
	if resp.status != http.StatusOK {
		t.Fatalf("ripgrep status=%d body=%s", resp.status, resp.body)
	}
	if !strings.Contains(resp.body, "notes/a.md") {
		t.Fatalf("ripgrep missing markdown match: %s", resp.body)
	}
	if strings.Contains(resp.body, "raw.txt") {
		t.Fatalf("ripgrep should not search non-markdown files: %s", resp.body)
	}

	resp = h.request(http.MethodGet, "/api/ripgrep?q=needle&context=99", nil, testAPIToken)
	if resp.status != http.StatusBadRequest || !strings.Contains(resp.body, "context set to an integer") {
		t.Fatalf("ripgrep bad context should be recoverable status=%d body=%s", resp.status, resp.body)
	}

	resp = h.request(http.MethodGet, "/api/ripgrep?q=--files", nil, testAPIToken)
	if resp.status != http.StatusOK || strings.Contains(resp.body, "raw.txt") {
		t.Fatalf("ripgrep should treat q as search data, status=%d body=%s", resp.status, resp.body)
	}
}

func TestRemoteUpdateReachesTheMirror(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{
		"notes/a.md": []byte("first\n"),
	})

	if err := h.remote.SetFileBody("notes/a.md", []byte("second\n")); err != nil {
		t.Fatalf("update remote file: %v", err)
	}

	waitFor(t, time.Second, func() bool {
		resp := h.request(http.MethodGet, "/api/notes/notes/a.md", nil, testAPIToken)
		return resp.status == http.StatusOK && resp.body == "second\n"
	})
}

func TestStartupLoadsIndexAndRemovesRemoteDeletes(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{
		"notes/a.md": []byte("alpha\n"),
		"notes/b.md": []byte("beta\n"),
	})

	stalePath := filepath.Join(h.root, ".ob1", "api-cache", "files", "notes", "b.md")
	if _, err := os.Stat(stalePath); err != nil {
		t.Fatalf("expected cached file before restart: %v", err)
	}

	h.ctxCancel()
	if err := h.manager.Close(); err != nil {
		t.Fatalf("close first manager: %v", err)
	}
	h.httpServer.Close()

	if err := h.remote.DeleteFile("notes/b.md"); err != nil {
		t.Fatalf("delete remote file: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	manager := newTestManager(h.root, h.logger, h.userToken, h.vaultState)
	if err := manager.Start(ctx); err != nil {
		cancel()
		t.Fatalf("restart manager: %v", err)
	}
	h.manager = manager
	h.sync()
	t.Cleanup(func() {
		cancel()
		_ = manager.Close()
	})

	if _, err := os.Stat(stalePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale cached file should be removed after restart refresh, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(h.root, ".ob1", "api-cache", "files", "notes", "a.md")); err != nil {
		t.Fatalf("unchanged cached file should remain after restart: %v", err)
	}
}

func TestLoadOrCreateAuthReusesToken(t *testing.T) {
	root := t.TempDir()
	first, err := LoadOrCreateAuth(root)
	if err != nil {
		t.Fatalf("create auth: %v", err)
	}
	if first.Token == "" {
		t.Fatal("generated empty token")
	}
	info, err := os.Stat(filepath.Join(root, ".ob1", "api-auth.json"))
	if err != nil {
		t.Fatalf("stat auth file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("auth file mode=%o want 600", got)
	}
	second, err := LoadOrCreateAuth(root)
	if err != nil {
		t.Fatalf("reload auth: %v", err)
	}
	if second.Token != first.Token {
		t.Fatalf("token changed on reload")
	}
}

type apiResponse struct {
	status int
	header http.Header
	body   string
}

func (h *apiHarness) request(method string, path string, body io.Reader, token string) apiResponse {
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	return h.requestWithHeaders(method, path, body, headers)
}

func (h *apiHarness) requestWithHeaders(method string, path string, body io.Reader, headers map[string]string) apiResponse {
	h.t.Helper()
	req, err := http.NewRequest(method, h.httpServer.URL+path, body)
	if err != nil {
		h.t.Fatalf("create request: %v", err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := h.httpServer.Client().Do(req)
	if err != nil {
		h.t.Fatalf("send request: %v", err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read response: %v", err)
	}
	return apiResponse{
		status: resp.StatusCode,
		header: resp.Header.Clone(),
		body:   string(responseBody),
	}
}

func newAPIHarness(t *testing.T, initialFiles map[string][]byte) *apiHarness {
	return newAPIHarnessWithOptions(t, testserver.Options{InitialFiles: initialFiles})
}

func newAPIHarnessWithOptions(t *testing.T, opts testserver.Options) *apiHarness {
	t.Helper()
	remote, err := testserver.New(opts)
	if err != nil {
		t.Fatalf("start test server: %v", err)
	}

	root := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())

	client := obsidianapi.New(remote.APIBaseURL(), logger)
	session, err := client.SignIn(ctx, obsidianapi.SignInRequest{
		Email:    remote.Email(),
		Password: remote.AccountPassword(),
	})
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	vaults, err := client.ListVaults(ctx, session.Token)
	if err != nil {
		t.Fatalf("list vaults: %v", err)
	}
	if len(vaults.Vaults) == 0 {
		t.Fatal("test server returned no vaults")
	}
	state := remote.VaultState("api-test")
	if state.VaultID != vaults.Vaults[0].ID || state.Host != vaults.Vaults[0].Host {
		t.Fatalf("listed vault %+v is not the one of the test server", vaults.Vaults[0])
	}

	manager := newTestManager(root, logger, session.Token, state)
	if err := manager.Start(ctx); err != nil {
		cancel()
		remote.Close()
		t.Fatalf("start manager: %v", err)
	}
	httpServer := httptest.NewServer(NewServer(testAPIToken, manager, logger).Handler())

	h := &apiHarness{
		t:          t,
		remote:     remote,
		root:       root,
		logger:     logger,
		userToken:  session.Token,
		vaultState: state,
		manager:    manager,
		httpServer: httpServer,
		ctxCancel:  cancel,
	}
	t.Cleanup(func() {
		defer makeWritable(root)
		httpServer.Close()
		cancel()
		_ = manager.Close()
		remote.Close()
	})
	h.sync()
	return h
}

// newTestManager returns a manager that does not make tests wait for retries.
func newTestManager(root string, logger *slog.Logger, token string, state vaultstore.VaultState) *Manager {
	manager := NewManager(root, logger, token, state, Options{})
	manager.config.RetryMin = 5 * time.Millisecond
	manager.config.RetryMax = 50 * time.Millisecond
	manager.config.RetrySlowMax = 50 * time.Millisecond
	manager.config.FileRetryMin = 20 * time.Millisecond
	manager.config.FileRetryMax = 100 * time.Millisecond
	manager.config.MaxConnections = 1000
	return manager
}

// sync waits until the mirror has every change made on the server so far.
func (h *apiHarness) sync() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.manager.engine.WaitSynced(ctx); err != nil {
		h.t.Fatalf("wait for the mirror: %v, status %+v", err, h.manager.Status())
	}
	// The first scan of a new mirror comes after the first sync.
	waitFor(h.t, 10*time.Second, func() bool { return !h.manager.Status().LastScan.IsZero() })
}

func waitFor(t *testing.T, timeout time.Duration, ready func() bool) {
	t.Helper()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ready() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ready() {
		return
	}
	t.Fatalf("condition was not met within %s", timeout)
}

func readOnlyActionLog(t *testing.T, root string) string {
	t.Helper()

	matches, err := filepath.Glob(filepath.Join(root, ".ob1", "api-cache", "logs", "actions-*.jsonl"))
	if err != nil {
		t.Fatalf("glob action logs: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected one action log, found %d: %v", len(matches), matches)
	}
	info, err := os.Stat(matches[0])
	if err != nil {
		t.Fatalf("stat action log: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("action log mode=%o want 600", got)
	}
	body, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read action log: %v", err)
	}
	return string(body)
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
