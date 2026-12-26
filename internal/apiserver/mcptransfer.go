package apiserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wojas/ob1/internal/syncengine"
)

type downloadInput struct {
	Paths    []string `json:"paths,omitempty"`
	Folder   string   `json:"folder,omitempty" jsonschema:"everything in it; / for all"`
	Glob     string   `json:"glob,omitempty" jsonschema:"as in find_notes"`
	Separate bool     `json:"separate,omitempty" jsonschema:"one URL per file, at most 20"`
}

type uploadInput struct {
	Path    string `json:"path"`
	Version string `json:"version,omitempty" jsonschema:"needed to replace a file"`
}

func (s *Server) addTransferTools(server *mcp.Server) {
	addTool(s, server, reads("get_download_url", "Get a curl command to download files, such as PDFs. Several come as one tar archive. Give paths, folder, or both."), s.toolDownload)
	addTool(s, server, changes("get_upload_url", "Get a curl command to store a local file, such as a photo. For text, use create_note.", true, false, ""), s.toolUpload)
}

type transferBaseKey struct{}

// withTransferBase lets the tools know at which address a client has reached the server.
func withTransferBase(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), transferBaseKey{}, transferBase(r))))
	})
}

// transferBase returns the start of the URLs for a client, or "" if there is none. It is
// always the address that the connection was made to, never a name that the client sent: a
// URL has a secret in it, and must not lead to another server. The Host header has to agree
// with that address, because otherwise the client uses another one, such as that of a
// tunnel, and could not reach this one. For a name, only the port can be compared.
func transferBase(r *http.Request) string {
	addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return ""
	}
	local, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return ""
	}
	own := local.Addr().Unmap().WithZone("")
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, port = strings.Trim(r.Host, "[]"), "80"
	}
	if port != fmt.Sprint(local.Port()) {
		return ""
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip = ip.Unmap().WithZone(""); ip != own && !(ip.IsLoopback() && own.IsLoopback()) {
			return ""
		}
	}
	return "http://" + netip.AddrPortFrom(own, local.Port()).String()
}

// issueURLs returns a URL for each ticket.
func (s *Server) issueURLs(ctx context.Context, tickets ...*ticket) ([]string, error) {
	base, _ := ctx.Value(transferBaseKey{}).(string)
	if base == "" {
		return nil, errHTTP(http.StatusConflict, "the address of the server is not known, so there is no URL for a transfer", "Nothing was changed. The address in the MCP settings is not that of the server itself, for example because of a tunnel or a proxy that uses another port. Tell the user.")
	}
	urls, err := s.transfers.issue(tickets...)
	for i := range urls {
		urls[i] = base + urls[i]
	}
	return urls, err
}

// shellQuote returns a word that sh takes literally.
func shellQuote(word string) string {
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// curlName returns options of curl for the name of a local file, which it would otherwise
// take for a pattern or for standard input.
func curlName(option string, name string) string {
	if strings.HasPrefix(name, "-") || name == "." {
		name = "./" + name
	}
	options := option + " " + shellQuote(name)
	if strings.ContainsAny(name, "[]{}#") {
		options = "-g " + options
	}
	return options
}

// selectFiles returns every selected file once, with those in paths first.
func (m *Manager) selectFiles(in downloadInput) ([]EntryDTO, error) {
	switch {
	case len(in.Paths) == 0 && in.Folder == "":
		return nil, errHTTP(http.StatusBadRequest, "paths or folder is required", `Give the files in paths, or a folder with or without a glob. "/" is the folder for the whole vault.`)
	case in.Glob != "" && in.Folder == "":
		return nil, errHTTP(http.StatusBadRequest, "glob needs folder", `Give the folder that the files are in. "/" is the folder for the whole vault.`)
	}
	all, err := m.Find("", "", false)
	if err != nil {
		return nil, err
	}
	byPath := make(map[string]EntryDTO, len(all))
	for _, entry := range all {
		byPath[entry.Path] = entry
	}
	var selected []EntryDTO
	var missing []string
	for _, raw := range in.Paths {
		vaultPath, err := validateVaultPath(raw, false)
		if err != nil {
			var known httpError
			if errors.As(err, &known) {
				known.message = fmt.Sprintf("%q: %s", raw, known.message)
				err = known
			}
			return nil, err
		}
		entry, there := byPath[m.engine.Resolve(vaultPath)]
		switch {
		case !there:
			missing = append(missing, raw)
		case entry.Type == "folder":
			return nil, errHTTP(http.StatusConflict, fmt.Sprintf("%q is a folder", raw), "No URL was made. Give it as folder, not in paths.")
		default:
			selected = append(selected, entry)
		}
	}
	if len(missing) != 0 {
		return nil, errHTTP(http.StatusNotFound, "not in the vault: "+someNames(missing), "No URL was made. Look for the files with find_notes; letter case matters in paths.")
	}
	if in.Folder != "" {
		inFolder, err := m.findFiles(in.Folder, "", in.Glob)
		if err != nil {
			return nil, err
		}
		for _, entry := range inFolder {
			if entry.Type == "file" {
				selected = append(selected, entry)
			}
		}
	}
	seen := map[string]bool{}
	selected = slices.DeleteFunc(selected, func(entry EntryDTO) bool {
		again := seen[entry.Path]
		seen[entry.Path] = true
		return again
	})
	if len(selected) == 0 {
		return nil, errHTTP(http.StatusNotFound, "no file matches", "No URL was made. find_notes with the same folder and glob shows what there is.")
	}
	var waiting []string
	for _, entry := range selected {
		if entry.ETag == "" {
			waiting = append(waiting, entry.Path)
		}
	}
	if len(waiting) != 0 {
		return nil, m.errNotAvailableYet(waiting, "No URL was made.", "make the same call again")
	}
	return selected, nil
}

// someNames quotes the first names of a list for a message.
func someNames(names []string) string {
	const most = 10
	quoted := make([]string, min(len(names), most))
	for i := range quoted {
		quoted[i] = fmt.Sprintf("%q", names[i])
	}
	text := strings.Join(quoted, ", ")
	if len(names) > most {
		text += fmt.Sprintf(" and %d more", len(names)-most)
	}
	return text
}

// errNotAvailableYet is for files that the vault has, but the mirror does not. outcome says
// what was not done, and again how to try it later.
func (m *Manager) errNotAvailableYet(vaultPaths []string, outcome string, again string) error {
	wait := 5 * time.Second
	for _, vaultPath := range vaultPaths {
		var missing *syncengine.NotMirroredError
		if errors.As(m.engine.CheckCopy(vaultPath), &missing) {
			wait = max(wait, time.Until(missing.RetryAt)) // zero if it did not fail before
		}
	}
	return httpError{
		status:     http.StatusServiceUnavailable,
		message:    "not available yet, because the server has not downloaded it: " + someNames(vaultPaths),
		hint:       outcome + " The vault has this, and the server downloads it by itself. Try again later: wait for the time in retry_after_seconds, then " + again + ". notes_status says why something is still missing.",
		retryAfter: wait,
	}
}

const secretURL = "The URL is a secret: whoever has it can use it until then, so never put it in a note, a message or a file."

func (s *Server) validity() string {
	return fmt.Sprintf("%.0f minutes", s.transfers.lifetime.Minutes())
}

func (s *Server) toolDownload(ctx context.Context, in downloadInput) (answer, error) {
	files, err := s.manager.selectFiles(in)
	if err != nil {
		return answer{}, err
	}
	if len(files) > 1 && !in.Separate {
		return s.archiveURL(ctx, files)
	}
	if len(files) > maxSeparate {
		return answer{}, errHTTP(http.StatusBadRequest, fmt.Sprintf("%d files are too many for separate, which allows %d", len(files), maxSeparate), "No URL was made. Leave separate out to get all of them in one archive, or choose fewer files.")
	}
	tickets := make([]*ticket, len(files))
	for i, file := range files {
		tickets[i] = &ticket{path: file.Path, version: file.ETag, name: file.Name}
	}
	urls, err := s.issueURLs(ctx, tickets...)
	if err != nil {
		return answer{}, err
	}
	var lines []string
	downloads := make([]map[string]any, len(files))
	targets := localNames(files)
	for i, file := range files {
		command := "curl -fsS " + curlName("-o", targets[i]) + " " + shellQuote(urls[i])
		if folder := path.Dir(targets[i]); folder != "." {
			command = "mkdir -p " + shellQuote(folder) + " && " + command
		}
		kind := contentType(file.Path)
		lines = append(lines, "path: "+file.Path, "version: "+file.ETag, "type: "+kind, fmt.Sprintf("size: %d bytes", file.Size), "command: "+command)
		downloads[i] = map[string]any{"path": file.Path, "version": file.ETag, "type": kind, "size": file.Size, "url": urls[i], "command": command}
	}
	run := "Run this"
	if len(files) > 1 {
		run = "Run these commands one after another"
	}
	lines = append(lines,
		run+" in your shell within "+s.validity()+". "+secretURL,
		"If curl fails, do not use what it saved. After error 503, wait a few seconds and run it again. After any other, the file has changed or the URL has expired: call get_download_url again.",
		copyNote)
	fields := downloads[0]
	if len(downloads) > 1 {
		fields = map[string]any{"files": downloads}
	}
	return answer{text: strings.Join(lines, "\n"), fields: fields}, nil
}

const copyNote = "What you get is a copy for reading. A change to it does not reach the vault: make changes with these tools."

// localNames returns where to store the files, so that none replaces another, also if the
// system ignores letter case or the Unicode form of names.
func localNames(files []EntryDTO) []string {
	for _, name := range []func(i int) string{
		func(i int) string { return files[i].Name },
		func(i int) string { return "notes-copy/" + files[i].Path },
	} {
		names := make([]string, len(files))
		seen := map[string]bool{}
		for i := range files {
			names[i] = name(i)
			seen[syncengine.NameKey(names[i])] = true
		}
		if len(seen) == len(files) {
			return names
		}
	}
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = fmt.Sprintf("notes-copy/%d/%s", i+1, file.Name)
	}
	return names
}

// checkNames refuses files that would replace each other when an archive with all of them is
// unpacked on a system that ignores letter case or the Unicode form of names.
func checkNames(files []EntryDTO) error {
	seen := make(map[string]string, len(files))
	refuse := func(first string, second string) error {
		return errHTTP(http.StatusConflict, fmt.Sprintf("one archive cannot have both %q and %q", first, second), "No URL was made. Their names only differ in letter case or in the Unicode form of a letter, so on many systems one would replace the other when the archive is unpacked. Use separate, for at most "+fmt.Sprint(maxSeparate)+" files, which stores each under a name of its own. Or select fewer files, so that these two are not in the same archive.")
	}
	for _, file := range files {
		key := syncengine.NameKey(file.Path)
		if other, there := seen[key]; there {
			return refuse(other, file.Path)
		}
		seen[key] = file.Path
	}
	// A file can also be in the way of a folder.
	for _, file := range files {
		for folder := path.Dir(file.Path); folder != "."; folder = path.Dir(folder) {
			if other, there := seen[syncengine.NameKey(folder)]; there {
				return refuse(other, file.Path)
			}
		}
	}
	return nil
}

func (s *Server) archiveURL(ctx context.Context, files []EntryDTO) (answer, error) {
	var size int64
	paths := make([]string, len(files))
	for i, file := range files {
		paths[i] = file.Path
		size += file.Size
	}
	if len(files) > s.transfers.maxFiles || size > s.transfers.maxBytes {
		return answer{}, errHTTP(http.StatusRequestEntityTooLarge, fmt.Sprintf("too much for one archive: %d files with %d bytes match, and at most %d files with %d bytes are possible", len(files), size, s.transfers.maxFiles, s.transfers.maxBytes), "No URL was made. Choose less with folder, glob or paths, and make several calls if you need all of it.")
	}
	if err := checkNames(files); err != nil {
		return answer{}, err
	}
	urls, err := s.issueURLs(ctx, &ticket{paths: paths, name: "notes-copy.tar"})
	if err != nil {
		return answer{}, err
	}
	// Not through a pipe: its status is that of tar, and some versions of tar accept an
	// empty or shortened archive.
	command := "curl -fsS -o notes-copy.tar " + shellQuote(urls[0]) + " && mkdir -p notes-copy && tar -xf notes-copy.tar -C notes-copy && rm notes-copy.tar"
	text := []string{
		fmt.Sprintf("files: %d", len(files)),
		fmt.Sprintf("size: %d bytes", size),
		"command: " + command,
		"Run this in your shell within " + s.validity() + ". " + secretURL,
		"It puts the files in the folder notes-copy, under their paths in the vault, each in its current version.",
		"If curl fails, there is no complete archive. After error 503, wait a few seconds and run it again. After any other, a file is gone or the URL has expired: call get_download_url again.",
		copyNote,
	}
	return answer{text: strings.Join(text, "\n"), fields: map[string]any{"files": len(files), "size": size, "url": urls[0], "command": command}}, nil
}

func (s *Server) toolUpload(ctx context.Context, in uploadInput) (answer, error) {
	vaultPath, err := s.manager.changePath(in.Path)
	if err != nil {
		return answer{}, err
	}
	if strings.HasSuffix(in.Path, "/") {
		return answer{}, errHTTP(http.StatusBadRequest, "path ends with a slash", "Nothing was changed. Give the complete path of the file in the vault, with its name, such as photos/cat.jpg.")
	}
	if err := s.manager.engine.Available(false); err != nil {
		return answer{}, err
	}
	// The upload checks all of this again.
	if s.manager.isFolder(vaultPath) {
		return answer{}, errHTTP(http.StatusConflict, "path is a folder", "Nothing was changed. Add the name of the file to the path.")
	}
	version := unquoteETag(in.Version)
	entry, there := s.manager.fileEntry(vaultPath)
	effect := "This creates the file. It is refused if there is one by then."
	switch {
	case version == "" && there:
		return answer{}, errFileExists(vaultPath)
	case version != "" && (!there || entry.Hash != version):
		return answer{}, errFileChanged(vaultPath, there)
	case version != "":
		effect = "This replaces version " + version + ". It is refused if the file has changed by then."
	}
	name := path.Base(vaultPath)
	urls, err := s.issueURLs(ctx, &ticket{upload: true, path: vaultPath, version: version, name: name})
	if err != nil {
		return answer{}, err
	}
	command := "curl -sS --fail-with-body " + curlName("-T", name) + " " + shellQuote(urls[0])
	text := []string{
		"path: " + vaultPath,
		effect,
		"command: " + command,
		"Run this in your shell within " + s.validity() + ", with your local file instead of " + name + ". It can have at most " + fmt.Sprintf("%d MiB", maxBodySize>>20) + ". " + secretURL,
		`It prints JSON: {"ok": true, "path": ..., "version": ..., "size": ...}. Only then is the file stored. Otherwise there is an "error", and a "hint" that says what to do.`,
		"After an upload that was stored, the URL does not work any more.",
	}
	return answer{text: strings.Join(text, "\n"), fields: map[string]any{"path": vaultPath, "url": urls[0], "command": command}}, nil
}
