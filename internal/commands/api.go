package commands

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/wojas/ob1/internal/apiserver"
	"github.com/wojas/ob1/internal/mirrorjournal"
	"github.com/wojas/ob1/internal/vaultstore"
)

const (
	// shutdownLimit is how long requests in progress may take after a signal. The
	// sync engine can need a few times five seconds more after that, and the git
	// journal about eight. The service files in doc/ allow for the sum.
	shutdownLimit = 10 * time.Second

	headerTimeout = 10 * time.Second
	idleTimeout   = 2 * time.Minute
)

func NewAPICommand(rt Runtime, debug *bool) *cobra.Command {
	var listenAddr string
	var allowNonLoopback bool
	var opts apiserver.Options
	var logMaxMiB int64
	var readOnly bool
	var writePaths []string
	var git mirrorjournal.Options

	cmd := &cobra.Command{
		Use:   "api --listen HOST:PORT",
		Short: "Run the authenticated local MCP server for agents, and REST API for scripts",
		Long: strings.TrimSpace(`
Run a local MCP server for AI agents, and a REST API for scripts and for agents without
MCP, for safer access to vault files.

Every request requires Authorization: Bearer <token>, except below /transfer/. The token is stored
in .ob1/api-auth.json and generated once when missing. Agents should receive
the token from their operator or environment and must never read or modify
.ob1/ state directly.

Start it in the directory where "ob1 vault setup" was run, after "ob1 login".
Only one API can run per directory. It runs until SIGINT or SIGTERM: then it takes
no new requests, gives those in progress 10 seconds, and closes the mirror and the
git journal, which commits and pushes what is left if that takes only seconds. A
second signal ends it at once. doc/running-as-a-service.md in the repository has
examples for launchd and systemd.

The API keeps a complete local mirror synchronized with the remote vault while
running. Existing-file PUT, DELETE and rename requests require If-Match. The HTTP
ETag header is quoted as required by the RFC; JSON etag fields and X-Ob1-ETag
use the bare hash, and If-Match accepts either form. A PUT with If-Match on a
note that was deleted or renamed returns 412 instead of recreating it. A PUT with
"If-None-Match: *" only creates a file and returns 412 if it exists.

Requests, with paths as in the vault; GET /api explains them for agents:
  GET    /api/notes/<path>    read a file, or list a folder
  GET    /api/list?regexp=    list all files and folders whose path matches a Go
                              regular expression. ignore_case=true ignores letter
                              case, path=FOLDER lists only what is inside a folder.
                              Without parameters, the whole vault. Others are refused.
  GET    /api/ripgrep?q=      search in the text of notes
  GET    /api/properties      find notes by their properties (YAML frontmatter), see below
  PUT    /api/notes/<path>    create or replace a file. An empty body is refused, also
                              for a new file, unless ?empty=true is given.
  POST   /api/append/<path>   add text at the end of a file, or create it; no ETag
                              needed. Text files only. ?newline=none adds no line
                              break before the text, ?must_exist=true creates nothing.
                              An empty body is refused; ?empty=true creates an empty
                              file with it, if there is none.
                              A repeated Idempotency-Key does not add the text again,
                              for 24 hours, also after a restart (the last 256 keys).
  POST   /api/edit/<path>     {"old": "text", "new": "other text"}: replace old by new,
                              if the current text has old exactly once; otherwise 409
                              and nothing changes. No ETag needed, If-Match is
                              optional. Text files only, exact match, no patterns.
                              "new": "" deletes the text; ?empty=true allows an empty
                              file as the result. An Idempotency-Key works as for append.
  POST   /api/properties      {"path": "a.md", "set": {"status": "done"}, "remove": ["x"]}:
                              set or remove properties of a .md file, see below. No ETag
                              needed, If-Match is optional.
  POST   /api/rename          {"from": "a.md", "to": "b.md"}: rename or move one
                              file. An existing target is refused. To complete a
                              rename that was interrupted, add "resume": true: if the
                              target has the same contents, only the source is
                              deleted. Links in other notes are not changed. Obsidian
                              Sync keeps the earlier versions under the old name.
  DELETE /api/notes/<path>    delete a file, with If-Match, or an empty folder, without.
                              A folder with anything in it is refused with 409; there
                              is no recursive delete.
  GET    /api/status          state of the synchronization
Folders cannot be created or renamed by themselves.

Append and edit keep what other devices have changed elsewhere in the note, and PUT, rename
and DELETE are refused if the note is not the version of the ETag. The sync server has no
conditional write, so this does not cover a change that another device stores within about
one round trip of the write. The API notices that afterwards: it makes an append or edit
again on top of that change ("merged_with_concurrent_change": true), and if that is not
possible, and for the others, the reply says in "overwrote" which version was replaced. That
one stays in the version history in Obsidian. GET /api/status lists the last 20 cases.
A DELETE has no reply body otherwise.

Agents use these operations as tools of the Model Context Protocol (MCP), at /mcp of the
same address, always on. The transport is Streamable HTTP; there is
no stdio transport. The token is the same, and so are all rules below. Tools:
  find_notes, search_notes, query_notes, read_note, notes_status
  append_to_note, edit_note, set_properties   no version needed
  create_note                 never replaces a note
  replace_note, rename_note   need the version that read_note returned
  delete_note                 the same, or without a version for an empty folder
  get_download_url, get_upload_url   transfer files that are not text, see below
No tool leaves a note empty or with nothing but whitespace, and there is no way to allow it.
read_note shows PNG, JPEG, GIF and WebP images of up to 2 MiB; of other files that are not
text, only type, size and version. find_notes shows the size of files other than .md. Results do not say where the files are on the disk.
Paths are given as in the vault, without encoding. With --read-only, the tools that
change something do not exist. A request with an Origin header that is not from a
loopback address gets 403, and so does one that arrives at a loopback address with
another name in its Host header. doc/mcp.md in the repository says how to connect.

get_download_url and get_upload_url return a curl command for the shell of the agent, with a
URL below /transfer/ of the same address. The random token in it is the only credential there. It
works for 10 minutes and until a restart, and is never logged. At most 100 URLs work at a time:
  download  GET or HEAD, repeatable. One file in the version that the tool named, or several,
            by paths or by folder with an optional glob, as a tar archive of at most 1000
            files and 256 MiB. With separate, a URL for each of at most 20 files. No ranges.
            If a file differs from what was announced, the connection is broken off.
            A file that the server has not downloaded yet gives 503 and is named. An
            archive cannot have two paths that only differ in letter case or Unicode form.
  upload    PUT of one file of at most 64 MiB, not empty. It creates the file, or replaces
            the version given to the tool, with the same checks as other changes, and works
            until one is stored or has an unknown outcome. Not with --read-only.
Two transfers can run at the same time; others wait 5 seconds and then get 503. The URL has the
IP address and port that the MCP request arrived at. If the Host header of that request has
another port or IP address, as with some tunnels, these two tools refuse.

The API answers as soon as it has checked the files of an earlier run, without
waiting for the network. Before the first sync has delivered the list of files,
reads return 503 instead of 404, and searches do so until every file has been
downloaded once. Files that cannot be downloaded are skipped and retried after 1
minute, doubling to 1 hour, also across restarts. After 10 failures in a row, the other
downloads wait too.

The API uses one connection to the sync server. It reconnects after 2 seconds,
doubling to 60. After 10 connections in a row that did not last 5 minutes, the wait
doubles up to 10 minutes. There are never more than 12 connections in 10 minutes. All
of that holds across restarts, because every connection is recorded in
.ob1/api-cache/connections.json first: if that is not possible, there is no connection.
If the server is busy (HTTP 429 or 503), the wait is 1 minute, doubling to 1 hour, and at
least what Retry-After says, up to 1 hour. "wait_reason" in GET /api/status says why
the API waits. A start asks for the full listing of the vault only if the last one is
older than 1 hour, or if something is wrong with the mirror or the index.
"What the daemon does when things go wrong" in doc/running-as-a-service.md has the
details for each kind of failure.

Every reply has the header X-Ob1-Sync-State, and X-Ob1-Last-Sync with the time of
the last sync. GET /api/status has the same state and all details:
  live           the mirror is up to date
  syncing        connecting, catching up, or downloading files
  offline        no connection, but the last sync was not long ago
  stale          not connected and up to date for longer than --stale-after
  mirror_error   connected, but nothing can be stored in the mirror, for example because
                 the disk is full or not writable. Nothing is downloaded until a local
                 test succeeds, after 1 minute, doubling to 1 hour. Or .ob1/api-cache/
                 cannot be written: then there is no new connection until that works,
                 with the same waits, and "storage_error" in GET /api/status says why
  auth_rejected  the sync server refuses the account token: run "ob1 login" and
                 restart the API; it retries after 1 minute, doubling to 1 hour

Without a connection, reads and searches continue from the mirror, while changes
return 503 with a Retry-After header. A file larger than the limit of the
sync server, or a request body of more than 64 MiB, is refused with 413. If the connection breaks during an upload, the
result is 502 or 504 and the file may or may not be stored: GET it after the
reconnect before writing again.

With --mirror DIR, the mirror is in a folder that agents may read directly, but
never write to. Its files are read-only. Whatever something else changes or adds
there is moved to .ob1/api-cache/rejected/ at the next check (--scan-interval, and
at startup), is reported in GET /api/status, and is never uploaded. DIR must be
empty or not exist the first time, its parent folder must exist, and it must not
be a symbolic link, have .ob1 in its path, or be the working directory, inside it,
or around it. Without --mirror, the mirror is private in .ob1/api-cache/files/.
To move a mirror, stop the API, move the folder, and start once with the new
--mirror (or none) and --mirror-moved. That is refused if the folder has anything in
it that the API does not know. If the new place is empty, all files are downloaded
again.

The API remembers the folder of --mirror itself, not only its path. If another one is
there, or none, because a disk is not mounted, a backup was restored or a link was
put there, it changes nothing in it and downloads nothing: at startup the command
fails, and while running the state is mirror_error until the folder is back. If the
folder was restored or copied, or is empty and is to be filled again, start once with
--mirror-moved. Do not keep that flag: it would also confirm the empty folder of a
disk that is not mounted.

The folders of the mirror are read-only as well, except on Windows, also without --mirror,
so that a direct edit fails at once. The API makes a folder writable only while it changes
something in it. DIR itself only loses its write permissions, so with mode 0750 or 0700 it
still keeps other users out. Before you move a mirror to another place, run "chmod u+w DIR",
or "chmod -R u+w DIR" if that is on another disk. To delete one, or .ob1, stop the API and
run "chmod -R u+w DIR && rm -rf DIR".

For 24 hours after a direct change in the mirror was found, every reply has the header
X-Ob1-Rejected-Changes with their number, and the JSON reply to every request that changes
something has it in "rejected_changes".

With --read-only, every request that would change something is refused with 403. With
--write-path FOLDER, which can be repeated, changes are only possible inside of these
folders of the vault; others get 403, and for a rename both paths must be inside. FOLDER
itself cannot be deleted, only empty folders inside it. FOLDER is a path in the vault such
as projects/agent, with exact letter case; it does not have to exist yet. A .ob1 folder is not possible, and neither are both flags together. GET
/api/status shows the limit as "writes": "all", "none" or the list of folders. This only
limits the API: whoever can run ob1 or read .ob1 here can still change everything.

With --git-repo PATH, every change of the mirror is also committed to a local git
repository, on a branch that belongs to this API. The git journal is a history for
people; nothing is ever read back from it into the vault.
  - PATH is created as a bare repository if it does not exist; its parent folder must
    exist. An existing repository can be bare or not. Its worktrees, index, HEAD and
    other branches are not touched. PATH must not be in the mirror folder or in
    .ob1/api-cache, nor contain them or the working directory. In the working
    directory it must be in .ob1, like .ob1/journal.git.
  - --git-branch must be a new branch or that of an earlier run: the first commit of
    each run makes it equal to the vault, whatever is in it. Nothing else may commit
    to it, and two APIs need two branches. The default is ob1/<hostname>, without the
    domain. If something else moves the branch, or it is checked out in a worktree,
    the journal stops and says so in GET /api/status. It is never merged, rewritten
    or overwritten.
  - Only text is committed: valid UTF-8 without NUL bytes, of at most 5 MiB. A file
    that is no longer text, or too large, is removed from the branch ("leave out" in
    the commit message), and is back when it is text again. --git-all commits all
    files.
  - Changes are committed after 2 seconds without another one, at the latest after 30,
    so a burst is one commit. The message starts with "sync:" for changes from other
    devices, "api:" for those made through this API, and "reconcile:" for what a
    comparison with the whole vault has found. That is made at startup, once
    everything is synchronized, and after a failure.
  - --git-push sends the branch to a remote of the repository, or to a URL or path,
    at most once per --git-push-interval and never forced. If the remote branch has
    other commits, pushing stops until a restart. It does not run git or ssh: ssh
    needs --git-ssh-key or a key in a running ssh-agent (SSH_AUTH_SOCK), and https needs
    the user name and token in the URL. Prefer the URL of a remote in the repository
    config to one on the command line, which other users can see. Only local paths and
    file:// need a git installation.
  - --git-ssh-key FILE is a private key for an ssh remote, for a service without an
    ssh-agent. The key must not be encrypted, because there is no way to give a
    passphrase, and only its owner may have access to FILE (mode 0600 or 0400).
    Otherwise ob1 does not start. Like ssh, ob1 only looks at the mode, not at ACLs. On
    Windows this flag is refused: use an ssh-agent there. FILE is read once, at startup.
    Use a key that can do nothing but push to that repository.
  - For ssh, with either kind of key, the host key of the server must be in
    ~/.ssh/known_hosts of the user that runs ob1, or in /etc/ssh/ssh_known_hosts; ob1
    never adds it. If it is not, "push" in GET /api/status has the state "failing" and
    an error with "knownhosts: key is unknown", or "unable to find any valid known_hosts
    file" if there is no such file at all. "knownhosts: key mismatch" means that the
    server has another key than the one that is known. To add a host, connect once as that
    user with "ssh -i FILE git@HOST" and compare the fingerprint.
  - Trouble with the repository never stops the API or a request. It is logged, is in
    GET /api/status, and is tried again after 5 seconds, doubling to 5 minutes. Only
    settings that can never work are refused at startup.
  - If the repository or the branch was there before and is missing, or only partly
    there, it may be on its way back from a backup. ob1 then writes nothing to it and
    goes on when it is complete. .ob1/git-journal.json has the last commit for this. To
    begin a new history, delete that file and what is left of the repository.
  - The commits have the notes in plain text, and also what is in .obsidian/, where
    plugins can keep passwords. Think of that before pushing them.

Operator diagnostics are written as JSON lines under .ob1/api-cache/logs/.
These logs include paths, counts, sync decisions, and errors, but not bearer
tokens, tokens of transfers or file bodies. They are limited by --log-max-mib per file, --log-max-files
and --log-max-age.

--dry-run is not supported: the command fails before it writes anything.

Only one API can run in a directory. It also does not start, and exits with status 1,
while ob1 put, rm, experimental mv, get or pull runs there; start it again after that.
On Windows, the API does not notice these commands, so wait for them yourself.

Path constraints: paths are vault-relative slash paths. Absolute paths, "." and
".." segments, backslashes, empty interior segments, and NUL bytes are rejected.
Paths with a ".ob1" segment, in any letter case, are always rejected, also when
the remote vault contains them. Other dot paths such as .obsidian/plugins/ can
be read and written. Changing a file needs its exact path: if only a path exists that
differs in letter case or in the Unicode form of accents, the result is 409.

Search runs ripgrep, which has to be in the PATH of the API; if it is not, searches
return 503 and GET /api/status says so. These query parameters are accepted, and
never command-line flags:
  q                the pattern, a Rust regular expression (required)
  path             search in this folder or file only
  glob             only matching files, or with a leading "!" all others; repeatable
  files_only=true  return paths instead of lines
  all=true         all text files instead of only .md
  hidden=true      also files and folders that start with a dot, like .obsidian
  ignore_case, fixed, word, multiline (=true), context=0..5, max_count=1..1000
  limit=1..1000    matches in all files together (default 100), or with files_only
                   files (default 10000); max_count is for each file
Ignore files in the vault have no effect. If there is more than limit, or the search
takes longer than 30 seconds, the reply has what was found, and "truncated": true.

GET /api/properties and query_notes list the .md notes whose properties match all conditions,
sorted by path, with the properties. They do not need ripgrep. The parameters:
  folder             only in this folder. Dot folders only if they are named here
  glob               only matching files, or with a leading "!" all others
  where=NAME=VALUE   the property is equal, or a list with an equal element; repeatable, and
                     the same name again means any of the values
  not=NAME=VALUE     leaves these notes out; repeatable
  has=NAME, missing=NAME   not empty; absent or empty; repeatable
  field=NAME         return only this property; repeatable. Default: all
  limit=1..1000      notes (default 100)
Names and values are compared without letter case, numbers by value (400 is 400.0), tags
without a leading #, and links by target, last part of the target, or alias. Dates are text.
A nested mapping never equals anything. There are no ranges, and tags in the text are not
found. Properties are what is between a first line --- and the next line ---, at most 64
KiB. Notes with invalid or unclosed ones are left out and named in "warnings".

POST /api/properties and set_properties change properties of one note and leave all other
bytes as they are: order, comments, blank lines, line ends, and the text. A value is a string,
a number, a boolean, or a list of these, which replaces the whole list. Names match without
letter case. The quotes and the form of a list stay as they are; a new property goes to the end,
with quotes only if YAML needs them, and a new list in lines with "  - ". A leading # of tags is
dropped. A note without properties gets them at the top. If all is as asked, nothing is stored,
so repeating is safe. Refused with 409, change these with /api/edit or edit_note:
  - a property that has properties of its own, a value on several lines, a YAML tag, or a list
    with more than simple values, or that is there twice in different letter case
  - frontmatter with YAML anchors or aliases, or that is not valid, not a mapping, or not closed
null, objects and lists in lists are refused with 400, and so is a name that is in both set
and remove. The result is read again and compared before it is stored. When somebody later
changes a property in Obsidian itself, that may write all of the frontmatter anew.
`),
		Example: strings.TrimSpace(`
  ob1 api --listen 127.0.0.1:27123
  ob1 api --listen 127.0.0.1:27123 --mirror ~/notes-mirror
  ob1 api --listen 127.0.0.1:27123 --read-only
  ob1 api --listen 127.0.0.1:27123 --write-path inbox --write-path projects/agent
  ob1 api --listen 127.0.0.1:27123 --mirror /data/notes-mirror --mirror-moved
  claude mcp add --transport http ob1 http://127.0.0.1:27123/mcp --header "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN"
  ob1 api --listen 127.0.0.1:27123 --git-repo .ob1/journal.git
  ob1 api --listen 127.0.0.1:27123 --git-repo ~/notes-history.git --git-branch ob1/mini --git-push ssh://git@nas.example/me/notes.git --git-push-interval 5m
  ob1 api --listen 127.0.0.1:27123 --git-repo .ob1/journal.git --git-push ssh://git@nas.example/me/notes.git --git-ssh-key ~/.ssh/ob1-journal
  git --git-dir .ob1/journal.git log --stat --branches='ob1/*'
  curl -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" http://127.0.0.1:27123/api
  curl -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" http://127.0.0.1:27123/api/status
  curl -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" -G http://127.0.0.1:27123/api/ripgrep --data-urlencode 'q=status: *done' -d path=projects -d context=1
  curl -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" -G http://127.0.0.1:27123/api/properties -d where=status=reading -d missing=rating -d field=author
  curl -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" --data-binary '- new entry' http://127.0.0.1:27123/api/append/log.md
  curl -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" -d '{"old": "- [ ] call Ann", "new": "- [x] call Ann"}' http://127.0.0.1:27123/api/edit/todo.md
  curl -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" -d '{"path": "books/a.md", "set": {"status": "done", "tags": ["book"]}, "remove": ["rating"]}' http://127.0.0.1:27123/api/properties
  curl -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" -H "If-Match: $ETAG" -d '{"from": "a.md", "to": "archive/a.md"}' http://127.0.0.1:27123/api/rename
`),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if rt.IsDryRun() {
				return errors.New("--dry-run is not supported for api")
			}
			if err := validateListenAddress(listenAddr, allowNonLoopback); err != nil {
				return err
			}
			if opts.StaleAfter <= 0 {
				return errors.New("--stale-after must be positive")
			}
			if opts.ScanInterval < time.Second {
				return errors.New("--scan-interval must be at least 1s")
			}
			if cmd.Flags().Changed("mirror") && strings.TrimSpace(opts.MirrorDir) == "" {
				return errors.New("--mirror needs a folder")
			}
			if logMaxMiB < 1 || logMaxMiB > 1<<20 || opts.Log.MaxFiles < 1 || opts.Log.MaxAge <= 0 {
				return errors.New("--log-max-mib (at most 1048576), --log-max-files and --log-max-age must be positive")
			}
			opts.Log.MaxBytes = logMaxMiB << 20
			writes, err := apiserver.NewWriteLimit(readOnly, writePaths)
			if err != nil {
				return err
			}
			opts.Writes = writes
			if err := checkGitFlags(cmd, &git); err != nil {
				return err
			}

			logger := rt.NewLogger(*debug)
			userState, err := rt.Store.Load()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return errors.New("no local session found; login first")
				}
				return err
			}
			vaultState, err := vaultstore.NewInDir(".").Load()
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return errors.New("no local vault config found; run `ob1 vault setup <id>` first")
				}
				return err
			}

			var journal *mirrorjournal.Worker
			if git.Repo != "" {
				git.VaultDir, git.MirrorDir, git.Logger = ".", opts.MirrorDir, logger
				if journal, err = mirrorjournal.New(git); err != nil {
					return err
				}
			}

			// Everything that can be wrong with the setup is found out before
			// anything is synchronized.
			manager := apiserver.NewManager(".", logger, userState.Token, vaultState, opts)
			if err := manager.Lock(); err != nil {
				return err
			}
			listener, err := (&net.ListenConfig{}).Listen(cmd.Context(), "tcp", listenAddr)
			if err != nil {
				return errors.Join(fmt.Errorf("listen on %s: %w", listenAddr, err), manager.Close())
			}
			defer listener.Close()
			auth, err := apiserver.LoadOrCreateAuth(".")
			if err != nil {
				return errors.Join(err, manager.Close())
			}

			manager.SetJournalStatus(func() any { return map[string]bool{"enabled": false} })
			if journal != nil {
				if err := journal.Open(); err != nil {
					return errors.Join(err, manager.Close())
				}
				defer journal.Close()
				manager.SetObserver(journal.Observe)
				manager.SetJournalStatus(func() any { return journal.Status() })
			}

			if err := manager.Start(cmd.Context()); err != nil {
				return err
			}
			if journal != nil {
				journal.Start(manager.Engine())
			}
			logger.Info("api server listening", "addr", listener.Addr().String())
			err = serve(cmd.Context(), listener, apiserver.NewServer(auth.Token, manager, logger).Handler(), logger)
			if journal != nil {
				journal.Stop() // before the mirror closes; the push is in Close
			}
			if err := errors.Join(err, manager.Close()); err != nil {
				return err
			}
			logger.Info("api server stopped")
			return nil
		},
	}

	cmd.Flags().StringVar(&listenAddr, "listen", "", "explicit HOST:PORT to listen on; loopback is required unless --allow-non-loopback is set")
	cmd.Flags().BoolVar(&allowNonLoopback, "allow-non-loopback", false, "allow binding the API server to a non-loopback host")
	cmd.Flags().DurationVar(&opts.StaleAfter, "stale-after", 2*time.Minute, "report the state \"stale\" when the last sync is longer ago than this")
	cmd.Flags().StringVar(&opts.MirrorDir, "mirror", "", "keep the mirror in this folder, where agents may read it, instead of in .ob1; must be empty or not exist the first time")
	cmd.Flags().BoolVar(&opts.MirrorMoved, "mirror-moved", false, "confirm for one start that the mirror is another folder than before: moved, restored, or empty to download everything again")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "refuse every change of the vault")
	cmd.Flags().StringArrayVar(&writePaths, "write-path", nil, "allow changes only inside this folder of the vault; can be repeated")
	cmd.Flags().DurationVar(&opts.ScanInterval, "scan-interval", 5*time.Minute, "check this often whether something else changed files in the mirror")
	cmd.Flags().Int64Var(&logMaxMiB, "log-max-mib", 10, "start a new action log file at this size in MiB")
	cmd.Flags().IntVar(&opts.Log.MaxFiles, "log-max-files", 10, "keep at most this many action log files")
	cmd.Flags().DurationVar(&opts.Log.MaxAge, "log-max-age", 30*24*time.Hour, "delete action log files that were last written longer ago than this")
	cmd.Flags().StringVar(&git.Repo, "git-repo", "", "commit every change of the mirror to this git repository; created as a bare one if it does not exist")
	cmd.Flags().StringVar(&git.Branch, "git-branch", "", "the branch for these commits, which nothing else may write to (default \"ob1/<hostname>\")")
	cmd.Flags().BoolVar(&git.All, "git-all", false, "commit all files, instead of only text")
	cmd.Flags().StringVar(&git.PushRemote, "git-push", "", "push the branch to this remote of the repository, or to this URL")
	cmd.Flags().StringVar(&git.SSHKey, "git-ssh-key", "", "unencrypted private key file for pushing over ssh, instead of an ssh-agent; not on Windows")
	cmd.Flags().DurationVar(&git.PushInterval, "git-push-interval", time.Minute, "push at most this often")
	cmd.Flags().StringVar(&git.AuthorName, "git-author-name", "ob1", "author of the commits")
	cmd.Flags().StringVar(&git.AuthorEmail, "git-author-email", "ob1@localhost", "email address of the author")
	_ = cmd.MarkFlagRequired("listen")

	return cmd
}

// checkGitFlags refuses flags without effect, and fills in the default branch.
func checkGitFlags(cmd *cobra.Command, git *mirrorjournal.Options) error {
	for _, name := range []string{"git-repo", "git-branch", "git-push", "git-ssh-key", "git-author-name", "git-author-email"} {
		if flag := cmd.Flags().Lookup(name); flag.Changed && strings.TrimSpace(flag.Value.String()) == "" {
			return fmt.Errorf("--%s must not be empty", name)
		}
	}
	for _, name := range []string{"git-branch", "git-all", "git-push", "git-push-interval", "git-ssh-key", "git-author-name", "git-author-email"} {
		if git.Repo == "" && cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s needs --git-repo", name)
		}
	}
	for _, name := range []string{"git-push-interval", "git-ssh-key"} {
		if git.PushRemote == "" && cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s needs --git-push", name)
		}
	}
	if git.PushInterval < time.Second {
		return errors.New("--git-push-interval must be at least 1s")
	}
	if git.Branch == "" {
		git.Branch = mirrorjournal.DefaultBranch()
	}
	return nil
}

// serve answers requests until ctx ends. It then takes no new ones, and gives
// those in progress shutdownLimit to finish.
func serve(ctx context.Context, listener net.Listener, handler http.Handler, logger *slog.Logger) error {
	server := &http.Server{Handler: handler, ReadHeaderTimeout: headerTimeout, IdleTimeout: idleTimeout}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down; a second signal ends the process at once")
	limit, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownLimit)
	defer cancel()
	if err := server.Shutdown(limit); err != nil {
		logger.Warn("cutting off requests that did not finish in time", "error", err)
		_ = server.Close()
	}
	return nil
}

func validateListenAddress(addr string, allowNonLoopback bool) error {
	if strings.TrimSpace(addr) == "" {
		return errors.New("--listen is required")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid --listen %q: expected HOST:PORT", addr)
	}
	if strings.TrimSpace(host) == "" {
		return errors.New("--listen host must be explicit; use 127.0.0.1:PORT or localhost:PORT")
	}
	if strings.TrimSpace(port) == "" {
		return errors.New("--listen port must be explicit")
	}
	if _, err := net.LookupPort("tcp", port); err != nil {
		return fmt.Errorf("invalid --listen port %q: %w", port, err)
	}
	if allowNonLoopback {
		return nil
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("--listen host %q is not loopback; use --allow-non-loopback to override", host)
}
