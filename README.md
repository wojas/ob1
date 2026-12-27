<p align="center">
  <img src="doc/assets/ob1-256.png" alt="ob1 logo" width="110" height="128">
</p>

# ob1

A command-line client for [Obsidian Sync](https://obsidian.md/sync) that lets you download, upload, and inspect vault contents without the Obsidian app.

Built in Go. Supports end-to-end encrypted vaults.

## Installation

```sh
go install github.com/wojas/ob1/cmd/ob1@latest
```

Requires Go 1.26 or later.

## Quick start

```sh
# Authenticate (interactive prompt for email/password/MFA)
ob1 login

# List your vaults and pick one to set up locally
ob1 vault list
ob1 vault setup <vault-id>

# Inspect and download
ob1 status                    # compare local files with the vault
ob1 list                      # list all remote files
ob1 cat path/to/note.md       # print a file to stdout
ob1 get path/to/note.md       # download specific files
ob1 get --merge note.md       # merge text changes when possible
ob1 pull --only-notes         # download all .md files
ob1 pull --delete-unknown     # mirror remote deletions for non-hidden files

# Upload
ob1 put path/to/note.md       # upload specific files
ob1 experimental mv note.md archive/note.md # experimental rename/move (see warning below)
ob1 rm path/to/note.md        # remove remote + local copy (local backup by default)
ob1 api --listen 127.0.0.1:27123 # run the MCP server for agents, and the REST API for scripts
```

Running `ob1 vault setup` in a directory creates a `.ob1/` folder that ties that directory to your vault. All subsequent commands operate relative to this directory.

## Commands

| Command | Description |
|---|---|
| `login` | Sign in to your Obsidian account. Accepts `--email`, `--password`, `--mfa` flags or prompts interactively. |
| `logout` | Sign out and delete the local session token. |
| `info` | Print account metadata. |
| `vault list` | List all vaults you own or have access to. |
| `vault setup <id>` | Configure the current directory for a specific vault. Prompts for your vault encryption password. |
| `list` | List all files in the remote vault. Use `--cached` to read from the local cache without contacting the server. |
| `status` | Compare local files with the remote vault in a `git status` style view. Use `-a` to include files that are already in sync. |
| `cat <path>` | Print a remote file's contents to stdout. |
| `get <file> [...]` | Download specific files. Skips files that are already up to date locally. Use `--merge` to merge text changes instead of overwriting. |
| `pull` | Download all remote files. Use `--only-notes` to limit to `.md` files, `--merge` to merge text changes, and `--delete-unknown` to remove non-hidden local files that no longer exist remotely. Existing files are backed up before overwrite or deletion unless `--no-backup` is set. Local files are compared by hash, not only by size and time. |
| `put <file> [...]` | Upload local files to the vault. Skips unchanged files. |
| `api --listen <host:port>` | Run an authenticated local MCP server for AI agents, and a REST API for scripts, for safer access to vault files. Requires an explicit listen address and binds only to loopback unless `--allow-non-loopback` is set. `--mirror <dir>` keeps the notes in a read-only folder that scripts may read directly. `--git-repo <path>` commits every change to a git repository. |
| `experimental` | Experimental commands with known sync bugs. Do not use on production data. |
| `experimental mv <source> <destination>` | Move or rename a remote file and its local copy. Destination must include a filename (directory paths like `archive/` are rejected). If the local destination exists, it is backed up by default; pass `--no-backup` to disable backups. Folders are not supported yet. |
| `rm <file> [...]` | Remove remote files from the vault and remove local copies. Local files are backed up by default; pass `--no-backup` to disable backups. Folders are not supported yet. |

`Ctrl-C` (or `SIGTERM`) stops a command in an orderly way; a second one ends it at once.

All commands support `--debug` for request and protocol logging (tokens, passwords and key hashes are redacted; account metadata such as your email address is not), `--no-cache` to bypass the local snapshot cache, and `--dry-run` to show what would change without making local changes. `status` also supports `-v` for human-readable explanations.

Paths with a `.ob1` segment, in any letter case, are never uploaded, written locally,
moved or removed, even if the remote vault contains them: that directory holds
credentials and state. `put`, `get` and `pull` also skip, with a warning, every path
that is a symbolic link in the local directory or goes through one, because it could
lead there or outside of the directory. Other dot paths such as `.obsidian/` are
synchronized like any other file.

`put`, `rm`, `experimental mv`, `get` and `pull` are refused, also with `--dry-run`, while `ob1 api` runs in the same directory, and `ob1 api` does not start while one of them runs (on Windows, that is not checked). `list`, `status` and `cat` keep working.

A failed, incomplete or corrupt download makes `cat`, `get` and `pull` fail
before anything is written, and `put` fails if the server does not acknowledge
every piece of an upload.

`api` does not support `--dry-run` because startup may create `.ob1/api-auth.json`,
`.ob1/api-cache/` and the repository of `--git-repo`.

## Notes for AI agents: MCP and REST

`ob1 api --listen 127.0.0.1:27123` starts a long-running local server for AI agents and
other automation. **Agents use its MCP server**, at `/mcp`: tools of the Model Context Protocol
such as `search_notes`, `query_notes`, `read_note` and `edit_note`. For PDFs, photos and other files that are not text,
they give the agent a `curl` command with a URL that works for 10 minutes. [`doc/mcp.md`](doc/mcp.md) has the list,
and says how to connect Hermes Agent, Claude Code and others.

The REST API below `/api`, the Safe Notes API, is for scripts and for agents without MCP, and
so is the command line `contrib/note`, see `contrib/README.md`. Both have the same token and the
same checks. Every request requires this header, except for the URLs of single transfers below `/transfer/`:

```http
Authorization: Bearer <token>
```

To run it all the time with launchd or systemd, and to hand the token to an agent,
see `doc/running-as-a-service.md`. Only one API can run per vault directory.

The token is generated once in `.ob1/api-auth.json`. The server keeps
a complete local mirror synchronized while running and serves reads/searches
from that mirror. Agents should receive the bearer token from their operator or
environment and must never read or modify `.ob1/` state directly.
`doc/safe-notes-api-agent-guide.md` explains REST to agents that have no MCP.
Operator diagnostics are written as JSON lines under `.ob1/api-cache/logs/`, at most
10 files of 10 MiB and 30 days old (`--log-max-files`, `--log-max-mib`,
`--log-max-age`).
The API records its last synced version and listing in `.ob1/api-cache/index.json`
and reconciles that state on startup, including local removal of files deleted
upstream. Startup also checks every mirrored file against its hash and downloads
damaged ones again. A corrupt index is kept as `index.json.corrupt-<timestamp>`,
and only files that differ from the vault are downloaded again.

The API uses one connection to the sync server for everything. When it breaks,
it reconnects after 2 seconds, doubling to 60, and up to 10 minutes after 10 connections
in a row that did not last. It never opens more than 12 connections in 10 minutes. All
of that holds across restarts, and without a disk to record it on, there is no connection.
After a rejected account token it waits 1 minute, doubling to 1 hour. Once a day, and at a
start if the last time was more than an hour ago, it compares the mirror with the full
remote listing. What it does in each kind of failure is in
[doc/running-as-a-service.md](doc/running-as-a-service.md#what-the-daemon-does-when-things-go-wrong).

- The API starts without waiting for the network. Reads, listings and searches keep
  working from the mirror without a connection. Changes return `503` with
  `Retry-After` until it is back. Before the very first sync, reads return `503` too.
- `GET /api/status` and the headers `X-Ob1-Sync-State` and `X-Ob1-Last-Sync` on every
  reply tell how current the mirror is: `live`, `syncing`, `offline`, `stale` (no sync
  for longer than `--stale-after`, 2 minutes), `mirror_error` (nothing can be stored in
  the mirror or in `.ob1/api-cache/`, or the folder of the mirror is gone), or `auth_rejected` (run `ob1 login` and restart).
- `--read-only` refuses every change with `403`. `--write-path <folder>`, which can be
  repeated, allows changes only inside of these folders of the vault; both paths of a rename
  must be inside. The folders themselves cannot be deleted. `GET /api/status` shows the limit as `writes`.
- With `--mirror <dir>`, the mirror is in a visible folder with read-only files, which
  scripts may read directly. The MCP tools do not tell agents about it. The folder must be empty or not exist the first time, and
  must be outside of the vault directory. To move it later, stop the API, move the
  folder, and add `--mirror-moved` for one start.
- The folders of the mirror are read-only too, except on Windows, so that a direct edit fails
  at once. ob1 only takes the write permissions away from `<dir>` itself: with mode `0750` it
  still keeps other users out. To move a mirror to another place, run `chmod u+w <dir>` first. To delete one, or
  `.ob1/`, stop the API and run `chmod -R u+w <dir> && rm -rf <dir>`.
- As long as the mirror does not have all files yet, `mirror.readable` in `GET /api/status` is
  `false`, and agents must not read it directly.
- The API remembers which folder is the mirror, not only its path. If another or an empty
  one is there, for example because a disk is not mounted, nothing in it is changed and
  nothing is downloaded. `--mirror-moved` confirms a restored copy, or an empty folder to
  download everything again.
- Nobody may change files in the mirror. The API looks for that at startup and every 5
  minutes (`--scan-interval`), moves such files to `.ob1/api-cache/rejected/`,
  restores the version of the vault, and reports it in `GET /api/status`. Nothing in
  that directory is uploaded or deleted; clean it up yourself.
- For 24 hours after such a change was found, every reply has their number in the header
  `X-Ob1-Rejected-Changes`, and the JSON replies to changes have it in `rejected_changes`.
- With `--git-repo <path>`, see [below](#git-journal), the API commits every change of the
  mirror to a git repository.
- A file that cannot be downloaded does not stop the others. `GET` returns its
  previous version, or `503` if there is none, and the download is retried after
  1 minute, doubling to 1 hour. While the mirror takes no files, because its disk is full
  or not writable, nothing is downloaded, and only a local test is repeated.
- Before each write, the API waits until it has every change that the sync server
  sent earlier, and then checks the ETag. The sync protocol has no conditional
  upload, so a change that another device makes during the last round trip of a
  write can still be overwritten. It stays in the version history of Obsidian Sync. The API
  notices this: an append or edit is made again on top of that change, and otherwise the reply
  has `overwrote`. `GET /api/status` lists the last cases.
- If the connection breaks during an upload, the API returns `502` or `504`, because
  the file may or may not be stored. `GET` shows which after the reconnect.
- When two file names differ only in letter case or Unicode form and the local
  filesystem cannot keep both, one keeps its name in the mirror. The other is
  kept in `.ob1/api-cache/collisions/`: `GET`, `PUT` and `DELETE` work as usual,
  but search does not find it and says so.
- A write that would leave an empty file needs `?empty=true`. The MCP tools never leave a note
  that is empty or only has whitespace.
- Writing needs the exact path of a note. Changes return `409` if only a
  note exists whose name differs in letter case or Unicode form. Reads accept any
  Unicode form and return the exact path in `X-Ob1-Path`.
- A rename sends what the official client sends: the file under its new path with a
  reference to the old one, then the deletion of the old path. If it is interrupted, the
  same request with `"resume": true` completes it. Without that, a target that exists is
  refused, also if it has the same contents, unless the API knows that it started the rename.
  Obsidian Sync records the rename, but keeps the
  earlier versions under the old name. Links in other notes are not changed.
- An append or edit with an `Idempotency-Key` can be repeated after an unknown outcome
  without making the change twice. The last 256 keys and renames are remembered for 24 hours,
  also when the API restarts.
- Search needs [ripgrep](https://github.com/BurntSushi/ripgrep) in the `PATH` of the API.
  Command-line flags are never passed on.

Useful endpoints:

| Endpoint | Description |
|---|---|
| `POST /mcp` | MCP server for agents (Streamable HTTP), see `doc/mcp.md`. |
| `GET`, `PUT /transfer/<token>/<name>` | Transfer of files with a URL from the tools `get_download_url` and `get_upload_url`. |
| `GET /api` | Agent instructions with examples and constraints. |
| `GET /api/status` | State of the synchronization and the mirror, as JSON. |
| `GET /api/notes/<path>` | Return a file body with `ETag` and `X-Ob1-ETag`, or list a folder. |
| `GET /api/list?regexp=<re>` | List the whole vault, optionally filtered by Go regexp (`ignore_case=true` ignores letter case) and to one folder (`path=<folder>`). |
| `PUT /api/notes/<path>` | Create or update a file. Existing files require `If-Match`; `If-None-Match: *` creates only. An empty body needs `?empty=true`, also for a new file. |
| `POST /api/append/<path>` | Add text at the end of a file, or create it. No `If-Match` needed. To create an empty file, `?empty=true` is needed. |
| `POST /api/edit/<path>` | Replace a piece of text: `{"old": "a", "new": "b"}`. Refused unless `old` is in the current text exactly once. No `If-Match` needed. |
| `POST /api/properties` | Set or remove properties (YAML frontmatter) and leave the rest of the note byte for byte: `{"path": "a.md", "set": {"status": "done"}, "remove": ["rating"]}`. Refused for nested properties, values on several lines, and YAML anchors. No `If-Match` needed. |
| `POST /api/rename` | Rename or move a file: `{"from": "a.md", "to": "b.md"}`. Requires `If-Match` with the ETag of the source. |
| `DELETE /api/notes/<path>` | Delete a file, which requires `If-Match`, or an empty folder. |
| `GET /api/ripgrep?q=<regexp>` | Search with ripgrep. Options: `path`, `glob`, `files_only`, `all`, `hidden`, `ignore_case`, `fixed`, `word`, `multiline`, `context`, `max_count` per file, `limit` in total (default 100 matches). |
| `GET /api/properties?where=<name>=<value>` | List the `.md` notes whose properties (YAML frontmatter) match, with the properties. Options: `folder`, `glob`, `where`, `not`, `has`, `missing`, `field`, `limit` (default 100 notes). No ranges, and no tags in the text. |

The HTTP `ETag` header is quoted as required by the HTTP spec. For easier agent
use, JSON `etag` fields and `X-Ob1-ETag` contain the bare hash, and `If-Match`
accepts either the quoted ETag or the bare hash.

Paths are vault-relative slash paths. Absolute paths, `.` or `..` segments,
backslashes, empty interior segments, and NUL bytes are rejected, and so is any
path with a `.ob1` segment in any letter case. Other dot paths such as
`.obsidian/plugins/` can be read and written. The API does not expose creating or renaming folders, or deleting one that is not empty.

### Git journal

```sh
ob1 api --listen 127.0.0.1:27123 --git-repo .ob1/journal.git
git --git-dir .ob1/journal.git log --stat --branches='ob1/*'
```

With `--git-repo <path>`, the API commits every change of the mirror to a branch of its
own, whether another device made it or an agent. Nothing is read back from there into
the vault.

| Flag | Default | |
|---|---|---|
| `--git-repo <path>` | off | A new path becomes a bare repository. In an existing one, only the branch is touched, not its worktrees, index, `HEAD` or other branches. |
| `--git-branch <name>` | `ob1/<hostname>` | Must be new, or from an earlier run: its contents become those of the vault. Nothing else may commit to it. |
| `--git-all` | off | Commit all files. Otherwise only text: valid UTF-8 without NUL bytes, at most 5 MiB. |
| `--git-push <remote>` | off | Push the branch to a remote of the repository, a URL or a path. Never forced. |
| `--git-ssh-key <file>` | ssh-agent | Private key for pushing over ssh: not encrypted, and with mode `0600` or `0400`. Not on Windows. The host must be in `known_hosts`. |
| `--git-push-interval <duration>` | `1m` | Push at most this often. |
| `--git-author-name`, `--git-author-email` | `ob1`, `ob1@localhost` | Author of the commits. |

- A burst of changes is one commit, made after 2 seconds of silence or at the latest after
  30. Messages start with `sync:` (another device), `api:` (this API), or `reconcile:` (found
  by comparing everything, which happens at startup and after a failure).
- If something else moves the branch, or it is checked out, the journal stops until that is
  undone. It never merges or overwrites. This and all other trouble with git shows in
  `journal` in `GET /api/status`, and does not affect syncing or requests.
- If the repository or the branch is missing, or only partly there after a restore, the journal
  waits until it is complete. To begin a new history instead, delete `.ob1/git-journal.json` and
  what is left of the repository.
- The repository cannot be in the mirror folder, in `.ob1/api-cache/`, or around them or the
  vault directory. In the vault directory, it has to be in `.ob1/`.
- The commits have the notes in plain text, and also the settings in `.obsidian/`, where
  plugins can keep passwords.

`doc/running-as-a-service.md` says which authentication a push can use.

## Experimental Commands

- `ob1 experimental ...` commands have known sync bugs and are not safe for production data.
- For agent workflows, prefer manual rename semantics:

```sh
cp old/path.md new/path.md
ob1 put new/path.md
ob1 rm old/path.md
```

## Local state

| Path | Contents |
|---|---|
| `~/.ob1/user.json` | Session token (user-level, shared across vaults) |
| `.ob1/vault.json` | Vault config: ID, host, encryption key, device name, and sync state |
| `.ob1/cache.json` | Cached remote file listing for faster `list` and `status` |
| `.ob1/api-auth.json` | Local REST API bearer token |
| `.ob1/api-cache/` | Materialized cache used by `ob1 api` |
| `.ob1/api-cache/logs/` | Private API action logs for operator debugging |
| `.ob1/api-cache/rejected/` | Files that something else put in the API mirror; never deleted by ob1 |
| `.ob1/journal.git` | A good place for the repository of `ob1 api --git-repo`, but not the default |
| `.ob1/git-journal.json` | The last commit on the branch of each git journal, to notice that it is missing |
| `.ob1/base/` | Merge bases used by `get --merge` and `pull --merge` |
| `.ob1/backup/` | Backups created by `pull` before overwriting or deleting local files |

All credential files are written with mode 0600.

## Limitations

- **Encrypted vault setup** requires a password-based vault with an exposed salt. Managed-encryption (Obsidian-hosted key) vaults are not yet supported.
- **Merge support is incomplete.** `--merge` only applies to text files, depends on `diff3`, and uses locally stored merge bases. If no base exists yet, `ob1` falls back to standard two-way conflict markers instead of a full three-way merge.
- **Binary conflicts are not merged.** If a binary file changed both locally and remotely, `ob1` overwrites the local copy during `pull`, with a backup by default.
- **There is no continuous sync loop for a working directory.** Sync is explicit: you run commands such as `pull`, `get`, and `put` yourself. Only the mirror of `ob1 api` follows the vault by itself.
- **History and restore flows are not exposed yet.** The client does not currently let you browse or recover older remote revisions from the CLI.

## Contributing

Contributions are welcome! For bug fixes and small improvements, go ahead and open a PR. For refactoring or larger changes, please open an issue first to discuss the approach.

AI-assisted contributions are welcome. If you used AI tools, please verify and test all changes yourself before submitting, and mention the models used in your PR description.

`cmd/ob1-probe` is a tool for development. It records how a sync server behaves, only with a separate test vault; see [spec/real-server-probe.md](spec/real-server-probe.md).

## License

MIT. See [LICENSE](LICENSE).
