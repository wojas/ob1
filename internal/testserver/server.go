package testserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/wojas/ob1/internal/obsidianapi"
	"github.com/wojas/ob1/internal/vaultcrypto"
	"github.com/wojas/ob1/internal/vaultstore"
)

const (
	defaultEmail         = "test@example.com"
	defaultPassword      = "account-password"
	defaultToken         = "test-token"
	defaultVaultPassword = "vault-password"
	defaultVaultID       = "vault-1"
	defaultVaultName     = "Test Vault"
	defaultVaultSalt     = "test-vault-salt"
	defaultDevice        = "test-server"

	// defaultPerFileMax is the limit the official client assumes when the
	// server does not send one.
	defaultPerFileMax = 199 * 1024 * 1024

	pieceSize = 2 * 1024 * 1024
)

type Options struct {
	Email         string
	Password      string
	Token         string
	VaultPassword string
	VaultID       string
	VaultName     string
	VaultSalt     string
	InitialFiles  map[string][]byte
	// PerFileMax is sent in the init reply and enforced on the encrypted size
	// of uploads. Zero means the default of 199 MiB.
	PerFileMax int64
	// IdleClose makes the server close a connection this long after the last
	// message of the client; websocket pings and pongs do not count. The real
	// server does it after about two minutes. Zero means never.
	IdleClose time.Duration
}

type Server struct {
	server *httptest.Server

	email         string
	password      string
	token         string
	vaultPassword string
	rawKey        []byte
	keyHash       string
	vault         obsidianapi.Vault
	userInfo      map[string]any

	mu         sync.Mutex
	perFileMax int64
	idleClose  time.Duration
	signOuts   int
	hook       Hook
	noEcho     bool
	other      string          // see SetDevice
	garbled    map[string]bool // see SetGarbled
	fullRename bool            // see SetRenameNeedsBody
	refusal    int             // see SetRefusal
	retryAfter string
	traffic    Traffic
	accepted   int
	clients    map[*client]bool // open connections; true once subscribed to live events

	// lastUID is the uid of the newest revision and also the sync cursor.
	lastUID     int64
	entriesByID map[int64]*entry  // every revision, tombstones included
	latest      map[string]*entry // newest revision per path, tombstones included
	entriesBy   map[string]*entry // what currently exists
}

// entry is one revision of a path. Entries are never changed after commit.
type entry struct {
	UID         int64
	Path        string
	RelatedPath string
	Folder      bool
	Deleted     bool
	Body        []byte
	CTime       int64
	MTime       int64
	Device      string
	Stored      int64 // when the server stored it
}

type pushEnvelope struct {
	Op      string `json:"op"`
	UID     int64  `json:"uid"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Hash    string `json:"hash"`
	CTime   int64  `json:"ctime"`
	MTime   int64  `json:"mtime"`
	Device  string `json:"device"`
	Folder  bool   `json:"folder"`
	Deleted bool   `json:"deleted"`
}

type pullRequest struct {
	Op  string `json:"op"`
	UID int64  `json:"uid"`
}

type historyRequest struct {
	Path string `json:"path"`
}

type historyItem struct {
	UID         int64   `json:"uid"`
	TS          int64   `json:"ts"`
	Path        string  `json:"path"`
	RelatedPath *string `json:"relatedpath"`
	Size        *int64  `json:"size"` // null for a tombstone
	Device      string  `json:"device"`
	Folder      bool    `json:"folder"`
	Deleted     bool    `json:"deleted"`
}

type pushRequest struct {
	Op          string  `json:"op"`
	Path        string  `json:"path"`
	RelatedPath *string `json:"relatedpath"`
	Hash        string  `json:"hash"`
	CTime       int64   `json:"ctime"`
	MTime       int64   `json:"mtime"`
	Folder      bool    `json:"folder"`
	Deleted     bool    `json:"deleted"`
	Size        int64   `json:"size"`
	Pieces      int     `json:"pieces"`
	Extension   string  `json:"extension"`
}

type pendingUpload struct {
	path     string
	related  string
	ctime    int64
	mtime    int64
	size     int64
	pieces   int
	received int
	hash     string
	buffer   bytes.Buffer
}

type sessionRequest struct {
	Token string `json:"token"`
}

type signInRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
	MFA      string `json:"mfa"`
}

type vaultListRequest struct {
	Token string `json:"token"`
}

type vaultAccessRequest struct {
	Token             string `json:"token"`
	VaultUID          string `json:"vault_uid"`
	KeyHash           string `json:"keyhash"`
	Host              string `json:"host"`
	EncryptionVersion int    `json:"encryption_version"`
}

type initRequest struct {
	Op                string `json:"op"`
	Token             string `json:"token"`
	ID                string `json:"id"`
	KeyHash           string `json:"keyhash"`
	Version           int64  `json:"version"`
	Initial           bool   `json:"initial"`
	Device            string `json:"device"`
	EncryptionVersion int    `json:"encryption_version"`
}

func New(opts Options) (*Server, error) {
	s := &Server{
		email:         withDefault(opts.Email, defaultEmail),
		password:      withDefault(opts.Password, defaultPassword),
		token:         withDefault(opts.Token, defaultToken),
		vaultPassword: withDefault(opts.VaultPassword, defaultVaultPassword),
		perFileMax:    opts.PerFileMax,
		idleClose:     opts.IdleClose,
		clients:       make(map[*client]bool),
		garbled:       make(map[string]bool),
		lastUID:       100,
		entriesByID:   make(map[int64]*entry),
		latest:        make(map[string]*entry),
		entriesBy:     make(map[string]*entry),
	}

	if s.perFileMax <= 0 {
		s.perFileMax = defaultPerFileMax
	}

	rawKey, err := deriveKey(s.vaultPassword, withDefault(opts.VaultSalt, defaultVaultSalt))
	if err != nil {
		return nil, err
	}
	keyHash, err := vaultcrypto.KeyHash(rawKey, withDefault(opts.VaultSalt, defaultVaultSalt), obsidianapi.SupportedEncryptionVersion)
	if err != nil {
		return nil, err
	}

	s.rawKey = rawKey
	s.keyHash = keyHash
	s.vault = obsidianapi.Vault{
		ID:                withDefault(opts.VaultID, defaultVaultID),
		Name:              withDefault(opts.VaultName, defaultVaultName),
		Region:            "test",
		Salt:              withDefault(opts.VaultSalt, defaultVaultSalt),
		EncryptionVersion: obsidianapi.SupportedEncryptionVersion,
	}
	s.userInfo = map[string]any{
		"name":  "Test User",
		"email": s.email,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/user/signin", s.handleSignIn)
	mux.HandleFunc("/user/signout", s.handleSignOut)
	mux.HandleFunc("/user/info", s.handleUserInfo)
	mux.HandleFunc("/vault/list", s.handleVaultList)
	mux.HandleFunc("/vault/access", s.handleVaultAccess)
	mux.HandleFunc("/ws", s.handleWebsocket)

	s.server = httptest.NewServer(mux)
	s.vault.Host = strings.Replace(s.server.URL, "http://", "ws://", 1) + "/ws"

	seedPaths := make([]string, 0, len(opts.InitialFiles))
	for filePath := range opts.InitialFiles {
		seedPaths = append(seedPaths, filePath)
	}
	sort.Strings(seedPaths)
	for _, filePath := range seedPaths {
		if err := s.SetFileBody(filePath, opts.InitialFiles[filePath]); err != nil {
			s.server.Close()
			return nil, err
		}
	}

	return s, nil
}

var derivedKeys sync.Map

// deriveKey remembers keys, because deriving one takes most of the time of a
// test that runs with the race detector.
func deriveKey(password string, salt string) ([]byte, error) {
	id := [2]string{password, salt}
	if key, ok := derivedKeys.Load(id); ok {
		return key.([]byte), nil
	}
	key, err := vaultcrypto.DeriveKey(password, salt)
	if err == nil {
		derivedKeys.Store(id, key)
	}
	return key, err
}

func (s *Server) Close() {
	if s == nil || s.server == nil {
		return
	}

	s.DropConnections()
	s.server.Close()
}

func (s *Server) APIBaseURL() string {
	return s.server.URL
}

func (s *Server) Email() string {
	return s.email
}

func (s *Server) AccountPassword() string {
	return s.password
}

func (s *Server) VaultPassword() string {
	return s.vaultPassword
}

func (s *Server) VaultID() string {
	return s.vault.ID
}

// Token returns the account token that a sign in gives.
func (s *Server) Token() string {
	return s.token
}

// VaultState returns the vault configuration that "vault setup" would store for
// a device with that name.
func (s *Server) VaultState(device string) vaultstore.VaultState {
	return vaultstore.VaultState{
		VaultID:           s.vault.ID,
		VaultName:         s.vault.Name,
		Host:              s.vault.Host,
		Region:            s.vault.Region,
		EncryptionVersion: s.vault.EncryptionVersion,
		EncryptionKey:     vaultcrypto.EncodeKey(s.rawKey),
		Salt:              s.vault.Salt,
		KeyHash:           s.keyHash,
		DeviceName:        device,
		UserEmail:         s.email,
	}
}

func (s *Server) SignOutCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.signOuts
}

func (s *Server) FileBody(filePath string) ([]byte, bool) {
	normalized := normalizePath(filePath)
	if normalized == "" {
		return nil, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	current, ok := s.entriesBy[normalized]
	if !ok || current.Folder {
		return nil, false
	}

	return append([]byte(nil), current.Body...), true
}

// Contents returns the bodies of all files, and all folders with an empty body
// and a slash at the end of the path.
func (s *Server) Contents() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]string, len(s.entriesBy))
	for filePath, current := range s.entriesBy {
		if current.Folder {
			filePath += "/"
		}
		out[filePath] = string(current.Body)
	}
	return out
}

// SetFileBody creates or changes a file as another device would. Open
// connections receive a push event.
func (s *Server) SetFileBody(filePath string, body []byte) error {
	now := time.Now().UTC().UnixMilli()
	return s.putFile(nil, filePath, body, now, now, "")
}

// SetFileBodyAt is SetFileBody with a modification time.
func (s *Server) SetFileBodyAt(filePath string, body []byte, mtime time.Time) error {
	return s.putFile(nil, filePath, body, mtime.UnixMilli(), mtime.UnixMilli(), "")
}

// RenameFile renames a file as another device would: a push for the new path, then a
// tombstone for the old one.
func (s *Server) RenameFile(from string, to string) error {
	source, target := normalizePath(from), normalizePath(to)
	if source == "" || target == "" {
		return errors.New("invalid path")
	}
	if err := s.copyFileFromRelatedPath(nil, source, target, 0, 0); err != nil {
		return err
	}

	s.deletePath(nil, source)
	return nil
}

// DeleteFile deletes a file, or a folder without its children, as another
// device would. Open connections receive a push event with deleted set.
func (s *Server) DeleteFile(filePath string) error {
	normalized := normalizePath(filePath)
	if normalized == "" {
		return errors.New("invalid path")
	}

	s.deletePath(nil, normalized)
	return nil
}

func (s *Server) handleSignIn(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		http.NotFound(w, r)
		return
	}

	var req signInRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Email != s.email || req.Password != s.password {
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"token": s.token,
		"user":  s.userInfo,
	})
}

func (s *Server) handleSignOut(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}

	var req sessionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Token != s.token {
		writeError(w, http.StatusUnauthorized, "invalid token")
		return
	}

	s.mu.Lock()
	s.signOuts++
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleUserInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}

	var req sessionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Token != s.token {
		writeError(w, http.StatusUnauthorized, "invalid token")
		return
	}

	writeJSON(w, http.StatusOK, s.userInfo)
}

func (s *Server) handleVaultList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}

	var req vaultListRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Token != s.token {
		writeError(w, http.StatusUnauthorized, "invalid token")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"vaults": []obsidianapi.Vault{s.vault},
		"shared": []obsidianapi.Vault{},
	})
}

func (s *Server) handleVaultAccess(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}

	var req vaultAccessRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	switch {
	case req.Token != s.token:
		writeError(w, http.StatusUnauthorized, "invalid token")
	case req.VaultUID != s.vault.ID:
		writeError(w, http.StatusBadRequest, "unknown vault")
	case req.KeyHash != s.keyHash:
		writeError(w, http.StatusUnauthorized, "invalid keyhash")
	case req.Host != s.vault.Host:
		writeError(w, http.StatusBadRequest, "unexpected host")
	case req.EncryptionVersion != s.vault.EncryptionVersion:
		writeError(w, http.StatusBadRequest, "unsupported encryption version")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (s *Server) handleWebsocket(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.traffic.Attempts++
	refusal, retryAfter := s.refusal, s.retryAfter
	s.mu.Unlock()
	if refusal != 0 {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(refusal)
		return
	}

	upgrader := websocket.Upgrader{
		CheckOrigin: func(_ *http.Request) bool {
			return true
		},
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	s.mu.Lock()
	s.accepted++
	c := &client{conn: conn, number: s.accepted, device: defaultDevice}
	s.clients[c] = false
	s.mu.Unlock()
	defer s.unregister(c)

	_, body, err := conn.ReadMessage()
	if err != nil {
		return
	}

	var initReq initRequest
	if err := json.Unmarshal(body, &initReq); err != nil {
		_ = c.sendJSON(map[string]any{"res": "err", "msg": "invalid init"})
		return
	}
	switch {
	case initReq.Op != "init":
		_ = c.sendJSON(map[string]any{"res": "err", "msg": "missing init"})
		return
	case initReq.Token != s.token:
		_ = c.sendJSON(map[string]any{"res": "err", "msg": "invalid token"})
		return
	case initReq.ID != s.vault.ID:
		_ = c.sendJSON(map[string]any{"res": "err", "msg": "unknown vault"})
		return
	case initReq.KeyHash != s.keyHash:
		_ = c.sendJSON(map[string]any{"res": "err", "msg": "invalid keyhash"})
		return
	case initReq.EncryptionVersion != s.vault.EncryptionVersion:
		_ = c.sendJSON(map[string]any{"res": "err", "msg": "unsupported encryption version"})
		return
	}
	c.device = withDefault(initReq.Device, defaultDevice)

	fault, handle := s.runHook(c, Event{Conn: c.number, Op: "init", Initial: initReq.Initial})
	if fault.Reply != "" || fault.LoseReply {
		return
	}
	if handle {
		if err := c.sendJSON(map[string]any{"res": "ok", "perFileMax": s.perFileMax, "userId": 1}); err != nil {
			return
		}
		if fault, handle = s.runHook(c, Event{Conn: c.number, Op: "replay", Initial: initReq.Initial}); handle {
			if err := s.replay(c, initReq.Version, initReq.Initial); err != nil {
				return
			}
		}
	}
	if fault.LoseReply {
		return
	}

	var pending *pendingUpload
	for {
		if s.idleClose > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(s.idleClose))
		}
		messageType, message, err := conn.ReadMessage()
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				_ = conn.WriteControl(websocket.CloseMessage, nil, time.Now().Add(time.Second))
			}
			return
		}
		if c.isMuted() {
			continue
		}

		switch messageType {
		case websocket.TextMessage:
			var envelope struct {
				Op string `json:"op"`
			}
			if err := json.Unmarshal(message, &envelope); err != nil {
				_ = c.sendJSON(map[string]any{"res": "err", "msg": "invalid request"})
				return
			}

			switch envelope.Op {
			case "ping":
				fault, handle := s.runHook(c, Event{Conn: c.number, Op: "ping"})
				if !handle {
					continue
				}
				if err := c.sendJSON(map[string]any{"op": "pong"}); err != nil || fault.LoseReply {
					return
				}
			case "pull":
				var req pullRequest
				if err := json.Unmarshal(message, &req); err != nil {
					_ = c.sendJSON(map[string]any{"res": "err", "msg": "invalid pull"})
					return
				}
				fault, handle := s.runHook(c, Event{Conn: c.number, Op: "pull", Path: s.pathOfUID(req.UID)})
				if !handle {
					continue
				}
				if err := s.handlePull(c, req, fault); err != nil {
					_ = c.sendJSON(map[string]any{"res": "err", "msg": err.Error()})
					return
				}
				if fault.LoseReply {
					return
				}
			case "history":
				var req historyRequest
				if err := json.Unmarshal(message, &req); err != nil {
					_ = c.sendJSON(map[string]any{"res": "err", "msg": "invalid history"})
					return
				}
				decodedPath, err := vaultcrypto.DecodeMetadata(s.rawKey, s.vault.Salt, s.vault.EncryptionVersion, req.Path)
				if err != nil {
					_ = c.sendJSON(map[string]any{"res": "err", "msg": "decode path: " + err.Error()})
					return
				}
				fault, handle := s.runHook(c, Event{Conn: c.number, Op: "history", Path: decodedPath})
				if !handle {
					continue
				}
				if err := s.handleHistory(c, normalizePath(decodedPath)); err != nil || fault.LoseReply {
					return
				}
			case "push":
				var req pushRequest
				if err := json.Unmarshal(message, &req); err != nil {
					_ = c.sendJSON(map[string]any{"res": "err", "msg": "invalid push"})
					return
				}
				decodedPath, err := vaultcrypto.DecodeMetadata(s.rawKey, s.vault.Salt, s.vault.EncryptionVersion, req.Path)
				if err != nil {
					_ = c.sendJSON(map[string]any{"res": "err", "msg": "decode path: " + err.Error()})
					return
				}
				fault, handle := s.runHook(c, Event{Conn: c.number, Op: "push", Path: decodedPath, Deleted: req.Deleted, Size: req.Size})
				if !handle {
					continue
				}
				pending, err = s.handlePushStart(c, decodedPath, req)
				if err != nil {
					_ = c.sendJSON(map[string]any{"res": "err", "msg": err.Error()})
					return
				}
				if fault.LoseReply {
					return
				}
			default:
				_ = c.sendJSON(map[string]any{"res": "err", "msg": "unsupported operation"})
				return
			}
		case websocket.BinaryMessage:
			if pending == nil {
				_ = c.sendJSON(map[string]any{"res": "err", "msg": "unexpected binary frame"})
				return
			}

			pending.received++
			fault, handle := s.runHook(c, Event{Conn: c.number, Op: "chunk", Path: pending.path, Chunk: pending.received})
			if !handle {
				pending = nil
				continue
			}

			pending.buffer.Write(message)
			reply := "next"
			if pending.received == pending.pieces {
				if err := s.finishUpload(c, *pending); err != nil {
					_ = c.sendJSON(map[string]any{"res": "err", "msg": err.Error()})
					return
				}
				pending = nil
				reply = "ok"
			}

			if err := c.sendJSON(map[string]any{"op": reply}); err != nil || fault.LoseReply {
				return
			}
		default:
			_ = c.sendJSON(map[string]any{"res": "err", "msg": "unsupported frame"})
			return
		}
	}
}

func (s *Server) handlePull(c *client, req pullRequest, fault Fault) error {
	midPull := fault.MidPull
	s.mu.Lock()
	current, ok := s.entriesByID[req.UID]
	s.mu.Unlock()
	if ok && current.Folder {
		return errors.New("unknown file")
	}
	if !ok || current.Deleted {
		return c.sendJSON(map[string]any{"deleted": true})
	}

	contents := current.Body
	if fault.Corrupt && len(contents) != 0 {
		contents = bytes.Clone(contents)
		contents[0] ^= 1
	}
	encrypted, err := vaultcrypto.EncodeFileBody(s.rawKey, s.vault.EncryptionVersion, contents)
	if err != nil {
		return err
	}

	size := pieceSize
	if midPull != nil && len(encrypted) <= pieceSize {
		// Small bodies need a second piece for the hook to fit in between.
		size = (len(encrypted) + 1) / 2
	}
	frames := []frame{}
	for start := 0; start < len(encrypted); start += size {
		frames = append(frames, frame{websocket.BinaryMessage, encrypted[start:min(start+size, len(encrypted))]})
	}
	header, err := json.Marshal(map[string]any{
		"deleted": false,
		"size":    len(encrypted),
		"pieces":  len(frames),
	})
	if err != nil {
		return err
	}
	frames = append([]frame{{websocket.TextMessage, header}}, frames...)

	// Without a hook the whole reply is sent under one lock, so a live push
	// never lands between the pieces by accident.
	if midPull != nil && len(frames) > 2 {
		if err := c.send(frames[:2]...); err != nil {
			return err
		}
		midPull()
		frames = frames[2:]
	}
	return c.send(frames...)
}

// handleHistory sends all revisions of exactly this path, newest first, tombstones
// included. What a path had before a rename stays in the history of the old path.
// The "last" of the request is ignored: its meaning is not known.
func (s *Server) handleHistory(c *client, filePath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	items := []historyItem{}
	for uid := s.lastUID; uid > 0; uid-- {
		revision, ok := s.entriesByID[uid]
		if !ok || revision.Path != filePath {
			continue
		}
		push, err := s.encodePush(revision)
		if err != nil {
			return err
		}
		item := historyItem{
			UID:     push.UID,
			TS:      revision.Stored,
			Path:    push.Path,
			Device:  push.Device,
			Folder:  push.Folder,
			Deleted: push.Deleted,
		}
		if revision.RelatedPath != "" {
			related, err := vaultcrypto.EncodeMetadata(s.rawKey, s.vault.Salt, s.vault.EncryptionVersion, revision.RelatedPath)
			if err != nil {
				return err
			}
			item.RelatedPath = &related
		}
		if !push.Deleted {
			item.Size = &push.Size
		}
		items = append(items, item)
	}
	return c.sendJSON(map[string]any{"items": items, "more": false})
}

func (s *Server) handlePushStart(c *client, decodedPath string, req pushRequest) (*pendingUpload, error) {
	normalized := normalizePath(decodedPath)
	if normalized == "" {
		return nil, errors.New("invalid path")
	}

	if req.Deleted {
		s.deletePath(c, normalized)
		return nil, c.sendJSON(map[string]any{"res": "ok"})
	}

	if req.Folder {
		if err := s.ensureFolder(c, normalized); err != nil {
			return nil, err
		}
		return nil, c.sendJSON(map[string]any{"res": "ok"})
	}

	related := ""
	if req.RelatedPath != nil && strings.TrimSpace(*req.RelatedPath) != "" {
		decodedRelatedPath, err := vaultcrypto.DecodeMetadata(s.rawKey, s.vault.Salt, s.vault.EncryptionVersion, *req.RelatedPath)
		if err != nil {
			return nil, fmt.Errorf("decode related path: %w", err)
		}
		normalizedRelatedPath := normalizePath(decodedRelatedPath)
		if normalizedRelatedPath == "" {
			return nil, errors.New("invalid related path")
		}
		s.mu.Lock()
		related = normalizedRelatedPath
		copyBody := !s.fullRename || req.Pieces == 0
		s.mu.Unlock()
		if copyBody {
			if err := s.copyFileFromRelatedPath(c, normalizedRelatedPath, normalized, req.CTime, req.MTime); err != nil {
				return nil, err
			}
			return nil, c.sendJSON(map[string]any{"res": "ok"})
		}
	}

	if req.Size > s.perFileMax {
		return nil, c.sendJSON(map[string]any{"err": "Bad request (size)"})
	}

	decodedHash := ""
	if strings.TrimSpace(req.Hash) != "" {
		var err error
		decodedHash, err = vaultcrypto.DecodeMetadata(s.rawKey, s.vault.Salt, s.vault.EncryptionVersion, req.Hash)
		if err != nil {
			return nil, fmt.Errorf("decode hash: %w", err)
		}
	}

	upload := pendingUpload{
		path:    normalized,
		related: related,
		ctime:   req.CTime,
		mtime:   req.MTime,
		size:    req.Size,
		pieces:  req.Pieces,
		hash:    decodedHash,
	}
	if req.Pieces == 0 {
		if err := s.finishUpload(c, upload); err != nil {
			return nil, err
		}
		return nil, c.sendJSON(map[string]any{"res": "ok"})
	}

	if err := c.sendJSON(map[string]any{"res": "next"}); err != nil {
		return nil, err
	}

	return &upload, nil
}

func (s *Server) finishUpload(c *client, upload pendingUpload) error {
	if int64(upload.buffer.Len()) != upload.size {
		return errors.New("size mismatch")
	}
	body, err := vaultcrypto.DecodeFileBody(s.rawKey, s.vault.EncryptionVersion, upload.buffer.Bytes())
	if err != nil {
		return err
	}
	if upload.hash != "" && vaultcrypto.PlaintextHash(body) != upload.hash {
		return errors.New("hash mismatch")
	}

	return s.putFile(c, upload.path, body, upload.ctime, upload.mtime, upload.related)
}

// replay sends the state after the cursor, then ready, and subscribes c to live
// events. It holds the lock throughout, so no change is missed or reordered.
//
// Only the newest revision of each path is sent, in uid order. Tombstones are
// sent unless initial is set. The real server does the same.
func (s *Server) replay(c *client, version int64, initial bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries := make([]*entry, 0, len(s.latest))
	for _, current := range s.latest {
		if current.UID <= version || (initial && current.Deleted) {
			continue
		}
		entries = append(entries, current)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].UID < entries[j].UID
	})

	for _, current := range entries {
		payload, err := s.encodePush(current)
		if err != nil {
			return err
		}
		if err := c.sendJSON(payload); err != nil {
			return err
		}
	}

	if err := c.sendJSON(map[string]any{
		"op":      "ready",
		"version": s.lastUID,
	}); err != nil {
		return err
	}

	s.clients[c] = true
	return nil
}

// commitLocked stores next as a new revision with its own uid and sends it to
// the subscribed connections. from is the uploading connection, or nil.
func (s *Server) commitLocked(from *client, next *entry) error {
	next.Stored = time.Now().UnixMilli()
	next.Device = withDefault(s.other, defaultDevice)
	if from != nil {
		next.Device = from.device
	}
	s.lastUID++
	next.UID = s.lastUID

	s.entriesByID[next.UID] = next
	s.latest[next.Path] = next
	if next.Deleted {
		delete(s.entriesBy, next.Path)
	} else {
		s.entriesBy[next.Path] = next
	}

	payload, err := s.encodePush(next)
	if err != nil {
		return err
	}
	for c, live := range s.clients {
		if !live || (c == from && s.noEcho) {
			continue
		}
		// A connection that fails here is cleaned up by its own reader.
		_ = c.sendJSON(payload)
	}
	return nil
}

// encodePush makes the event for a revision. That of a rename does not name the old path,
// only the history does.
func (s *Server) encodePush(current *entry) (pushEnvelope, error) {
	encodedPath, err := vaultcrypto.EncodeMetadata(s.rawKey, s.vault.Salt, s.vault.EncryptionVersion, current.Path)
	if err != nil {
		return pushEnvelope{}, err
	}

	if s.garbled[current.Path] {
		encodedPath = "00" + encodedPath
	}

	payload := pushEnvelope{
		Op:      "push",
		UID:     current.UID,
		Path:    encodedPath,
		CTime:   current.CTime,
		MTime:   current.MTime,
		Device:  current.Device,
		Folder:  current.Folder,
		Deleted: current.Deleted,
	}
	if current.Folder || current.Deleted {
		return payload, nil
	}

	hash, err := vaultcrypto.EncodeMetadata(s.rawKey, s.vault.Salt, s.vault.EncryptionVersion, vaultcrypto.PlaintextHash(current.Body))
	if err != nil {
		return pushEnvelope{}, err
	}

	payload.Hash = hash
	payload.Size = vaultcrypto.EncryptedSize(int64(len(current.Body)))

	return payload, nil
}

func (s *Server) putFile(from *client, filePath string, body []byte, ctime int64, mtime int64, relatedPath string) error {
	normalized := normalizePath(filePath)
	if normalized == "" {
		return errors.New("invalid path")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureParentFoldersLocked(from, normalized); err != nil {
		return err
	}

	if ctime <= 0 {
		ctime = time.Now().UTC().UnixMilli()
	}
	if mtime <= 0 {
		mtime = ctime
	}

	if existing, ok := s.entriesBy[normalized]; ok && existing.Folder {
		return fmt.Errorf("path %q is a folder", normalized)
	}

	return s.commitLocked(from, &entry{
		Path:        normalized,
		RelatedPath: relatedPath,
		Body:        append([]byte(nil), body...),
		CTime:       ctime,
		MTime:       mtime,
	})
}

func (s *Server) ensureFolder(from *client, folderPath string) error {
	normalized := normalizePath(folderPath)
	if normalized == "" {
		return errors.New("invalid path")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.ensureFolderLocked(from, normalized)
}

func (s *Server) ensureParentFoldersLocked(from *client, filePath string) error {
	dir := path.Dir(filePath)
	if dir == "." || dir == "/" {
		return nil
	}
	if err := s.ensureParentFoldersLocked(from, dir); err != nil {
		return err
	}

	return s.ensureFolderLocked(from, dir)
}

func (s *Server) ensureFolderLocked(from *client, folderPath string) error {
	if existing, ok := s.entriesBy[folderPath]; ok {
		if !existing.Folder {
			return fmt.Errorf("path %q is a file", folderPath)
		}
		return nil
	}

	now := time.Now().UTC().UnixMilli()
	return s.commitLocked(from, &entry{Path: folderPath, Folder: true, CTime: now, MTime: now})
}

func (s *Server) deletePath(from *client, filePath string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	current, ok := s.entriesBy[filePath]
	if !ok {
		return
	}

	_ = s.commitLocked(from, &entry{Path: filePath, Folder: current.Folder, Deleted: true})
}

func (s *Server) copyFileFromRelatedPath(from *client, sourcePath string, targetPath string, ctime int64, mtime int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	source, ok := s.entriesBy[sourcePath]
	if !ok {
		return fmt.Errorf("path %q not found", sourcePath)
	}
	if source.Folder {
		return fmt.Errorf("path %q is a folder", sourcePath)
	}
	if existing, ok := s.entriesBy[targetPath]; ok {
		if existing.Folder {
			return fmt.Errorf("path %q is a folder", targetPath)
		}
		return fmt.Errorf("path %q already exists", targetPath)
	}
	if err := s.ensureParentFoldersLocked(from, targetPath); err != nil {
		return err
	}

	if ctime <= 0 {
		ctime = source.CTime
	}
	if mtime <= 0 {
		mtime = source.MTime
	}
	return s.commitLocked(from, &entry{
		Path:        targetPath,
		RelatedPath: sourcePath,
		Body:        source.Body,
		CTime:       ctime,
		MTime:       mtime,
	})
}

func normalizePath(filePath string) string {
	trimmed := strings.TrimSpace(filePath)
	if trimmed == "" {
		return ""
	}

	cleaned := path.Clean(strings.ReplaceAll(trimmed, "\\", "/"))
	if cleaned == "." || cleaned == "/" || strings.HasPrefix(cleaned, "../") || cleaned == ".." {
		return ""
	}

	return cleaned
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "encode response", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"message": message,
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	defer r.Body.Close()

	if err := json.NewDecoder(r.Body).Decode(target); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json")
		return false
	}

	return true
}

func withDefault(value string, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}

	return value
}
