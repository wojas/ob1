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
	"github.com/wojas/ob1/internal/testserver"
	"github.com/wojas/ob1/internal/vaultcrypto"
	"github.com/wojas/ob1/internal/vaultstore"
)

const testAPIToken = "api-test-token"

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

func TestFolderDeleteRejectedWithRecoverableHint(t *testing.T) {
	h := newAPIHarness(t, map[string][]byte{
		"docs/readme.md": []byte("remote note\n"),
	})

	resp := h.requestWithHeaders(http.MethodDelete, "/api/notes/docs", nil, map[string]string{
		"Authorization": "Bearer " + testAPIToken,
		"If-Match":      "anything",
	})
	if resp.status != http.StatusConflict {
		t.Fatalf("DELETE folder status=%d body=%s", resp.status, resp.body)
	}
	if !strings.Contains(resp.body, "folder deletes are not supported") {
		t.Fatalf("folder delete response should explain the unsupported operation: %s", resp.body)
	}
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
	logBody := readOnlyActionLog(t, h.root)
	for _, want := range []string{"manager_start", "refresh_start", "apply_snapshot_start", "write_cache_file", "write_index"} {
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

func TestPollRefreshRecoversRemoteUpdates(t *testing.T) {
	h := newAPIHarnessWithConfig(t, map[string][]byte{
		"notes/a.md": []byte("first\n"),
	}, func(manager *Manager) {
		manager.pollInterval = 20 * time.Millisecond
		manager.retryMin = 5 * time.Millisecond
		manager.retryMax = 20 * time.Millisecond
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
	manager := NewManager(h.root, h.logger, h.userToken, h.vaultState)
	if err := manager.Start(ctx); err != nil {
		cancel()
		t.Fatalf("restart manager: %v", err)
	}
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

func TestRetryDelayBacksOffAndCaps(t *testing.T) {
	minDelay := 2 * time.Second
	maxDelay := 10 * time.Second
	tests := []struct {
		attempt int
		want    time.Duration
	}{
		{attempt: 0, want: minDelay},
		{attempt: 1, want: minDelay},
		{attempt: 2, want: 4 * time.Second},
		{attempt: 3, want: 8 * time.Second},
		{attempt: 4, want: maxDelay},
		{attempt: 20, want: maxDelay},
	}
	for _, tc := range tests {
		if got := retryDelay(tc.attempt, minDelay, maxDelay); got != tc.want {
			t.Fatalf("retryDelay(%d)=%s want %s", tc.attempt, got, tc.want)
		}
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
	return newAPIHarnessWithConfig(t, initialFiles, nil)
}

func newAPIHarnessWithConfig(t *testing.T, initialFiles map[string][]byte, configure func(*Manager)) *apiHarness {
	t.Helper()
	remote, err := testserver.New(testserver.Options{InitialFiles: initialFiles})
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
	vault := vaults.Vaults[0]
	rawKey, err := vaultcrypto.DeriveKey(remote.VaultPassword(), vault.Salt)
	if err != nil {
		t.Fatalf("derive key: %v", err)
	}
	keyHash, err := vaultcrypto.KeyHash(rawKey, vault.Salt, vault.EncryptionVersion)
	if err != nil {
		t.Fatalf("derive key hash: %v", err)
	}
	state := vaultstore.VaultState{
		VaultID:           vault.ID,
		VaultName:         vault.Name,
		Host:              vault.Host,
		Region:            vault.Region,
		EncryptionVersion: vault.EncryptionVersion,
		EncryptionKey:     vaultcrypto.EncodeKey(rawKey),
		Salt:              vault.Salt,
		KeyHash:           keyHash,
		DeviceName:        "api-test",
		UserEmail:         remote.Email(),
		ConfiguredAt:      time.Now().UTC(),
	}

	manager := NewManager(root, logger, session.Token, state)
	if configure != nil {
		configure(manager)
	}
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
		httpServer.Close()
		cancel()
		_ = manager.Close()
		remote.Close()
	})
	return h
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
