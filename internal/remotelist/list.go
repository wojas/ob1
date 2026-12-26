package remotelist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/wojas/ob1/internal/clientmeta"
	"github.com/wojas/ob1/internal/logutil"
	"github.com/wojas/ob1/internal/vaultcrypto"
	"github.com/wojas/ob1/internal/vaultstore"
)

type Entry struct {
	Path   string                     `json:"path"`
	UID    int64                      `json:"uid"`
	Size   int64                      `json:"size"`
	Pieces int                        `json:"pieces"`
	CTime  int64                      `json:"ctime"`
	MTime  int64                      `json:"mtime"`
	Hash   string                     `json:"hash"`
	Device string                     `json:"device"`
	Folder bool                       `json:"folder"`
	Extra  map[string]json.RawMessage `json:"-"`
}

type File struct {
	Entry Entry
	Body  []byte
}

type Upload struct {
	Path  string
	Body  []byte
	MTime int64
}

const (
	watchKeepaliveInterval = 30 * time.Second
	watchIdleTimeout       = 2 * time.Minute
)

type pingRequest struct {
	Op string `json:"op"`
}

func Snapshot(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState) ([]Entry, error) {
	snapshot, err := SyncEntries(ctx, logger, token, state, nil, false)
	if err != nil {
		return nil, err
	}

	return snapshot.Entries, nil
}

func SyncEntries(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState, cached *CacheState, useCache bool) (CacheState, error) {
	if strings.TrimSpace(token) == "" {
		return CacheState{}, errors.New("missing auth token")
	}

	startVersion := int64(0)
	initial := true
	baselineEntries := []Entry(nil)
	if useCache && cached != nil {
		startVersion = cached.Version
		initial = false
		baselineEntries = append([]Entry(nil), cached.Entries...)
	}

	rawKey, conn, err := dialAndInit(ctx, logger, token, state, startVersion, initial)
	if err != nil {
		return CacheState{}, err
	}
	defer conn.Close()

	entries, version, err := snapshotEntries(logger, conn, rawKey, state, baselineEntries)
	if err != nil {
		return CacheState{}, err
	}

	return CacheState{
		Version: version,
		Entries: entries,
		SavedAt: time.Now().UTC(),
	}, nil
}

func WatchEntries(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState, cached *CacheState, onSnapshot func(CacheState) error) error {
	if strings.TrimSpace(token) == "" {
		return errors.New("missing auth token")
	}
	if onSnapshot == nil {
		return errors.New("missing snapshot callback")
	}

	startVersion := int64(0)
	initial := true
	baselineEntries := []Entry(nil)
	if cached != nil {
		startVersion = cached.Version
		initial = false
		baselineEntries = append([]Entry(nil), cached.Entries...)
	}

	rawKey, conn, err := dialAndInit(ctx, logger, token, state, startVersion, initial)
	if err != nil {
		return err
	}
	defer conn.Close()
	go func() {
		<-ctx.Done()
		_ = conn.Close()
	}()

	keepaliveDone := make(chan struct{})
	defer close(keepaliveDone)
	go watchKeepalive(ctx, logger, conn, keepaliveDone)

	entries, version, err := snapshotEntriesWithReader(logger, conn, rawKey, state, baselineEntries, readWatchJSONMessage)
	if err != nil {
		return err
	}
	if err := onSnapshot(CacheState{
		Version: version,
		Entries: entries,
		SavedAt: time.Now().UTC(),
	}); err != nil {
		return err
	}

	entriesByUID := make(map[int64]Entry, len(entries))
	for _, entry := range entries {
		entriesByUID[entry.UID] = entry
	}

	for {
		payload, err := readWatchJSONMessage(logger, conn)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}

		nextVersion, changed, err := applySnapshotMessage(rawKey, state, entriesByUID, payload)
		if err != nil {
			return err
		}
		if !changed {
			continue
		}
		if nextVersion > 0 {
			version = nextVersion
		}

		nextEntries := make([]Entry, 0, len(entriesByUID))
		for _, entry := range entriesByUID {
			nextEntries = append(nextEntries, entry)
		}
		sort.Slice(nextEntries, func(i, j int) bool {
			if nextEntries[i].Path == nextEntries[j].Path {
				return nextEntries[i].UID < nextEntries[j].UID
			}
			return nextEntries[i].Path < nextEntries[j].Path
		})
		if err := onSnapshot(CacheState{
			Version: version,
			Entries: nextEntries,
			SavedAt: time.Now().UTC(),
		}); err != nil {
			return err
		}
	}
}

func watchKeepalive(ctx context.Context, logger *slog.Logger, conn *websocket.Conn, done <-chan struct{}) {
	ticker := time.NewTicker(watchKeepaliveInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case <-ticker.C:
			if err := writeJSONMessage(logger, conn, pingRequest{Op: "ping"}); err != nil {
				logger.Debug("websocket keepalive failed", "error", err)
				return
			}
		}
	}
}

func ReadFile(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState, targetPath string, cached *CacheState, useCache bool) ([]byte, CacheState, error) {
	files, snapshot, err := ReadFiles(ctx, logger, token, state, []string{targetPath}, cached, useCache)
	if err != nil {
		return nil, CacheState{}, err
	}
	if len(files) != 1 {
		return nil, CacheState{}, fmt.Errorf("remote file %q not found", targetPath)
	}

	return files[0].Body, snapshot, nil
}

func ReadFiles(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState, targetPaths []string, cached *CacheState, useCache bool) ([]File, CacheState, error) {
	return ReadFilesWithProgress(ctx, logger, token, state, targetPaths, cached, useCache, nil)
}

func ReadFilesWithProgress(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState, targetPaths []string, cached *CacheState, useCache bool, onPulled func(path string, pulled int, total int)) ([]File, CacheState, error) {
	files := make([]File, 0, len(targetPaths))
	snapshot, err := ReadFilesStreaming(ctx, logger, token, state, targetPaths, cached, useCache, func(file File, pulled int, total int) error {
		files = append(files, file)
		if onPulled != nil {
			onPulled(file.Entry.Path, pulled, total)
		}
		return nil
	})
	if err != nil {
		return nil, CacheState{}, err
	}
	return files, snapshot, nil
}

func ReadFilesStreaming(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState, targetPaths []string, cached *CacheState, useCache bool, onFile func(file File, pulled int, total int) error) (CacheState, error) {
	if strings.TrimSpace(token) == "" {
		return CacheState{}, errors.New("missing auth token")
	}
	if onFile == nil {
		return CacheState{}, errors.New("missing file callback")
	}

	startVersion := int64(0)
	initial := true
	baselineEntries := []Entry(nil)
	if useCache && cached != nil {
		startVersion = cached.Version
		initial = false
		baselineEntries = append([]Entry(nil), cached.Entries...)
	}

	rawKey, conn, err := dialAndInit(ctx, logger, token, state, startVersion, initial)
	if err != nil {
		return CacheState{}, err
	}
	defer conn.Close()

	entries, version, err := snapshotEntries(logger, conn, rawKey, state, baselineEntries)
	if err != nil {
		return CacheState{}, err
	}

	entriesByPath := make(map[string]Entry, len(entries))
	for _, entry := range entries {
		entriesByPath[entry.Path] = entry
	}

	for i, targetPath := range targetPaths {
		entry, ok := entriesByPath[targetPath]
		if !ok {
			return CacheState{}, fmt.Errorf("remote file %q not found", targetPath)
		}
		if entry.Folder {
			return CacheState{}, fmt.Errorf("%q is a folder", targetPath)
		}

		body, err := pullFile(logger, conn, rawKey, state, targetPath, entry.UID)
		if err != nil {
			return CacheState{}, fmt.Errorf("download %q: %w", targetPath, err)
		}
		if err := VerifyBody(entry, body); err != nil {
			return CacheState{}, fmt.Errorf("download %q: %w", targetPath, err)
		}

		file := File{
			Entry: entry,
			Body:  body,
		}
		if err := onFile(file, i+1, len(targetPaths)); err != nil {
			return CacheState{}, err
		}
	}

	return CacheState{
		Version: version,
		Entries: entries,
		SavedAt: time.Now().UTC(),
	}, nil
}

func pullFile(logger *slog.Logger, conn *websocket.Conn, rawKey []byte, state vaultstore.VaultState, targetPath string, uid int64) ([]byte, error) {
	if err := writeJSONMessage(logger, conn, pullRequest{
		Op:  "pull",
		UID: uid,
	}); err != nil {
		return nil, err
	}

	responseBody, err := readCommandResponse(logger, conn)
	if err != nil {
		return nil, err
	}

	response, err := DecodePullReply(responseBody)
	if err != nil {
		return nil, err
	}
	if response.Deleted {
		return nil, fmt.Errorf("remote file %q was deleted", targetPath)
	}

	bufferCap := 0
	if response.Size > 0 {
		bufferCap = int(response.Size)
	}
	encrypted := make([]byte, 0, bufferCap)
	for i := 0; i < response.Pieces; i++ {
		messageType, chunk, err := conn.ReadMessage()
		if err != nil {
			return nil, fmt.Errorf("read pull chunk: %w", err)
		}

		switch messageType {
		case websocket.BinaryMessage:
			encrypted = append(encrypted, chunk...)
		case websocket.TextMessage:
			logger.Debug("websocket recv", "payload", logutil.RedactJSON(chunk))

			var msg serverMessage
			if err := json.Unmarshal(chunk, &msg); err != nil {
				return nil, fmt.Errorf("decode unexpected text frame: %w", err)
			}
			if msg.Op == "pong" {
				i--
				continue
			}
			if text := websocketErrorText(chunk, msg); text != "" {
				return nil, fmt.Errorf("server refused: %s", text)
			}
			return nil, fmt.Errorf("unexpected text frame during pull: %s", strings.TrimSpace(string(chunk)))
		default:
			return nil, fmt.Errorf("unexpected websocket message type %d during pull", messageType)
		}
	}

	if int64(len(encrypted)) != response.Size {
		return nil, fmt.Errorf("received %d bytes, server announced %d", len(encrypted), response.Size)
	}

	return vaultcrypto.DecodeFileBody(rawKey, state.EncryptionVersion, encrypted)
}

func dialAndInit(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState, version int64, initial bool) ([]byte, *websocket.Conn, error) {
	codec, err := NewCodec(state)
	if err != nil {
		return nil, nil, err
	}

	wsURL, err := WebsocketURL(state.Host)
	if err != nil {
		return nil, nil, err
	}

	logger.Debug("websocket connect", "url", wsURL)
	headers := map[string][]string{
		"User-Agent": {clientmeta.UserAgent()},
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		return nil, nil, fmt.Errorf("connect websocket: %w", err)
	}

	if err := writeJSONMessage(logger, conn, codec.Init(token, version, initial)); err != nil {
		conn.Close()
		return nil, nil, err
	}

	if err := awaitInitOK(logger, conn); err != nil {
		conn.Close()
		return nil, nil, err
	}

	return codec.rawKey, conn, nil
}

func snapshotEntries(logger *slog.Logger, conn *websocket.Conn, rawKey []byte, state vaultstore.VaultState, baseline []Entry) ([]Entry, int64, error) {
	return snapshotEntriesWithReader(logger, conn, rawKey, state, baseline, readJSONMessage)
}

func snapshotEntriesWithReader(logger *slog.Logger, conn *websocket.Conn, rawKey []byte, state vaultstore.VaultState, baseline []Entry, read func(*slog.Logger, *websocket.Conn) ([]byte, error)) ([]Entry, int64, error) {
	entriesByUID := make(map[int64]Entry, len(baseline))
	for _, entry := range baseline {
		entriesByUID[entry.UID] = entry
	}

	for {
		payload, err := read(logger, conn)
		if err != nil {
			return nil, 0, err
		}

		var msg serverMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			return nil, 0, fmt.Errorf("decode websocket message: %w", err)
		}

		if msg.Op == "ready" {
			var ready struct {
				Op      string `json:"op"`
				Version int64  `json:"version"`
			}
			if err := json.Unmarshal(payload, &ready); err != nil {
				return nil, 0, fmt.Errorf("decode ready message: %w", err)
			}

			entries := make([]Entry, 0, len(entriesByUID))
			for _, entry := range entriesByUID {
				entries = append(entries, entry)
			}
			sort.Slice(entries, func(i, j int) bool {
				if entries[i].Path == entries[j].Path {
					return entries[i].UID < entries[j].UID
				}
				return entries[i].Path < entries[j].Path
			})
			return entries, ready.Version, nil
		}

		_, _, err = applySnapshotMessage(rawKey, state, entriesByUID, payload)
		if err != nil {
			return nil, 0, err
		}
	}
}

func applySnapshotMessage(rawKey []byte, state vaultstore.VaultState, entriesByUID map[int64]Entry, payload []byte) (int64, bool, error) {
	var msg serverMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		return 0, false, fmt.Errorf("decode websocket message: %w", err)
	}

	switch msg.Op {
	case "pong":
		return 0, false, nil
	case "ready":
		var ready struct {
			Op      string `json:"op"`
			Version int64  `json:"version"`
		}
		if err := json.Unmarshal(payload, &ready); err != nil {
			return 0, false, fmt.Errorf("decode ready message: %w", err)
		}
		return ready.Version, true, nil
	case "push":
		push, err := Codec{rawKey: rawKey, state: state}.DecodePush(payload)
		if err != nil {
			return 0, false, err
		}

		if push.Deleted {
			changed := false
			if push.UID != 0 {
				if _, exists := entriesByUID[push.UID]; exists {
					delete(entriesByUID, push.UID)
					changed = true
				}
			}
			for uid, entry := range entriesByUID {
				if push.Path != "" && entry.Path == push.Path {
					delete(entriesByUID, uid)
					changed = true
				}
			}
			return push.Cursor, changed, nil
		}

		push.Extra = entriesByUID[push.UID].Extra
		for uid, entry := range entriesByUID {
			if uid != push.UID && entry.Path == push.Path {
				delete(entriesByUID, uid)
			}
		}
		entriesByUID[push.UID] = push.Entry
		return push.Cursor, true, nil
	default:
		if msg.Status == "err" || msg.Res == "err" {
			return 0, false, errors.New(strings.TrimSpace(msg.Msg))
		}
		return 0, false, nil
	}
}

func awaitInitOK(logger *slog.Logger, conn *websocket.Conn) error {
	for {
		payload, err := readJSONMessage(logger, conn)
		if err != nil {
			return err
		}

		var msg serverMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			return fmt.Errorf("decode init response: %w", err)
		}

		if msg.Op == "pong" {
			continue
		}

		if msg.Res == "ok" {
			return nil
		}

		if msg.Status == "err" || msg.Res == "err" {
			if strings.TrimSpace(msg.Msg) == "" {
				return errors.New("websocket init failed")
			}
			return errors.New(strings.TrimSpace(msg.Msg))
		}

		return fmt.Errorf("unexpected websocket init response: %s", strings.TrimSpace(string(payload)))
	}
}

func writeJSONMessage(logger *slog.Logger, conn *websocket.Conn, message any) error {
	body, err := json.MarshalIndent(message, "", "  ")
	if err != nil {
		return fmt.Errorf("encode websocket message: %w", err)
	}

	logger.Debug("websocket send", "payload", logutil.RedactJSON(body))
	if err := conn.WriteMessage(websocket.TextMessage, body); err != nil {
		return fmt.Errorf("send websocket message: %w", err)
	}

	return nil
}

func readJSONMessage(logger *slog.Logger, conn *websocket.Conn) ([]byte, error) {
	messageType, body, err := conn.ReadMessage()
	if err != nil {
		return nil, fmt.Errorf("read websocket message: %w", err)
	}

	if messageType != websocket.TextMessage {
		return nil, fmt.Errorf("unexpected websocket message type %d", messageType)
	}

	logger.Debug("websocket recv", "payload", logutil.RedactJSON(body))

	return body, nil
}

func readWatchJSONMessage(logger *slog.Logger, conn *websocket.Conn) ([]byte, error) {
	return readWatchJSONMessageWithTimeout(logger, conn, watchIdleTimeout)
}

func readWatchJSONMessageWithTimeout(logger *slog.Logger, conn *websocket.Conn, idleTimeout time.Duration) ([]byte, error) {
	if err := conn.SetReadDeadline(time.Now().Add(idleTimeout)); err != nil {
		return nil, fmt.Errorf("set websocket read deadline: %w", err)
	}
	return readJSONMessage(logger, conn)
}

func readCommandResponse(logger *slog.Logger, conn *websocket.Conn) ([]byte, error) {
	for {
		body, err := readJSONMessage(logger, conn)
		if err != nil {
			return nil, err
		}

		var msg serverMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			return body, nil
		}

		switch msg.Op {
		case "pong", "push", "ready":
			logger.Debug("skipping event while awaiting command response", "op", msg.Op)
			continue
		default:
			return body, nil
		}
	}
}

func PutFiles(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState, uploads []Upload, cached *CacheState, useCache bool) (CacheState, error) {
	if strings.TrimSpace(token) == "" {
		return CacheState{}, errors.New("missing auth token")
	}

	startVersion := int64(0)
	initial := true
	baselineEntries := []Entry(nil)
	if useCache && cached != nil {
		startVersion = cached.Version
		initial = false
		baselineEntries = append([]Entry(nil), cached.Entries...)
	}

	rawKey, conn, err := dialAndInit(ctx, logger, token, state, startVersion, initial)
	if err != nil {
		return CacheState{}, err
	}
	defer conn.Close()

	entries, _, err := snapshotEntries(logger, conn, rawKey, state, baselineEntries)
	if err != nil {
		return CacheState{}, err
	}

	entriesByPath := make(map[string]Entry, len(entries))
	for _, entry := range entries {
		entriesByPath[entry.Path] = entry
	}

	if err := ensureRemoteDirectories(logger, conn, rawKey, state, entriesByPath, uploads); err != nil {
		return CacheState{}, err
	}

	for _, upload := range uploads {
		if err := putSingleFile(logger, conn, rawKey, state, entriesByPath, upload); err != nil {
			return CacheState{}, err
		}
	}

	updatedEntries := make([]Entry, 0, len(entriesByPath))
	for _, entry := range entriesByPath {
		updatedEntries = append(updatedEntries, entry)
	}
	sort.Slice(updatedEntries, func(i, j int) bool {
		if updatedEntries[i].Path == updatedEntries[j].Path {
			return updatedEntries[i].UID < updatedEntries[j].UID
		}
		return updatedEntries[i].Path < updatedEntries[j].Path
	})

	nextVersion := startVersion
	if !useCache || cached == nil {
		nextVersion = 0
	}

	return CacheState{
		Version: nextVersion,
		Entries: updatedEntries,
		SavedAt: time.Now().UTC(),
	}, nil
}

func RemoveFiles(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState, paths []string, baseline CacheState) (CacheState, error) {
	if strings.TrimSpace(token) == "" {
		return CacheState{}, errors.New("missing auth token")
	}

	entriesByPath := make(map[string]Entry, len(baseline.Entries))
	for _, entry := range baseline.Entries {
		entriesByPath[entry.Path] = entry
	}

	for _, targetPath := range paths {
		entry, exists := entriesByPath[targetPath]
		if !exists {
			return CacheState{}, fmt.Errorf("remote file %q not found", targetPath)
		}
		if entry.Folder {
			return CacheState{}, fmt.Errorf("%q is a folder", targetPath)
		}
	}

	startVersion := baseline.Version
	initial := startVersion == 0

	rawKey, conn, err := dialAndInit(ctx, logger, token, state, startVersion, initial)
	if err != nil {
		return CacheState{}, err
	}
	defer conn.Close()

	for _, targetPath := range paths {
		entry := entriesByPath[targetPath]

		req, err := Codec{rawKey: rawKey, state: state}.DeletePush(targetPath, entry.CTime, entry.MTime)
		if err != nil {
			return CacheState{}, err
		}
		if err := sendPush(logger, conn, req, nil); err != nil {
			return CacheState{}, fmt.Errorf("remove %q: %w", targetPath, err)
		}

		delete(entriesByPath, targetPath)
		logger.Info("removed remote file", "path", targetPath)
	}

	updatedEntries := make([]Entry, 0, len(entriesByPath))
	for _, entry := range entriesByPath {
		updatedEntries = append(updatedEntries, entry)
	}
	sort.Slice(updatedEntries, func(i, j int) bool {
		if updatedEntries[i].Path == updatedEntries[j].Path {
			return updatedEntries[i].UID < updatedEntries[j].UID
		}
		return updatedEntries[i].Path < updatedEntries[j].Path
	})

	extra := map[string]json.RawMessage(nil)
	if len(baseline.Extra) != 0 {
		extra = make(map[string]json.RawMessage, len(baseline.Extra))
		for key, value := range baseline.Extra {
			extra[key] = value
		}
	}

	return CacheState{
		SchemaVersion: baseline.SchemaVersion,
		Version:       startVersion,
		Entries:       updatedEntries,
		SavedAt:       time.Now().UTC(),
		Extra:         extra,
	}, nil
}

func MoveFile(ctx context.Context, logger *slog.Logger, token string, state vaultstore.VaultState, sourcePath string, targetPath string, baseline CacheState) (CacheState, error) {
	if strings.TrimSpace(token) == "" {
		return CacheState{}, errors.New("missing auth token")
	}

	entriesByPath := make(map[string]Entry, len(baseline.Entries))
	for _, entry := range baseline.Entries {
		entriesByPath[entry.Path] = entry
	}

	source, exists := entriesByPath[sourcePath]
	if !exists {
		return CacheState{}, fmt.Errorf("remote file %q not found", sourcePath)
	}
	if source.Folder {
		return CacheState{}, fmt.Errorf("%q is a folder", sourcePath)
	}
	if existing, exists := entriesByPath[targetPath]; exists {
		if existing.Folder {
			return CacheState{}, fmt.Errorf("remote path %q exists as a folder", targetPath)
		}
		return CacheState{}, fmt.Errorf("remote path %q already exists", targetPath)
	}

	startVersion := baseline.Version
	initial := startVersion == 0

	rawKey, conn, err := dialAndInit(ctx, logger, token, state, startVersion, initial)
	if err != nil {
		return CacheState{}, err
	}
	defer conn.Close()

	if err := ensureRemoteDirectories(logger, conn, rawKey, state, entriesByPath, []Upload{{Path: targetPath}}); err != nil {
		return CacheState{}, err
	}

	encodedPath, err := vaultcrypto.EncodeMetadata(rawKey, state.Salt, state.EncryptionVersion, targetPath)
	if err != nil {
		return CacheState{}, fmt.Errorf("encode target file path %q: %w", targetPath, err)
	}

	encodedRelatedPath, err := vaultcrypto.EncodeMetadata(rawKey, state.Salt, state.EncryptionVersion, sourcePath)
	if err != nil {
		return CacheState{}, fmt.Errorf("encode source file path %q: %w", sourcePath, err)
	}

	encodedHash := ""
	if strings.TrimSpace(source.Hash) != "" {
		encodedHash, err = vaultcrypto.EncodeMetadata(rawKey, state.Salt, state.EncryptionVersion, source.Hash)
		if err != nil {
			return CacheState{}, fmt.Errorf("encode file hash for %q: %w", sourcePath, err)
		}
	}
	size := source.Size
	if size < 0 {
		size = 0
	}
	pieces := source.Pieces
	if pieces <= 0 && size > 0 {
		pieces = int((size + PieceSize - 1) / PieceSize)
	}

	extension := strings.TrimPrefix(path.Ext(targetPath), ".")
	if err := sendPush(logger, conn, PushRequest{
		Op:          "push",
		Path:        encodedPath,
		RelatedPath: &encodedRelatedPath,
		Extension:   extension,
		Hash:        encodedHash,
		CTime:       source.CTime,
		MTime:       source.MTime,
		Folder:      false,
		Deleted:     false,
		Size:        &size,
		Pieces:      &pieces,
	}, nil); err != nil {
		return CacheState{}, fmt.Errorf("move %q to %q: %w", sourcePath, targetPath, err)
	}
	if err := sendPush(logger, conn, PushRequest{
		Op:        "push",
		Path:      encodedRelatedPath,
		Extension: strings.TrimPrefix(path.Ext(sourcePath), "."),
		Hash:      "",
		CTime:     source.CTime,
		MTime:     source.MTime,
		Folder:    false,
		Deleted:   true,
	}, nil); err != nil && !isRemoteNotFoundError(err) {
		return CacheState{}, fmt.Errorf("remove original path %q after move: %w", sourcePath, err)
	}

	delete(entriesByPath, sourcePath)
	source.Path = targetPath
	entriesByPath[targetPath] = source
	logger.Info("moved remote file", "from", sourcePath, "to", targetPath)

	updatedEntries := make([]Entry, 0, len(entriesByPath))
	for _, entry := range entriesByPath {
		updatedEntries = append(updatedEntries, entry)
	}
	sort.Slice(updatedEntries, func(i, j int) bool {
		if updatedEntries[i].Path == updatedEntries[j].Path {
			return updatedEntries[i].UID < updatedEntries[j].UID
		}
		return updatedEntries[i].Path < updatedEntries[j].Path
	})

	extra := map[string]json.RawMessage(nil)
	if len(baseline.Extra) != 0 {
		extra = make(map[string]json.RawMessage, len(baseline.Extra))
		for key, value := range baseline.Extra {
			extra[key] = value
		}
	}

	return CacheState{
		SchemaVersion: baseline.SchemaVersion,
		Version:       startVersion,
		Entries:       updatedEntries,
		SavedAt:       time.Now().UTC(),
		Extra:         extra,
	}, nil
}

func ensureRemoteDirectories(logger *slog.Logger, conn *websocket.Conn, rawKey []byte, state vaultstore.VaultState, entriesByPath map[string]Entry, uploads []Upload) error {
	required := make(map[string]struct{})
	for _, upload := range uploads {
		dir := path.Dir(upload.Path)
		for dir != "." && dir != "/" {
			required[dir] = struct{}{}
			dir = path.Dir(dir)
		}
	}

	dirs := make([]string, 0, len(required))
	for dir := range required {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)

	for _, dir := range dirs {
		if existing, ok := entriesByPath[dir]; ok {
			if !existing.Folder {
				return fmt.Errorf("remote path %q exists as a file", dir)
			}
			continue
		}

		req, err := Codec{rawKey: rawKey, state: state}.FolderPush(dir)
		if err != nil {
			return err
		}
		if err := sendPush(logger, conn, req, nil); err != nil {
			return fmt.Errorf("create remote folder %q: %w", dir, err)
		}

		entriesByPath[dir] = Entry{Path: dir, Folder: true}
	}

	return nil
}

func putSingleFile(logger *slog.Logger, conn *websocket.Conn, rawKey []byte, state vaultstore.VaultState, entriesByPath map[string]Entry, upload Upload) error {
	existing, exists := entriesByPath[upload.Path]
	if exists && existing.Folder {
		return fmt.Errorf("remote path %q exists as a folder", upload.Path)
	}

	hashHex := vaultcrypto.PlaintextHash(upload.Body)
	if exists && existing.Hash == hashHex {
		logger.Info("skipping unchanged file", "path", upload.Path)
		return nil
	}

	codec := Codec{rawKey: rawKey, state: state}
	encryptedBody, err := codec.EncryptBody(upload.Body)
	if err != nil {
		return fmt.Errorf("encrypt file body %q: %w", upload.Path, err)
	}

	ctime := upload.MTime
	if exists && existing.CTime > 0 {
		ctime = existing.CTime
	}

	req, err := codec.FilePush(upload.Path, hashHex, len(encryptedBody), ctime, upload.MTime)
	if err != nil {
		return err
	}
	if err := sendPush(logger, conn, req, encryptedBody); err != nil {
		return fmt.Errorf("upload %q: %w", upload.Path, err)
	}

	entriesByPath[upload.Path] = Entry{
		Path:   upload.Path,
		Size:   int64(len(upload.Body)),
		Pieces: *req.Pieces,
		Hash:   hashHex,
		CTime:  ctime,
		MTime:  upload.MTime,
		Folder: false,
	}
	logger.Info("uploaded file", "path", upload.Path, "bytes", len(upload.Body))

	return nil
}

func sendPush(logger *slog.Logger, conn *websocket.Conn, req PushRequest, encryptedBody []byte) error {
	if err := writeJSONMessage(logger, conn, req); err != nil {
		return err
	}

	responseBody, err := readCommandResponse(logger, conn)
	if err != nil {
		return err
	}

	done, err := CheckPushReply(responseBody)
	if done || err != nil {
		return err
	}
	if len(encryptedBody) == 0 {
		return fmt.Errorf("unexpected push response %.200s for metadata-only operation", strings.TrimSpace(string(responseBody)))
	}

	for start := 0; start < len(encryptedBody); start += PieceSize {
		end := start + PieceSize
		if end > len(encryptedBody) {
			end = len(encryptedBody)
		}

		chunk := encryptedBody[start:end]
		logger.Debug("websocket send binary", "bytes", len(chunk))
		if err := conn.WriteMessage(websocket.BinaryMessage, chunk); err != nil {
			return fmt.Errorf("send push chunk: %w", err)
		}

		ackBody, err := readCommandResponse(logger, conn)
		if err != nil {
			return err
		}

		if err := CheckPieceReply(ackBody); err != nil {
			return err
		}
	}

	return nil
}

func isRemoteNotFoundError(err error) bool {
	if err == nil {
		return false
	}

	text := strings.ToLower(strings.TrimSpace(err.Error()))
	return strings.Contains(text, "not found") || strings.Contains(text, "unknown file")
}
