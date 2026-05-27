package remotelist

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/wojas/ob1/internal/obsidianapi"
	"github.com/wojas/ob1/internal/vaultcrypto"
	"github.com/wojas/ob1/internal/vaultstore"
)

func TestApplySnapshotMessageReplacesDuplicatePathUIDs(t *testing.T) {
	rawKey, err := vaultcrypto.DeriveKey("password", "salt")
	if err != nil {
		t.Fatalf("derive key: %v", err)
	}
	state := vaultstore.VaultState{
		Salt:              "salt",
		EncryptionVersion: obsidianapi.SupportedEncryptionVersion,
	}

	encodedPath, err := vaultcrypto.EncodeMetadata(rawKey, state.Salt, state.EncryptionVersion, "note.md")
	if err != nil {
		t.Fatalf("encode path: %v", err)
	}
	encodedHash, err := vaultcrypto.EncodeMetadata(rawKey, state.Salt, state.EncryptionVersion, "new-hash")
	if err != nil {
		t.Fatalf("encode hash: %v", err)
	}
	payload, err := json.Marshal(pushMessage{
		Op:      "push",
		Version: 42,
		UID:     2,
		Path:    encodedPath,
		Hash:    encodedHash,
		Size:    12,
		MTime:   123,
	})
	if err != nil {
		t.Fatalf("encode push: %v", err)
	}

	entriesByUID := map[int64]Entry{
		1: {UID: 1, Path: "note.md", Hash: "old-hash"},
	}
	version, changed, err := applySnapshotMessage(rawKey, state, entriesByUID, payload)
	if err != nil {
		t.Fatalf("apply push: %v", err)
	}
	if !changed {
		t.Fatal("push should report changed")
	}
	if version != 42 {
		t.Fatalf("version=%d want 42", version)
	}
	if _, exists := entriesByUID[1]; exists {
		t.Fatalf("old uid with duplicate path was not removed: %#v", entriesByUID)
	}
	entry, exists := entriesByUID[2]
	if !exists {
		t.Fatalf("new uid missing: %#v", entriesByUID)
	}
	if entry.Path != "note.md" || entry.Hash != "new-hash" {
		t.Fatalf("unexpected replacement entry: %#v", entry)
	}
}

func TestApplySnapshotMessageUsesPushUIDAsVersionCursor(t *testing.T) {
	rawKey, err := vaultcrypto.DeriveKey("password", "salt")
	if err != nil {
		t.Fatalf("derive key: %v", err)
	}
	state := vaultstore.VaultState{
		Salt:              "salt",
		EncryptionVersion: obsidianapi.SupportedEncryptionVersion,
	}

	encodedPath, err := vaultcrypto.EncodeMetadata(rawKey, state.Salt, state.EncryptionVersion, "note.md")
	if err != nil {
		t.Fatalf("encode path: %v", err)
	}
	payload, err := json.Marshal(pushMessage{
		Op:   "push",
		UID:  45,
		Path: encodedPath,
	})
	if err != nil {
		t.Fatalf("encode push: %v", err)
	}

	entriesByUID := map[int64]Entry{}
	version, changed, err := applySnapshotMessage(rawKey, state, entriesByUID, payload)
	if err != nil {
		t.Fatalf("apply push: %v", err)
	}
	if !changed {
		t.Fatal("push should report changed")
	}
	if version != 45 {
		t.Fatalf("version=%d want uid cursor 45", version)
	}
}

func TestApplySnapshotMessageDeletesAllDuplicatePathUIDs(t *testing.T) {
	rawKey, err := vaultcrypto.DeriveKey("password", "salt")
	if err != nil {
		t.Fatalf("derive key: %v", err)
	}
	state := vaultstore.VaultState{
		Salt:              "salt",
		EncryptionVersion: obsidianapi.SupportedEncryptionVersion,
	}

	encodedPath, err := vaultcrypto.EncodeMetadata(rawKey, state.Salt, state.EncryptionVersion, "note.md")
	if err != nil {
		t.Fatalf("encode path: %v", err)
	}
	payload, err := json.Marshal(pushMessage{
		Op:      "push",
		Version: 43,
		Path:    encodedPath,
		Deleted: true,
	})
	if err != nil {
		t.Fatalf("encode push: %v", err)
	}

	entriesByUID := map[int64]Entry{
		1: {UID: 1, Path: "note.md"},
		2: {UID: 2, Path: "note.md"},
		3: {UID: 3, Path: "other.md"},
	}
	version, changed, err := applySnapshotMessage(rawKey, state, entriesByUID, payload)
	if err != nil {
		t.Fatalf("apply delete: %v", err)
	}
	if !changed {
		t.Fatal("delete should report changed")
	}
	if version != 43 {
		t.Fatalf("version=%d want 43", version)
	}
	if _, exists := entriesByUID[1]; exists {
		t.Fatalf("old uid 1 was not deleted: %#v", entriesByUID)
	}
	if _, exists := entriesByUID[2]; exists {
		t.Fatalf("old uid 2 was not deleted: %#v", entriesByUID)
	}
	if _, exists := entriesByUID[3]; !exists {
		t.Fatalf("unrelated entry was deleted: %#v", entriesByUID)
	}
}

func TestReadWatchJSONMessageTimesOutIdleConnection(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(200 * time.Millisecond)
	}))
	t.Cleanup(server.Close)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	defer conn.Close()

	_, err = readWatchJSONMessageWithTimeout(slog.Default(), conn, 20*time.Millisecond)
	if err == nil {
		t.Fatal("expected idle websocket read to time out")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "timeout") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}
