package apiserver

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wojas/ob1/internal/syncengine"
	"github.com/wojas/ob1/internal/vaultcrypto"
)

// The bytes of files that are not text do not go through the model of an agent. The tools
// in mcptransfer.go give it a URL below transferPath, and it transfers the files itself.
// The token in the URL is the only credential there. It is a secret, so it must not get
// into a log or an error.

const (
	transferPath = "/transfer"

	transferLifetime = 10 * time.Minute // of a URL
	maxTransferURLs  = 100              // that work at the same time
	maxTransfers     = 2                // in progress; an upload is held in memory
	transferWait     = 5 * time.Second  // for one of these to end
	transferIdle     = 30 * time.Second // without a byte, before a transfer is given up

	maxArchiveFiles = 1000
	maxArchiveBytes = 256 << 20
	maxSeparate     = 20 // files with a URL each, from one call
)

// ticket is what a URL is good for.
type ticket struct {
	key     [sha256.Size]byte // of the token, which is not kept
	upload  bool
	path    string   // empty for an archive
	version string   // the only one that a download sends, or an upload replaces; empty to create
	paths   []string // of an archive
	name    string   // the last part of the URL
	expires time.Time

	// For uploads, with the lock of transfers held.
	busy  bool
	spent string // why the URL does not work any more
}

// transfers has the URLs that were issued. A restart ends all of them.
type transfers struct {
	slots chan struct{}

	// Constants, except in tests.
	lifetime time.Duration
	wait     time.Duration
	idle     time.Duration
	maxFiles int
	maxBytes int64

	mu      sync.Mutex
	tickets []*ticket // oldest first; with those that do not work any more, to say why
}

func newTransfers() *transfers {
	return &transfers{
		slots:    make(chan struct{}, maxTransfers),
		lifetime: transferLifetime,
		wait:     transferWait,
		idle:     transferIdle,
		maxFiles: maxArchiveFiles,
		maxBytes: maxArchiveBytes,
	}
}

// issue makes all tickets valid, or none. It returns the paths of their URLs.
func (t *transfers) issue(tickets ...*ticket) ([]string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	kept := slices.Clone(t.tickets)
	for i := 0; i < len(kept) && len(kept)+len(tickets) > maxTransferURLs; {
		if old := kept[i]; old.spent != "" || !now.Before(old.expires) {
			kept = slices.Delete(kept, i, i+1)
		} else {
			i++
		}
	}
	if len(kept)+len(tickets) > maxTransferURLs {
		return nil, httpError{
			status:     http.StatusServiceUnavailable,
			message:    fmt.Sprintf("%d URLs for transfers are in use, and there can be at most %d", len(kept), maxTransferURLs),
			hint:       "No URL was made. Use the ones that you have, or wait for the time in retry_after_seconds, when the oldest one expires. For many files, get one archive.",
			retryAfter: time.Until(kept[0].expires),
		}
	}
	paths := make([]string, len(tickets))
	for i, ticket := range tickets {
		token := rand.Text() // more than 128 bits
		ticket.key = sha256.Sum256([]byte(token))
		ticket.expires = now.Add(t.lifetime)
		paths[i] = transferPath + "/" + token + "/" + escapePath(ticket.name)
	}
	t.tickets = append(kept, tickets...)
	return paths, nil
}

const newURLHint = "Call get_download_url or get_upload_url again for a new URL."

// find returns the ticket for a token, if it still works.
func (t *transfers) find(token string, name string) (*ticket, error) {
	key := sha256.Sum256([]byte(token))
	t.mu.Lock()
	defer t.mu.Unlock()
	var found *ticket
	for _, ticket := range t.tickets {
		if subtle.ConstantTimeCompare(key[:], ticket.key[:]) == 1 {
			found = ticket
		}
	}
	switch {
	case found == nil || found.name != name:
		return nil, errHTTP(http.StatusNotFound, "there is no such URL for a transfer", "Nothing was transferred or changed. Use the URL exactly as the tool returned it. If you did, it is too old, or the server was restarted. "+newURLHint)
	case found.spent != "":
		return nil, errHTTP(http.StatusGone, "this URL was used already", found.spent)
	case !time.Now().Before(found.expires):
		return nil, errHTTP(http.StatusGone, "this URL has expired", "Nothing was transferred or changed. "+newURLHint)
	}
	return found, nil
}

// claim keeps others from using the URL of an upload until release.
func (t *transfers) claim(ticket *ticket) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case ticket.spent != "":
		return errHTTP(http.StatusGone, "this URL was used already", ticket.spent)
	case ticket.busy:
		return errHTTP(http.StatusConflict, "another upload to this URL is in progress", "This upload has changed nothing. Wait for the other one: its reply says whether the file is stored.")
	}
	ticket.busy = true
	return nil
}

func (t *transfers) release(ticket *ticket, spent string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ticket.busy, ticket.spent = false, spent
}

// begin waits until there are not too many transfers. The caller calls end.
func (t *transfers) begin(ctx context.Context) (end func(), err error) {
	timer := time.NewTimer(t.wait)
	defer timer.Stop()
	select {
	case t.slots <- struct{}{}:
		return func() { <-t.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, httpError{
			status:     http.StatusServiceUnavailable,
			message:    fmt.Sprintf("%d other transfers are in progress", maxTransfers),
			hint:       "Nothing was transferred or changed. Wait for the time in retry_after_seconds, then run the same command again. Do not run more than two at the same time.",
			retryAfter: 5 * time.Second,
		}
	}
}

func (s *Server) handleTransfer(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	token, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, transferPath+"/"), "/")
	ticket, err := s.transfers.find(token, name)
	if err != nil {
		s.logger.Info("transfer refused", "route", transferPath, "method", r.Method, "error", err)
		s.transferError(w, err, nil)
		return
	}

	outcome := "failed" // if it panics
	defer func() {
		s.logger.Info("transfer finished", "route", transferPath, "method", r.Method, "path", ticket.path, "files", max(1, len(ticket.paths)), "outcome", outcome, "duration", time.Since(started))
	}()
	var problem error
	switch {
	case ticket.upload && r.Method != http.MethodPut:
		w.Header().Set("Allow", http.MethodPut)
		problem = errHTTP(http.StatusMethodNotAllowed, "this URL is only for an upload", "Nothing was changed. Run the command exactly as get_upload_url returned it. To read a file, call get_download_url.")
	case ticket.upload:
		problem = s.receive(w, r, ticket)
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		w.Header().Set("Allow", "GET, HEAD")
		problem = errHTTP(http.StatusMethodNotAllowed, "this URL is only for a download", "Nothing was changed. Run the command exactly as get_download_url returned it. To store a file, call get_upload_url.")
	case r.Header.Get("Range") != "":
		// What was sent could not be compared with the hash of the file.
		problem = errHTTP(http.StatusRequestedRangeNotSatisfiable, "only a complete download is possible", "Nothing was transferred. Run the command exactly as get_download_url returned it, which starts from the beginning.")
	default:
		problem = s.send(w, r, ticket)
	}
	if problem != nil {
		outcome = "refused: " + problem.Error()
		var extra map[string]any
		if ticket.upload {
			extra = s.rejectedChanges()
		}
		s.transferError(w, problem, extra)
		return
	}
	outcome = "done"
}

// transferError writes an error for an agent that has run a command. It also has the tools,
// so the words for these fit.
func (s *Server) transferError(w http.ResponseWriter, err error, extra map[string]any) {
	// The server reads what is left of a body before it sends the reply, and would wait
	// without end for a client that stands still.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Second))
	out := transferWords(err)
	payload := map[string]any{}
	for _, fields := range []map[string]any{extra, out.extra} {
		for name, value := range fields {
			payload[name] = value
		}
	}
	if seconds, ok := payload["retry_after_seconds"].(int); ok {
		w.Header().Set("Retry-After", fmt.Sprint(seconds))
	}
	writeErrorWith(w, out.status, s.manager.withoutPlaces(out.message), s.manager.withoutPlaces(out.hint), payload)
}

func transferWords(err error) httpError {
	out := describe(err)
	if out.toolMessage != "" {
		out.message = out.toolMessage
	}
	if out.toolHint != "" {
		out.hint = out.toolHint
	}
	return out
}

func (s *Server) rejectedChanges() map[string]any {
	count := s.manager.engine.RecentForeign()
	if count == 0 {
		return nil
	}
	return map[string]any{"rejected_changes": map[string]any{"count": count, "hint": rejectedToolHint}}
}

// patient gives up a connection on which nothing moves, but not one that is only slow.
type patient struct {
	http.ResponseWriter
	body    io.Reader
	control *http.ResponseController
	idle    time.Duration
}

func (p patient) Read(body []byte) (int, error) {
	_ = p.control.SetReadDeadline(time.Now().Add(p.idle))
	return p.body.Read(body)
}

func (p patient) Write(body []byte) (int, error) {
	_ = p.control.SetWriteDeadline(time.Now().Add(p.idle))
	return p.ResponseWriter.Write(body)
}

// send answers with the file or the archive of a ticket. An error is only returned before
// anything was sent. After that, a problem ends the connection, so that the client does not
// take what it has for a complete file.
func (s *Server) send(w http.ResponseWriter, r *http.Request, ticket *ticket) error {
	end, err := s.transfers.begin(r.Context())
	if err != nil {
		return err
	}
	defer end()
	control := http.NewResponseController(w)
	defer func() { _ = control.SetWriteDeadline(time.Time{}) }()
	out := patient{ResponseWriter: w, control: control, idle: s.transfers.idle}

	if ticket.path == "" {
		if err := s.checkArchive(ticket); err != nil {
			return err
		}
		setDownload(w.Header(), "application/x-tar", ticket.name)
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return nil
		}
		if err := s.sendArchive(out, ticket); err != nil {
			s.logger.Warn("download ended early", "files", len(ticket.paths), "error", err)
			_ = control.Flush() // so that tar sees that something is missing
			panic(http.ErrAbortHandler)
		}
		return nil
	}

	file, err := s.manager.engine.Open(ticket.path)
	if err != nil {
		return s.errDownload(ticket.path, err)
	}
	defer file.Close()
	if file.Hash != ticket.version {
		return errHTTP(http.StatusConflict, fmt.Sprintf("%q has changed since this URL was made", ticket.path), "Nothing was transferred. Call get_download_url again for the version that is there now.")
	}
	setDownload(w.Header(), contentType(file.Path), ticket.name)
	w.Header().Set("Content-Length", fmt.Sprint(file.Size))
	w.Header().Set("X-Ob1-ETag", file.Hash)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return nil
	}
	if err := file.CopyTo(out); err != nil {
		s.logger.Warn("download ended early", "path", ticket.path, "error", err)
		panic(http.ErrAbortHandler)
	}
	return nil
}

func setDownload(header http.Header, kind string, name string) {
	header.Set("Content-Type", kind)
	header.Set("Accept-Ranges", "none")
	header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
}

// contentType goes by the extension of a file.
func contentType(vaultPath string) string {
	extension := strings.ToLower(path.Ext(vaultPath))
	if extension == ".md" { // which not every system knows
		return "text/markdown; charset=utf-8"
	}
	if kind := mime.TypeByExtension(extension); kind != "" {
		return kind
	}
	return "application/octet-stream"
}

// errDownload names the file, because the message can be about one of many.
func (s *Server) errDownload(vaultPath string, err error) error {
	var missing *syncengine.NotMirroredError
	if errors.As(err, &missing) {
		return s.errNotDownloaded(vaultPath)
	}
	if errors.Is(err, os.ErrNotExist) {
		return errHTTP(http.StatusConflict, fmt.Sprintf("%q is not there any more", vaultPath), "Nothing was transferred. The file was renamed or deleted since this URL was made. Look for it with find_notes, then call get_download_url again.")
	}
	out := transferWords(err)
	out.message = fmt.Sprintf("%q: %s", vaultPath, out.message)
	return out
}

func (s *Server) errNotDownloaded(vaultPaths ...string) error {
	return s.manager.errNotAvailableYet(vaultPaths, "Nothing was transferred.", "run the same command again, or call get_download_url again if the URL has expired by then")
}

// checkArchive finds out what is wrong while that can still be said.
func (s *Server) checkArchive(ticket *ticket) error {
	all, err := s.manager.Find("", "", false)
	if err != nil {
		return err
	}
	sizes := make(map[string]int64, len(all))
	for _, entry := range all {
		if entry.Type == "file" {
			sizes[entry.Path] = entry.Size
		}
	}
	var total int64
	var waiting []string
	for _, vaultPath := range ticket.paths {
		size, there := sizes[vaultPath]
		if !there {
			return s.errDownload(vaultPath, os.ErrNotExist)
		}
		var missing *syncengine.NotMirroredError
		if err := s.manager.engine.CheckCopy(vaultPath); errors.As(err, &missing) {
			waiting = append(waiting, vaultPath)
		} else if err != nil {
			return s.errDownload(vaultPath, err)
		}
		total += size
	}
	if len(waiting) != 0 {
		return s.errNotDownloaded(waiting...)
	}
	if total > s.transfers.maxBytes {
		return errHTTP(http.StatusConflict, fmt.Sprintf("the files have grown to %d bytes, and an archive can have at most %d", total, s.transfers.maxBytes), "Nothing was transferred. Call get_download_url again with fewer files.")
	}
	return nil
}

func (s *Server) sendArchive(w io.Writer, ticket *ticket) error {
	archive := tar.NewWriter(w)
	add := func(vaultPath string) error {
		if err := syncengine.CheckPath(vaultPath); err != nil {
			return err
		}
		file, err := s.manager.engine.Open(vaultPath)
		if err != nil {
			return err
		}
		defer file.Close()
		err = archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: file.Path, Mode: 0o644, Size: file.Size, ModTime: time.Unix(file.MTime/1000, 0)})
		if err != nil {
			return err
		}
		return file.CopyTo(archive)
	}
	for _, vaultPath := range ticket.paths {
		if err := add(vaultPath); err != nil {
			// GNU tar takes an archive that ends after a complete file for a complete
			// archive. So announce one more. This does nothing within a file.
			_ = archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: vaultPath, Mode: 0o644, Size: 1})
			return fmt.Errorf("%q: %w", vaultPath, err)
		}
	}
	return archive.Close()
}

// receive stores an upload. An error means that nothing was changed, unless it says so.
func (s *Server) receive(w http.ResponseWriter, r *http.Request, ticket *ticket) error {
	if err := s.transfers.claim(ticket); err != nil {
		return err
	}
	// This stays if something panics.
	spent := "It is not known whether the file was stored. Call get_download_url to see what is there, before you upload it again with a new URL."
	defer func() { s.transfers.release(ticket, spent) }()

	body, end, err := s.receiveBody(w, r, ticket)
	if err != nil {
		spent = ""
		return err
	}
	defer end() // the body is in memory until then
	result, err := s.manager.ConditionalPut(r.Context(), ticket.path, body, ticket.version, ticket.version == "", NeedBytes)
	if err != nil {
		out := s.errUpload(ticket, err, body)
		if out.status != http.StatusBadGateway && out.status != http.StatusGatewayTimeout {
			spent = ""
		}
		return out
	}
	spent = "The file was stored with that upload, as version " + result.Hash + ". Do not upload it again. For another change, call get_upload_url with that version."
	reply := map[string]any{"ok": true, "path": result.Path, "version": result.Hash, "size": result.Size}
	if result.MirrorPending {
		reply["hint"] = pendingHint
	}
	if over := result.Overwrote; over != nil {
		reply["overwrote"] = overwroteReply(over, overwroteHint(over, result.Path))
	}
	for name, value := range s.rejectedChanges() {
		reply[name] = value
	}
	writeJSON(w, http.StatusOK, reply)
	return nil
}

// receiveBody reads an upload that may be stored. Without an error, the caller calls end.
func (s *Server) receiveBody(w http.ResponseWriter, r *http.Request, ticket *ticket) (body []byte, end func(), err error) {
	if err := s.manager.writes.Check(ticket.path); err != nil {
		return nil, nil, err
	}
	empty := errHTTP(http.StatusBadRequest, "the upload is empty", "Nothing was changed. Give the name of a local file that is not empty. This URL still works.")
	tooLarge := errHTTP(http.StatusRequestEntityTooLarge, "the file is too large", fmt.Sprintf("Nothing was changed. An upload can have at most %d MiB. Repeating it does not help.", maxBodySize>>20))
	if r.ContentLength > maxBodySize {
		return nil, nil, tooLarge
	}
	if r.ContentLength == 0 {
		return nil, nil, empty
	}
	if end, err = s.transfers.begin(r.Context()); err != nil {
		return nil, nil, err
	}
	control := http.NewResponseController(w)
	r.Body = struct {
		io.Reader
		io.Closer
	}{patient{body: r.Body, control: control, idle: s.transfers.idle}, r.Body}
	body, err = readBody(w, r)
	// Otherwise it would end the request while the file is being stored.
	_ = control.SetReadDeadline(time.Time{})
	var known httpError
	switch {
	case errors.As(err, &known) && known.status == http.StatusRequestEntityTooLarge:
		err = tooLarge
	case err != nil:
		err = errHTTP(http.StatusBadRequest, "the upload did not arrive completely", "Nothing was changed. Run the same command again.")
	case len(body) == 0:
		err = empty
	}
	if err != nil {
		end()
		return nil, nil, err
	}
	return body, end, nil
}

// errUpload has other words than ConditionalPut where those are about a text that an agent
// has read.
func (s *Server) errUpload(ticket *ticket, err error, body []byte) httpError {
	out := transferWords(err)
	switch out.status {
	case http.StatusPreconditionFailed:
		_, there := s.manager.fileEntry(ticket.path)
		err := errFileExists(ticket.path)
		if ticket.version != "" {
			err = errFileChanged(ticket.path, there)
		}
		out.message, out.hint = err.message, err.hint
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		out.message = "OUTCOME UNKNOWN: " + out.message
		out.hint = "The file may or may not be stored, and this URL does not work any more. Wait about ten seconds, then call get_download_url with this path. If the version is the one in uploaded_version, the file was stored. If not, call get_upload_url again, but do not replace a version that you have not seen."
		if out.extra == nil {
			out.extra = map[string]any{}
		}
		out.extra["uploaded_version"] = vaultcrypto.PlaintextHash(body)
	case http.StatusServiceUnavailable:
		var notReady *syncengine.NotReadyError
		if errors.As(err, &notReady) && notReady.AuthRejected {
			break
		}
		out.hint += " Until " + ticket.expires.UTC().Format(time.RFC3339) + ", the same command works again."
	}
	if out.extra["created_folders"] != nil && !strings.Contains(out.hint, createdFoldersHint) {
		out.hint += " " + createdFoldersHint
	}
	out.toolMessage, out.toolHint = "", ""
	return out
}

func errFileExists(vaultPath string) httpError {
	return errHTTP(http.StatusPreconditionFailed, fmt.Sprintf("%q exists already", vaultPath), "Nothing was changed. Choose another path for get_upload_url. Only if you mean to replace the file that is there, look at it first, and give the version that read_note or get_download_url returns.")
}

func errFileChanged(vaultPath string, there bool) httpError {
	if !there {
		return errHTTP(http.StatusPreconditionFailed, fmt.Sprintf("%q does not exist any more", vaultPath), "Nothing was changed. The file was renamed or deleted. Look for it with find_notes. Call get_upload_url without version only if you mean to create it again.")
	}
	return errHTTP(http.StatusPreconditionFailed, fmt.Sprintf("%q is not the version that you gave", vaultPath), "Nothing was changed. Somebody has changed the file since. Look at what is there now with read_note or get_download_url. Only if your file should still replace it, call get_upload_url with the new version.")
}

// fileEntry returns the file at a path, as far as known.
func (m *Manager) fileEntry(vaultPath string) (syncengine.Entry, bool) {
	vaultPath = m.engine.Resolve(vaultPath)
	for _, entry := range m.engine.Entries() {
		if entry.Path == vaultPath && !entry.Folder {
			return entry, true
		}
	}
	return syncengine.Entry{}, false
}
