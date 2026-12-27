package remotelist

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/wojas/ob1/internal/vaultcrypto"
	"github.com/wojas/ob1/internal/vaultstore"
)

// This file holds the message formats of the sync websocket. The one-shot
// functions in this package and internal/syncengine share them.

// PieceSize is the size of the binary frames of an upload.
const PieceSize = 2 * 1024 * 1024

type initMessage struct {
	Op                string `json:"op"`
	Token             string `json:"token"`
	ID                string `json:"id"`
	KeyHash           string `json:"keyhash"`
	Version           int64  `json:"version"`
	Initial           bool   `json:"initial"`
	Device            string `json:"device"`
	EncryptionVersion int    `json:"encryption_version"`
}

type serverMessage struct {
	Op  string `json:"op"`
	Res string `json:"res"`
}

type pushMessage struct {
	Op      string `json:"op"`
	Version int64  `json:"version"`
	UID     int64  `json:"uid"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Pieces  int    `json:"pieces"`
	Hash    string `json:"hash"`
	CTime   int64  `json:"ctime"`
	MTime   int64  `json:"mtime"`
	Device  string `json:"device"`
	Folder  bool   `json:"folder"`
	Deleted bool   `json:"deleted"`
}

// PushRequest announces an upload, or creates a folder, renames or deletes.
type PushRequest struct {
	Op          string  `json:"op"`
	Path        string  `json:"path"`
	RelatedPath *string `json:"relatedpath"`
	Extension   string  `json:"extension"`
	Hash        string  `json:"hash"`
	CTime       int64   `json:"ctime"`
	MTime       int64   `json:"mtime"`
	Folder      bool    `json:"folder"`
	Deleted     bool    `json:"deleted"`
	Size        *int64  `json:"size,omitempty"`
	Pieces      *int    `json:"pieces,omitempty"`
}

type pullRequest struct {
	Op  string `json:"op"`
	UID int64  `json:"uid"`
}

type historyRequest struct {
	Op   string `json:"op"`
	Path string `json:"path"`
	Last int64  `json:"last"`
}

// PullReply precedes the binary frames of a download. Size counts encrypted
// bytes.
type PullReply struct {
	Deleted bool  `json:"deleted"`
	Size    int64 `json:"size"`
	Pieces  int   `json:"pieces"`
}

// RefusedError is an error reply from the server.
type RefusedError struct {
	Text string
}

func (e *RefusedError) Error() string {
	return e.Text
}

// Push is a decoded push event: one revision of one path. Hash is empty for
// folders, for deletes, and for a file whose content hash is not known.
type Push struct {
	Entry
	Deleted bool
	// Cursor is the sync cursor after this event.
	Cursor int64
}

// Codec builds and reads the messages of one vault.
type Codec struct {
	rawKey []byte
	state  vaultstore.VaultState
}

func NewCodec(state vaultstore.VaultState) (Codec, error) {
	rawKey, err := vaultcrypto.DecodeKey(state.EncryptionKey)
	if err != nil {
		return Codec{}, err
	}
	return Codec{rawKey: rawKey, state: state}, nil
}

// Init returns the first message on a connection. Everything newer than version
// is replayed; initial asks for the listing of a client that has nothing yet.
func (c Codec) Init(token string, version int64, initial bool) any {
	return initMessage{
		Op:                "init",
		Token:             token,
		ID:                c.state.VaultID,
		KeyHash:           c.state.KeyHash,
		Version:           version,
		Initial:           initial,
		Device:            c.state.DeviceName,
		EncryptionVersion: c.state.EncryptionVersion,
	}
}

// CheckInitReply reads the reply to Init. An error of the server is a RefusedError.
// The server knows the credentials by now and could repeat them, so no error has
// more of an unknown reply than its shape, or an error text without them.
func (c Codec) CheckInitReply(token string, body []byte) error {
	if reply, err := decodeReply(body); err == nil && reply.Res == "ok" {
		return nil
	}
	hide := func(text string) string {
		for _, secret := range []string{token, c.state.KeyHash} {
			if secret != "" {
				text = strings.ReplaceAll(text, secret, "[redacted]")
			}
		}
		return text
	}
	if text := ErrorText(body); text != "" {
		return &RefusedError{Text: hide(text)}
	}
	return errors.New("unexpected reply to init: " + hide(replyShape(body)))
}

var plainWord = regexp.MustCompile(`^[A-Za-z_]{1,20}$`)

// replyShape describes a reply without repeating what could be a secret.
func replyShape(body []byte) string {
	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		return fmt.Sprintf("%d bytes that are not a JSON object", len(body))
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		word, _ := fields[name].(string)
		switch {
		case !plainWord.MatchString(name):
			out = append(out, "(another name)")
		case slices.Contains([]string{"op", "res", "status"}, name) && plainWord.MatchString(word):
			out = append(out, name+"="+word)
		default:
			out = append(out, name)
		}
	}
	return "a JSON object with the fields [" + strings.Join(out[:min(len(out), 10)], ", ") + "]"
}

// DecodePush decodes a push event. If only the hash cannot be read, the error
// comes with a Push that has a Path but no Hash.
func (c Codec) DecodePush(payload []byte) (Push, error) {
	var msg pushMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		return Push{}, fmt.Errorf("decode push message: %w", err)
	}
	push := Push{
		Entry: Entry{
			UID:    msg.UID,
			Size:   msg.Size,
			Pieces: msg.Pieces,
			CTime:  msg.CTime,
			MTime:  msg.MTime,
			Device: msg.Device,
			Folder: msg.Folder,
		},
		Deleted: msg.Deleted,
		Cursor:  pushCursorVersion(msg),
	}

	if push.Deleted && strings.TrimSpace(msg.Path) == "" {
		return push, nil
	}
	decodedPath, err := c.decodeMetadata(msg.Path)
	if err != nil {
		return push, fmt.Errorf("decode remote path for uid %d: %w", msg.UID, err)
	}
	push.Path = decodedPath
	if push.Deleted {
		return push, nil
	}

	if strings.TrimSpace(msg.Hash) != "" {
		push.Hash, err = c.decodeMetadata(msg.Hash)
		if err != nil {
			return push, fmt.Errorf("decode remote hash for uid %d: %w", msg.UID, err)
		}
	} else if !msg.Folder && msg.Size == 0 {
		// The official client sends the hash of an empty body for an empty
		// file. Treat a missing hash the same, so the file has an ETag.
		push.Hash = vaultcrypto.PlaintextHash(nil)
	}
	return push, nil
}

// FilePush announces a file whose encrypted body has encryptedSize bytes.
func (c Codec) FilePush(filePath string, hash string, encryptedSize int, ctime int64, mtime int64) (PushRequest, error) {
	encodedPath, err := c.encodeMetadata(filePath)
	if err != nil {
		return PushRequest{}, fmt.Errorf("encode file path %q: %w", filePath, err)
	}
	encodedHash, err := c.encodeMetadata(hash)
	if err != nil {
		return PushRequest{}, fmt.Errorf("encode file hash %q: %w", filePath, err)
	}
	return PushRequest{
		Op:        "push",
		Path:      encodedPath,
		Extension: extension(filePath),
		Hash:      encodedHash,
		CTime:     ctime,
		MTime:     mtime,
		Size:      ptrInt64(int64(encryptedSize)),
		Pieces:    ptrInt((encryptedSize + PieceSize - 1) / PieceSize),
	}, nil
}

// RenamePush is FilePush for a file that moves from another path with an unchanged
// body. The official client sends the same. The old path has to be deleted after it.
func (c Codec) RenamePush(from string, to string, hash string, encryptedSize int, ctime int64, mtime int64) (PushRequest, error) {
	req, err := c.FilePush(to, hash, encryptedSize, ctime, mtime)
	if err != nil {
		return PushRequest{}, err
	}
	related, err := c.encodeMetadata(from)
	if err != nil {
		return PushRequest{}, fmt.Errorf("encode file path %q: %w", from, err)
	}
	req.RelatedPath = &related
	return req, nil
}

func (c Codec) FolderPush(folderPath string) (PushRequest, error) {
	encodedPath, err := c.encodeMetadata(folderPath)
	if err != nil {
		return PushRequest{}, fmt.Errorf("encode folder path %q: %w", folderPath, err)
	}
	return PushRequest{Op: "push", Path: encodedPath, Folder: true}, nil
}

// DeletePush deletes a file.
func (c Codec) DeletePush(filePath string, ctime int64, mtime int64) (PushRequest, error) {
	encodedPath, err := c.encodeMetadata(filePath)
	if err != nil {
		return PushRequest{}, fmt.Errorf("encode file path %q: %w", filePath, err)
	}
	return PushRequest{
		Op:        "push",
		Path:      encodedPath,
		Extension: extension(filePath),
		CTime:     ctime,
		MTime:     mtime,
		Deleted:   true,
	}, nil
}

func (c Codec) Pull(uid int64) any {
	return pullRequest{Op: "pull", UID: uid}
}

// History asks for the revisions of a path. What last means is not known, see
// spec/open-questions.md.
func (c Codec) History(filePath string, last int64) (any, error) {
	encodedPath, err := c.encodeMetadata(filePath)
	if err != nil {
		return nil, fmt.Errorf("encode file path %q: %w", filePath, err)
	}
	return historyRequest{Op: "history", Path: encodedPath, Last: last}, nil
}

// DecodePath decodes the path or relatedpath field of a message.
func (c Codec) DecodePath(encoded string) (string, error) {
	return c.decodeMetadata(encoded)
}

func (c Codec) EncryptBody(body []byte) ([]byte, error) {
	return vaultcrypto.EncodeFileBody(c.rawKey, c.state.EncryptionVersion, body)
}

func (c Codec) DecryptBody(encrypted []byte) ([]byte, error) {
	return vaultcrypto.DecodeFileBody(c.rawKey, c.state.EncryptionVersion, encrypted)
}

func (c Codec) encodeMetadata(plaintext string) (string, error) {
	return vaultcrypto.EncodeMetadata(c.rawKey, c.state.Salt, c.state.EncryptionVersion, plaintext)
}

func (c Codec) decodeMetadata(encoded string) (string, error) {
	return vaultcrypto.DecodeMetadata(c.rawKey, c.state.Salt, c.state.EncryptionVersion, encoded)
}

// DecodePullReply reads the reply to a pull request, which can be an error.
func DecodePullReply(body []byte) (PullReply, error) {
	if text := ErrorText(body); text != "" {
		return PullReply{}, fmt.Errorf("server refused: %w", &RefusedError{Text: text})
	}
	var reply PullReply
	if err := json.Unmarshal(body, &reply); err != nil {
		return PullReply{}, fmt.Errorf("decode pull response: %w", err)
	}
	return reply, nil
}

// CheckPushReply reads the reply to a PushRequest: {"res":"ok"} means that the
// server did it, {"res":"next"} that it wants the body. Then done is false. After
// any other reply nothing may be sent, because nobody knows what it would mean.
func CheckPushReply(body []byte) (done bool, err error) {
	reply, err := decodeReply(body)
	if err != nil {
		return false, err
	}
	switch reply.Res {
	case "ok":
		return true, nil
	case "next":
		return false, nil
	}
	return false, unexpectedReply("a push", body)
}

// CheckPieceReply accepts only the replies known to mean that the server took an
// upload piece: {"op":"ok"} for the last one, {"op":"next"} for the others.
// Anything else counts as a failed upload: reporting a stored file as failed is
// recoverable, reporting a rejected one as stored is not.
func CheckPieceReply(body []byte, last bool) error {
	reply, err := decodeReply(body)
	if err != nil {
		return err
	}
	want := "next"
	if last {
		want = "ok"
	}
	if reply.Op != want {
		return unexpectedReply("an upload piece", body)
	}
	return nil
}

// IsReplyOp reports whether a message with this "op" is the reply to an upload
// piece. Those are the only replies that have an "op"; other messages with one are
// events.
func IsReplyOp(op string) bool {
	return op == "next" || op == "ok"
}

// decodeReply reads a reply. One that names an error in any known way is a
// RefusedError, whatever else it says.
func decodeReply(body []byte) (serverMessage, error) {
	var reply serverMessage
	if err := json.Unmarshal(body, &reply); err != nil {
		return reply, fmt.Errorf("decode reply: %w", err)
	}
	if text := explicitError(body); text != "" {
		return reply, &RefusedError{Text: text}
	}
	return reply, nil
}

func unexpectedReply(what string, body []byte) error {
	if text := ErrorText(body); text != "" {
		return &RefusedError{Text: text}
	}
	return fmt.Errorf("unexpected reply to %s, the change may not be stored: %.200s", what, strings.TrimSpace(string(body)))
}

// ErrorText returns the message of an error reply, or "" for any other message.
// It is for replies that do not say that all is well: there, a message alone
// counts as an error too.
func ErrorText(body []byte) string {
	if text := explicitError(body); text != "" {
		return text
	}
	var reply struct {
		Message any `json:"message"`
		Msg     any `json:"msg"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return ""
	}
	for _, value := range []any{reply.Message, reply.Msg} {
		if text, _ := value.(string); strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

// explicitError returns the message of a reply that names an error, whatever else
// it says: in a field "err" or "error" of any type, or as its status or result.
func explicitError(body []byte) string {
	var reply struct {
		Err    any `json:"err"`
		Error  any `json:"error"`
		Status any `json:"status"`
		Res    any `json:"res"`
		Msg    any `json:"msg"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return ""
	}
	for _, value := range []any{reply.Err, reply.Error} {
		switch value := value.(type) {
		case nil:
		case string:
			if text := strings.TrimSpace(value); text != "" {
				return text
			}
		case bool:
			if value {
				return "request failed"
			}
		default:
			text, _ := json.Marshal(value)
			return string(text)
		}
	}
	for _, value := range []any{reply.Status, reply.Res} {
		word, _ := value.(string)
		if word = strings.ToLower(strings.TrimSpace(word)); word != "err" && word != "error" {
			continue
		}
		if text, _ := reply.Msg.(string); strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
		return "request failed"
	}
	return ""
}

// VerifyBody checks a downloaded plaintext body against the listed hash, which can
// be empty, and the size of the file without encryption.
func VerifyBody(listedHash string, plainSize int64, body []byte) error {
	if listedHash == "" {
		// Nothing to compare with, but an empty body must be meant to be empty.
		if (len(body) == 0) != (plainSize == 0) {
			return fmt.Errorf("received %d bytes for a file listed with size %d and no hash", len(body), plainSize)
		}
		return nil
	}
	if hash := vaultcrypto.PlaintextHash(body); hash != listedHash {
		return fmt.Errorf("body has hash %s, listing says %s", hash, listedHash)
	}
	return nil
}

// WebsocketURL returns the URL of the sync websocket on a vault host.
func WebsocketURL(host string) (string, error) {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return "", errors.New("missing vault host")
	}

	if strings.HasPrefix(trimmed, "ws://") || strings.HasPrefix(trimmed, "wss://") {
		return trimmed, nil
	}

	u := url.URL{Host: trimmed}
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "localhost"), strings.HasPrefix(lower, "127.0.0.1"):
		u.Scheme = "ws"
	default:
		u.Scheme = "wss"
	}

	return u.String(), nil
}

func pushCursorVersion(push pushMessage) int64 {
	if push.Version > 0 {
		return push.Version
	}
	return push.UID
}

func extension(filePath string) string {
	return strings.TrimPrefix(path.Ext(filePath), ".")
}

func ptrInt(value int) *int {
	return &value
}

func ptrInt64(value int64) *int64 {
	return &value
}
