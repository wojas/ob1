package remotelist

import (
	"encoding/json"
	"testing"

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

func TestVerifyBody(t *testing.T) {
	hash := vaultcrypto.PlaintextHash([]byte("body"))
	tests := []struct {
		name  string
		entry Entry
		body  string
		ok    bool
	}{
		{"match", Entry{Hash: hash, Size: 4}, "body", true},
		{"other body", Entry{Hash: hash, Size: 4}, "other", false},
		{"empty body for a hash", Entry{Hash: hash, Size: 4}, "", false},
		{"empty file", Entry{Hash: vaultcrypto.PlaintextHash(nil)}, "", true},
		{"no hash", Entry{Size: 4}, "body", true},
		{"no hash, body missing", Entry{Size: 4}, "", false},
		{"no hash, unexpected body", Entry{}, "body", false},
	}
	for _, tc := range tests {
		if err := VerifyBody(tc.entry, []byte(tc.body)); (err == nil) != tc.ok {
			t.Errorf("%s: err=%v", tc.name, err)
		}
	}
}

func TestApplySnapshotMessageGivesEmptyFilesAHash(t *testing.T) {
	rawKey, err := vaultcrypto.DeriveKey("password", "salt")
	if err != nil {
		t.Fatalf("derive key: %v", err)
	}
	state := vaultstore.VaultState{Salt: "salt", EncryptionVersion: obsidianapi.SupportedEncryptionVersion}
	encodedPath, err := vaultcrypto.EncodeMetadata(rawKey, state.Salt, state.EncryptionVersion, "note.md")
	if err != nil {
		t.Fatalf("encode path: %v", err)
	}
	for _, tc := range []struct {
		push pushMessage
		want string
	}{
		{pushMessage{Op: "push", UID: 1, Path: encodedPath}, vaultcrypto.PlaintextHash(nil)},
		{pushMessage{Op: "push", UID: 1, Path: encodedPath, Size: 9}, ""},
		{pushMessage{Op: "push", UID: 1, Path: encodedPath, Folder: true}, ""},
	} {
		payload, err := json.Marshal(tc.push)
		if err != nil {
			t.Fatalf("encode push: %v", err)
		}
		entries := map[int64]Entry{}
		if _, _, err := applySnapshotMessage(rawKey, state, entries, payload); err != nil {
			t.Fatalf("apply push: %v", err)
		}
		if got := entries[1].Hash; got != tc.want {
			t.Errorf("push %+v: hash %q want %q", tc.push, got, tc.want)
		}
	}
}

func TestInitErrorsHaveNoCredentials(t *testing.T) {
	const token, keyHash = "secret-token", "secrethash"
	codec := Codec{state: vaultstore.VaultState{KeyHash: keyHash}}
	for reply, want := range map[string]string{
		`{"res":"ok","perFileMax":5}`:                                      "",
		`{"err":"unknown token secret-token"}`:                             "unknown token [redacted]",
		`{"res":"ok","error":{"token":"secret-token"}}`:                    `{"token":"[redacted]"}`,
		`{"res":"err","msg":"no vault for secrethash"}`:                    "no vault for [redacted]",
		`{"op":"init","token":"secret-token","keyhash":"secrethash"}`:      "unexpected reply to init: a JSON object with the fields [keyhash, op=init, token]",
		`{"res":"secrethash","status":"later","secret-token":1,"list":[]}`: "unexpected reply to init: a JSON object with the fields [list, res=[redacted], (another name), status=later]",
		`["secret-token"]`: "unexpected reply to init: 16 bytes that are not a JSON object",
	} {
		got := ""
		if err := codec.CheckInitReply(token, []byte(reply)); err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("reply %s: %q, want %q", reply, got, want)
		}
	}
}
