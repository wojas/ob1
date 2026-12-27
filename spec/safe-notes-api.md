# Safe Notes REST API

This document specifies the local REST API exposed by `ob1 api`.

## Command

`ob1 api --listen HOST:PORT` starts a long-running local HTTP server for agent
access to the configured vault.

- `--listen` is required and must include an explicit host and port.
- By default, the host must be loopback: `127.0.0.1`, `::1`, or `localhost`.
- Non-loopback binds require an explicit `--allow-non-loopback` flag.
- `--dry-run` is rejected before auth files, caches, the lock file, remote state,
  or other state can be written.

| Flag | Default | Meaning |
|---|---|---|
| `--mirror DIR` | `.ob1/api-cache/files/` | Folder of the mirror, see "Mirror folder" |
| `--mirror-moved` | off | Confirms for this start that the mirror is another folder than before |
| `--scan-interval D` | `5m` | How often foreign changes of the mirror are looked for |
| `--read-only` | off | Refuse every change, see "Write limit" |
| `--write-path FOLDER` | all | Allow changes only inside this folder; can be repeated |
| `--stale-after D` | `2m` | Age of the last sync that makes the state `stale` |
| `--log-max-mib N` | `10` | Size of an action log file |
| `--log-max-files N` | `10` | Number of action log files |
| `--log-max-age D` | `720h` | Age of the last line in an action log file |

While the API runs, `ob1 put`, `rm`, `experimental mv`, `get` and `pull` fail in the same
directory, also with `--dry-run`. The first three would change the vault without a version
check, the others would write files that nobody keeps current. They have a shared lock on
the lock file from their start to their end, so several of them can run at once, but an API
that is started meanwhile ends with an error and a status that is not zero. A service manager
then starts it again. They do not wait for the lock.

- They create `.ob1/api-cache/lock` if it is missing, but not without `.ob1`, and not with
  `--dry-run`. So a dry run, which changes nothing, does not keep the very first API out.
- Without file locks that end with a process (anything but macOS, Linux and the BSDs, so also
  on Windows), and on a filesystem without locks, a command only looks at its start whether an
  API runs. Do not start the API during such a command there.

### Start

1. Take an exclusive lock on `.ob1/api-cache/lock`. A second API in the directory
   fails here, before it writes anything else.
2. Bind the port.
3. Load or create the token.
4. Load the index and check the mirror against it.
5. Answer requests, and synchronize in the background. A failing connection never ends
   the process.

### Stop

`SIGINT` and `SIGTERM` end the context of every command. The API then takes no new
requests, waits at most 10 seconds for those in progress, closes the sync engine, which
lets a write finish and saves the index (at most 15 seconds), and exits with 0. A
second signal ends the process at once. The lock is given up last. If the engine does not
stop in time, it is kept until the process ends.

## Authentication

Every request requires:

```http
Authorization: Bearer <token>
```

The token is stored in `.ob1/api-auth.json`:

```json
{
  "token": "...",
  "created_at": "2026-04-24T00:00:00Z"
}
```

If `.ob1/api-auth.json` does not exist, the API command generates it once on
startup with a cryptographically random token and file mode `0600`.

Agent-facing docs and live API instructions must tell agents to obtain the token
from their operator or environment and to never read, write, delete, rename, or
otherwise inspect `.ob1/` state directly.

## Cache

The API server continuously materializes a complete mirror of remote vault
contents under
`.ob1/api-cache/`.

- File bodies live under `.ob1/api-cache/files/`, or in the folder given with
  `--mirror`, under their vault paths.
- `.ob1/api-cache/collisions/` holds files whose name is taken, see "Colliding
  names". The names there are hashes of the vault paths.
- API metadata/index state lives outside `files/` under `.ob1/api-cache/`.
- Private operator diagnostics live under `.ob1/api-cache/logs/` as JSON lines.
  They should include paths, counts, sync decisions, and errors, but never
  bearer tokens or file bodies. A file is continued after a restart, and followed by a
  new one at 10 MiB. At most 10 files are kept, and none whose last line is older than
  30 days.
- `.ob1/api-cache/index.json` stores the sync cursor and, per path, the remote
  version and the version in the mirror. It is written at most every 5 seconds,
  also during the first sync, and when the API stops.
  It also has the time of the last sync, and whether the first sync was completed.
  Startup must load it, verify every referenced local file against its hash in
  the index, and perform a full remote
  reconciliation so files deleted upstream are deleted locally. A file that is
  missing or does not match its hash is downloaded again. After a crash this and
  the replay of changes since the saved cursor cover what the index misses.
- `.ob1/api-cache/keys.json` has the last renames, and the last appends and edits with an
  `Idempotency-Key`, 256 together, for 24 hours:
  hashes of the key, of the request, and of the file before and after it, the path, and
  the time, but no text. It is written before the upload and again after it, with mode
  `0600`. A corrupt one is renamed to `keys.json.corrupt-<timestamp>`, with a warning in
  the log, and its keys are forgotten.
- An index of an earlier version (`schema_version` 1) is read as a mirror in which
  every file has the listed version.
- An empty or corrupt `index.json` is renamed to
  `index.json.corrupt-<timestamp>`. A file in the mirror that has the contents of the
  version on the server is taken over; the rest is downloaded again.
- A downloaded body is stored only if its size and hash match what the server
  announced. An error reply never becomes a file.
- Normal `GET`, list, and ripgrep requests read from this synchronized mirror
  and do not wait for a new remote fetch.
- A mirrored file that something else changed or removed is detected by its hash
  when it is read, and downloaded again. It is never uploaded.

All cache filesystem access must be rooted. The implementation should use
`os.OpenRoot` / `os.Root` for operations in the mirror where possible,
plus explicit vault-path validation.

### Foreign changes

The mirror belongs to the API. Whatever it did not write there itself is a foreign
change. The API never uploads and never deletes it, but moves it to
`.ob1/api-cache/rejected/<time>/<path>` and restores the version of the server.

- An untracked file with the contents that the server has for its path is taken over
  instead, if the mirror misses that file.
- A scan looks for foreign changes at startup and every `--scan-interval`. A tracked
  file whose size or modification time is not the recorded one is hashed. If the hash
  differs too, it is moved aside (`changed`). An untracked file, or a folder without
  tracked files in it, is moved aside as a whole (`added`). A missing file is downloaded
  again (`removed`). Symbolic links count as files and are never followed.
- On a filesystem that ignores letter case or the Unicode form of names, a file or folder
  can get another spelling of its name while its contents stay the same. A scan renames it
  back in place. That is not counted as a foreign change. If something else has the right
  name, nothing is renamed, and `scan_error` names both.
- Before the API writes to a name in the mirror or removes it, it compares the hash of
  what is there, so that a foreign change between two scans is moved aside too.
- If `rejected/` is on another filesystem than the mirror, the files are copied with their
  modes and modification times, and then deleted from the mirror. Owners and extended
  attributes are not kept. A named pipe, socket or device cannot be copied: it, or the
  folder with it, stays where it is, and `scan_error` in the status names it.
- An untracked `.DS_Store` stays where it is. Folders with nothing else in them, and
  temporary files of the API itself, are deleted.
- A changed file with its old size and modification time is only found when it is read
  through the API, when it is about to be replaced, or at the next start.
- If the API did not stop in order, or lost its index, files that it wrote last are not in
  the index. The first scan then waits until the mirror is up to date, so without a
  connection foreign files stay in the mirror for that long. A version that was
  written before a crash, and is not the current one any more, counts as foreign.
- If the mirror folder itself is removed or replaced while the API runs, also by a
  symbolic link in place of a folder around it, nothing is changed in either folder, and
  nothing is downloaded. The state is `mirror_error` until the same folder is back.
  Only without `--mirror`, a missing folder is created again and filled.

### Mirror folder

With `--mirror DIR` the files have mode `0444`, and all folders in it `0555`, whatever the
umask is. `DIR` itself only loses its write permissions: with `0750`, it becomes `0550` and
still keeps other users away from all notes. If the API creates it, it gets `0555`. Agents
may read `DIR` directly. Files with a colliding name are not
in it, see "Colliding names". Without `--mirror` the modes are `0400` and `0500`.

Editing, creating, moving and deleting a file all need a writable file or folder, so an agent
that tries it gets "permission denied" at once, unless it changes the modes or runs as root.

- The API makes a folder writable for its owner while it changes something in it, and then
  read-only again. Only the folder of the file is concerned, the folders in which it creates
  or removes another one, and `DIR` while something foreign is moved aside.
- After a crash in between, the start makes all folders of the vault in the mirror read-only,
  and so does every scan. That also converts the mirror of an earlier version.
- A mode that cannot be set is not an error, for example because `DIR` belongs to another
  user. The API logs a warning at startup if `DIR` is not read-only.
- To move a mirror to another folder, its owner has to run `chmod u+w DIR` first. To delete
  it: `chmod -R u+w DIR && rm -rf DIR`. The same goes for `.ob1/`.
- On Windows the mode of a folder has no effect, so only the files of `DIR` are read-only.

Everything in `DIR` that is not part of the vault is moved out of it, so the API must
never take a folder that is used for something else. It refuses to start, without
changing anything, if

- `DIR` is a symbolic link or not a folder, or its parent folder does not exist,
- `DIR` is the working directory or its `.ob1/`, is inside one of them, or contains one of
  them, under any name that the filesystem has for them,
- `DIR` has a `.ob1` segment in its path,
- another running API uses `DIR`,
- `DIR` is not empty, unless `.ob1/api-cache/mirror.json` says that this folder is the
  mirror of this vault, see below,
- the mirror of this vault is recorded in another place. That includes a start without
  `--mirror` after one with it, and the reverse,
- the folder at the recorded place is another one than before, or is missing.

`--mirror-moved` lifts only the last three, and only if every file in the folder is in the
index with the same hash, and every folder is part of the vault. That is so for a mirror
that was moved or restored as a whole, and for an empty folder, which is then filled with
the whole vault. The flag is meant for one start. The API logs a warning if it is there
without need, because it would also confirm an empty folder later.

`mirror.json` has the absolute path with symbolic links in it resolved, and the device
and inode number of the folder. A path alone would hand over any folder that comes to be
there. If the numbers are not the recorded ones:

- A folder that is missing or has none of the files of the mirror is refused, if the
  mirror had files. Most likely its disk is not mounted, and accepting it would download
  the whole vault onto another disk.
- If only the device is another one, the folder is accepted without the flag if its
  contents pass the check above. Disks can get another device number at every mount.
- The same goes for a `mirror.json` of an earlier version, which has no numbers, and for
  systems without them (Windows).
- Everything else needs the flag, and has to pass the check. That includes a `.ob1/` that
  was copied to another machine.

The mirror in `.ob1/api-cache/files/` has no such record, because nobody else may put
anything there. `mirror.json` is separate from the index so that a corrupt index does not
make the folder unusable.

## Synchronization

`internal/syncengine` uses one long-lived websocket for everything: live changes,
downloads, uploads and deletes.

- One goroutine reads the connection. Pushes, `ready` and `pong` are events; any
  other text frame answers the request in progress, and binary frames belong to
  the download in progress. Requests are sent one at a time.
- Every network operation has a deadline: 60 seconds for a reply, 20 for a pong,
  2 minutes for each 2 MiB piece. While the server sends the changes after connecting,
  the next one must come within 60 seconds, whatever else it sends, and the last one
  within 15 minutes. After a missed deadline, or a reply that does
  not fit, the connection is closed and opened again. An idle connection is
  checked with a ping every 20 seconds.
- The server closes a connection about 120 seconds after the last message that it got,
  whatever it sends itself. So a ping is due 20 seconds after the last message that the API
  has *sent*, also while changes of other devices come in or a long download runs.
- Changes are applied per path to one state, and only if their `uid` is not older
  than what is known for that path. The mirror follows that state.
- After a disconnect, the API resumes from its cursor. Once a day, and
  when the order of two changes is in doubt, it asks for the full listing instead
  and removes what is not in it. That listing is the newest information there is,
  so it also wins over a version with a higher `uid`.
- A start resumes from the cursor in `index.json` too, unless the last full listing is
  older than 1 hour, the index is missing, corrupt, of an earlier version or of another
  vault, a mirrored file is missing or changed, or a full listing was due when the last run
  ended. If the server refuses the cursor with an error reply, or its version is lower than
  the cursor, the next connection asks for the full listing.
- An entry whose path cannot be decoded can be about any file. A full listing with such
  an entry updates and adds files, but removes none. The saved cursor stays before the
  first such entry, also for a live event, so that every resume gets it again. That ends
  with the next full listing without one, which is asked for at the usual time.
  `sync.undecodable` in the status counts them. If no entry of a listing can be decoded,
  the connection fails. An entry of which only the hash cannot be decoded is downloaded.

Connections are limited to spare the server:

- The first reconnect comes after 2 seconds, doubling to 60. After 10 connections in a row
  that did not last, it goes on doubling up to 10 minutes. One that is caught up and 5
  minutes old resets this.
- If the server refuses the connection, for example because the account token is
  not valid any more, the wait is 60 seconds, doubling to 1 hour. For HTTP 429 and 503 it is
  at least what `Retry-After` says, but never more than 1 hour. These two do not count as
  a rejected token.
- At most 12 connections are opened in 10 minutes. When the limit is reached, the API waits.
- The times of the connections, how many in a row did not last, and until when the server
  asked to wait are in `.ob1/api-cache/connections.json`, so restarts change nothing. A time in
  the future, by a clock that was set back, counts as now.
- This file, and the index if it has changed, are written before each connection. If that
  fails, there is no connection. The API tries to write them again after 1 minute, doubling to 1
  hour. The state is `mirror_error` meanwhile, and `sync.storage_error` says why. A connection
  that is open stays open.

Downloads:

- Until a new version is downloaded and verified, the previous one is served with
  its own ETag, in `GET` as well as in listings.
- A file that cannot be downloaded or stored is retried after 1 minute, doubling to
  1 hour, or as soon as it changes again. Nothing else waits for it, the start of
  the API included. A lost connection counts from the second time in a row. The index has
  the failures and the time of the next attempt, so a restart does not try again earlier.
- After 10 failed downloads in a row without one that worked, all of them wait, for 1 minute,
  doubling to 1 hour, and then one is tried.
- A download of 8 MiB or more is recorded in the index before it starts. If the process ends
  without having finished it, for example because it ran out of memory, that counts as a failure.
- `append` and `rename` download the current version themselves if the mirror does not have it. If
  that fails, they do it again after 1 minute at the earliest, and return an error until then.
- Before each download, a small temporary file shows whether the mirror takes files in
  that folder. If not, nothing is downloaded. After a file could not be stored, that
  test has the size of the file.
- If the mirror takes no files at all, because it is full, read-only or belongs to
  another user, every download waits. The test is repeated after 1 minute, doubling to 1
  hour, and only when it succeeds, the downloads continue. Until then, the state is
  `mirror_error`, and `mirror.error` in the status says why. A problem with one file or
  folder only stops the files that it is about.
- A file that takes the name of a folder, or the reverse, replaces it. Folders
  without files are not created in the mirror.

Colliding names:

- At startup the API finds out whether the filesystem of the mirror ignores letter
  case or the Unicode form of names.
- If several vault paths have the same local name, the first one in byte order
  keeps it. The others are stored in `collisions/`. They can be read and written
  as usual, but ripgrep does not search them. The same goes for the files below a
  path that is a file itself.
- After a rename that only changes the letter case or Unicode form of a folder, that folder
  can keep its old name in the mirror folder until the next scan. The API always shows the
  right one.
- If the vault has one folder in several spellings, the mirror has any of them.

The engine can report each change of the mirror to an observer
(`Manager.SetObserver`). Nothing uses it yet.

## Path Rules

API paths are slash-separated vault paths.

Reject paths that:

- are absolute
- are empty when a file target is required
- contain `.` or `..` segments
- contain empty interior segments
- contain backslashes
- contain NUL bytes
- contain a `.ob1` segment anywhere, in any letter case (`.OB1/x`, `a/.ob1/x`)
- escape the mirror folder after URL decoding

Remote entries with such a path are left out of the mirror and the listing.

Reads look a path up exactly as given, and if that does not exist, in any other
Unicode form with the same NFC form. Letter case is never ignored. Every successful
`GET` of a file or folder has the exact path in the header `X-Ob1-Path`, percent-encoded
as in a URL.

Changes of an existing file need its exact path. If a path does not exist, but one that
differs only in letter case or Unicode form does, every write returns `409 Conflict`,
and the hint has the existing path. Otherwise an ETag could match another note with
the same text, and a new note would be a second one that looks the same. New files and
folders get the NFC form of the requested name, inside the folder that exists.

Other dot paths, such as `.obsidian/plugins/x/main.js`, can be read and written:
agents need them to inspect and fix plugins and styles.

Folders may be listed, and deleted if they are empty, but this API does not support folder
writes, recursive deletes, or folder renames.

## Endpoints

### Write limit

With `--read-only`, every request that would change something returns `403 Forbidden`,
before anything else in it is looked at. With `--write-path`, the same goes for every path
that is not inside one of the folders; for a rename, for either of the two paths.

- A path matches if it starts with the folder and a slash, in any Unicode form. Letter case
  counts. A file with the path of the folder itself is not inside.
- For the deletion of an empty folder, that folder must be inside. So an allowed folder can
  be emptied, but not deleted itself, and neither can the folders around it.
- A folder with a `.ob1` segment, an absolute path, an empty one, and one with `.` or `..`
  is refused at startup, and so are both flags together. The folder does not have to exist.
  It is created with the first file, and so are the folders around it.
- The check is made for each request, and again by the sync engine for every write, so that
  an endpoint cannot forget it.
- The hint says that the API is read-only, or names the folders.

### Sync state

Every authenticated reply has the header `X-Ob1-Sync-State`, and `X-Ob1-Last-Sync` with
the time of the last sync in RFC 3339 form, unless there never was one. Both are read
before the reply is made. The last sync is the last time that the server confirmed that
nothing is missing, which happens about every 20 seconds. It survives a restart.

| State | Meaning |
|---|---|
| `live` | Every change up to now is known and in the mirror, except for files that cannot be downloaded. |
| `syncing` | Connecting, catching up, or downloading files. |
| `offline` | The connection failed, and the last sync was within `--stale-after`. |
| `stale` | Not connected and caught up, and the last sync is longer ago than `--stale-after`. |
| `mirror_error` | Connected, but nothing can be stored in the mirror, so it misses every change since then. Changes are still sent to the server. Or `.ob1/api-cache/` cannot be written and there is no connection, see `sync.storage_error`; changes return `503` then. Lasts until the operator solves that. |
| `auth_rejected` | The server refuses the account token. Lasts until the operator runs `ob1 login` and restarts the API. |

The first line that applies counts, in the order `mirror_error` without a connection, `auth_rejected`, `mirror_error`, `live`, `syncing`
while caught up, `stale`, `offline`, `syncing`.

### Rejected changes

An agent that edits the mirror directly has to find out that this has no effect. While
there are foreign changes (see above) that were found in the last 24 hours, every
authenticated reply has their number, at most 1000, in the header `X-Ob1-Rejected-Changes`.
The JSON of every reply to a `PUT`, `POST` or `DELETE`, whether it worked or not, then also has

```json
"rejected_changes": {"count": 2, "hint": "Files that were changed directly in the mirror folder were put back as they are in the vault; ..."}
```

A successful `DELETE` has no body, so there only the header says it.

### `GET /api/status`

Returns JSON. Times that never happened are left out. The lists of files have at most 20
entries; the counts are complete. `retry_at` and `error` are left out if there is none.

```json
{
  "state": "live",
  "version": "v0.5.0 (commit 0123456789ab)",
  "started_at": "2026-12-26T10:00:00Z",
  "uptime_seconds": 86400,
  "writes": "all",
  "sync": {
    "connected": true,
    "caught_up": true,
    "initial_sync": false,
    "auth_rejected": false,
    "cursor": 12345,
    "last_sync": "2026-12-27T10:00:00Z",
    "last_full_sync": "2026-12-27T09:59:58Z",
    "stale_after_seconds": 120,
    "last_error": "read websocket message: EOF",
    "storage_error": "left out if there is none",
    "overwrites": {
      "count": 1,
      "recent": [{"path": "todo.md", "uid": 12344, "device": "phone", "time": "2026-12-27T09:58:00Z", "at": "2026-12-27T09:58:01Z", "merged": true}]
    },
    "undecodable": {"count": 1, "uids": [12340], "error": "decode remote path for uid 12340: ..."},
    "connections": {
      "used": 1,
      "max": 12,
      "window_seconds": 600,
      "exhausted": false,
      "next_attempt": "2026-12-27T10:00:02Z",
      "wait_reason": "the last 12 connections failed or ended early",
      "early": 12
    }
  },
  "mirror": {
    "path": "/Users/you/notes-mirror",
    "readable": true,
    "files": 3075,
    "folders": 210,
    "pending": {"count": 0, "files": []},
    "unavailable": {
      "count": 1,
      "files": [{"path": "a.pdf", "error": "download: boom", "retry_at": "2026-12-27T10:01:00Z"}]
    },
    "collisions": {"count": 0, "files": []},
    "foreign_changes": {
      "count": 1,
      "last_24_hours": 1,
      "rejected_dir": "/Users/you/vault/.ob1/api-cache/rejected",
      "recent": [{
        "path": "todo.md",
        "kind": "changed",
        "at": "2026-12-27T09:55:00Z",
        "size": 123,
        "kept_as": "/Users/you/vault/.ob1/api-cache/rejected/20261227T095500.000000000Z/todo.md"
      }]
    },
    "last_scan": "2026-12-27T09:55:00Z",
    "scan_error": "left out if there is none"
  },
  "search": {"available": true},
  "journal": {
    "enabled": true,
    "repo": "/Users/you/vault/.ob1/journal.git",
    "branch": "ob1/mini",
    "content": "text",
    "commit": "0123456789abcdef0123456789abcdef01234567",
    "commit_time": "2026-12-27T09:59:00Z",
    "pending": 0,
    "reconcile_pending": false,
    "stopped": "left out unless somebody has to do something",
    "last_error": "left out if there is none",
    "retry_at": "2026-12-27T10:00:05Z",
    "push": {
      "remote": "ssh://***@nas.example/me/notes.git",
      "state": "failing",
      "last_push": "2026-12-27T09:00:00Z",
      "last_error": "left out if there is none"
    }
  }
}
```

- `writes` is `"all"`, `"none"` with `--read-only`, or the list of the `--write-path` folders.
- `initial_sync` is true until everything was downloaded once. Until then `files` minus
  `pending.count` is the progress.
- `last_error` and `next_attempt` are there while there is no connection. `wait_reason` too, if
  the wait is longer than usual. `early` counts the connections since the last one that
  lasted 5 minutes; the open one counts until then.
- `storage_error` says why `.ob1/api-cache/` cannot be written. The state only changes when
  that keeps the API from connecting.
- `overwrites` are versions of other devices that a change of the API replaced, see `overwrote`
  below. `count` is a total that survives restarts. `recent` has the last 20, newest last.
  `merged` says that the change was made again on top of that version. Each one is also a
  warning in the log.
- `undecodable` is left out if there is none. Such entries do not change the state. `uids`
  has at most 20.
- `mirror.error` and `mirror.retry_at` are there while the mirror takes no files at all, also
  if the state is another one because there is no connection. That includes a `path` that
  is not the folder of the mirror any more.
- `readable` is true with `--mirror`, once every file has been downloaded or was found to be
  unavailable, and unless there is a `mirror.error`. It stays true after a disconnect and a
  restart. If files turn out to be missing from the mirror, at a start or later, it is false
  until they are back, also after another restart without a connection.
  Agents must not touch `path` otherwise.
- `search.available` is false if the API cannot find ripgrep, and `error` then says why.
- `foreign_changes.count` is a total that survives restarts. `recent` has the last 20,
  newest last. `kind` is `changed`, `added` or `removed`; the last has no `kept_as`. `size`
  is that of the file that was moved aside, and 0 for everything else. The contents are
  only in `rejected_dir`, for the operator.
- `journal` is about the git journal, see below. Without `--git-repo` it is only
  `{"enabled": false}`. Nothing in it has an effect on `state`.
  - `content` is `text` or `all` (`--git-all`). `commit` is the tip of the branch.
  - `pending` counts the changed files that are not committed yet. While
    `reconcile_pending` is true, all files are still to be compared with the branch, and
    `pending` does not count what that will find.
  - `stopped` says why nothing is committed until somebody acts: the branch was moved or
    is checked out, or a part of the repository is missing. `last_error` has the error itself, or that of another failure, and
    `retry_at` the time of the next attempt.
  - `push` is left out without `--git-push`. `remote` has no credentials. `state` is `done`,
    `pending`, `failing` (tried again later) or `rejected` (the remote branch has other
    commits; no more pushes until a restart).

### Git journal

With `--git-repo`, every change of the mirror becomes a commit on one branch of a git
repository. Packages: `internal/gitjournal` for the repository, `internal/mirrorjournal` for
when and what to commit.

- The engine only tells the worker which paths have changed, up to 10,000 of them. The
  worker commits after 2 seconds without a change, at the latest after 30, and reads the
  bodies from the engine at that time, checked by hash. So a commit has the versions
  that the mirror has then, and a file that changed twice is in it once.
- Everything that could have been missed is made up for by a comparison of the branch with
  all files, in one commit: at startup, once the mirror is synchronized, after a failure,
  and after more than 10,000 changes at once. Nothing is committed before that. The list
  of files comes from the engine and not from the mirror folder. So names are always those
  of the vault, files in the collision store are included, and a file that cannot be
  downloaded stays in the branch as it was.
- A version of another device that a change of the API replaced (`overwrote`) was never in
  the mirror, so the journal does not have it. The hints only name the version history in
  Obsidian. After an automatic merge, the journal has the result.
- The deletion of an empty folder is not a commit, because git has no empty folders.
- Text is valid UTF-8 without NUL bytes, of at most 5 MiB (5,242,880 bytes). Other files
  are left out without `--git-all`, and removed from the branch if they were in it.
- The first word of a commit message is `sync`, `api` or `reconcile`, or `api+sync` for a
  mixed commit, in which every line has its own. A rename is an update and a delete. More
  than one file are listed in the body, up to 20.
- Paths with a segment that git refuses (`.git` and what filesystems take for it) are never
  committed.
- A failure is tried again after 5 seconds, doubling to 5 minutes. That includes a branch
  that was moved or is checked out: ob1 looks, but writes nothing until it is as before.
- The state of the repository never keeps the API from starting. `.ob1/git-journal.json` has the
  last commit for each repository and branch. If there is one, a missing repository is not
  created, a missing branch is not begun again, and a branch that only has an older entry in
  `packed-refs` is not continued: all of that can be a restore that is not finished. The same
  goes for a repository without `HEAD`, `config`, `objects` or `refs`, or with packed objects and
  no branch at all. Nothing is written until it is complete, or until that file is deleted. A
  branch that was moved to another commit while the API was stopped is still adopted.
- At the end, what is pending is committed within 3 seconds, including a write that ends
  while the engine closes, and pushed within 5.
- Refused at startup: a repository in `.ob1/api-cache` or the `--mirror` folder, or around
  one of them or the vault directory, and one in the vault directory that is not in `.ob1`.
  The git directory and all worktrees of the repository count too. Also a folder that has
  something else in it, an invalid branch name, and an unknown remote. The latter is only
  reported if the branch had a commit before, because the config can be missing for now.
- An ssh push uses the key of `--git-ssh-key`, or else an ssh-agent. A key file that is
  encrypted, that others can access, or that has no private key is refused at startup, and
  so is a key for a remote that is not ssh, and every key file on Windows. Access is judged by
  the mode of the file, as ssh does it, not by ACLs. It is read once. The key and its path are not in
  the status, the logs or the errors. Host keys are only checked against `known_hosts`.

### Before the first sync

As long as no listing was ever received, `GET /api/notes`, `GET /api/list`,
`GET /api/ripgrep` and `GET /api/properties` return `503 Service Unavailable` with `Retry-After` and the error
"initial sync in progress", never `404`. After that, only files that were not downloaded
yet return `503`, and searches do so until all files were downloaded once or found to be
unavailable.

### `GET /api`

Returns `text/markdown` agent instructions, the same text as
`doc/safe-notes-api-agent-guide.md`. With a write limit, a sentence about it is added below the
title. An agent that reads only this must be able to use the
API correctly, so it explains auth, freshness, ETags, append, rename, search with
examples, recovery per status code, path constraints, and what is not possible. The first 40
lines are enough for finding, reading, editing, appending to and creating notes. A test runs
all of its examples with `sh`.

### `GET /api/notes`

Lists direct children of the vault root.

### `GET /api/notes/{path}`

If `{path}` is a file, returns raw bytes and:

```http
ETag: "<sha256-of-plaintext-body>"
X-Ob1-ETag: <sha256-of-plaintext-body>
```

The body always matches the hash in the index, so this is the ETag that the
listing shows. If the mirrored file does not match, for example because it was
changed behind the server's back, the request returns `503 Service Unavailable`
without a body or ETag. So does a file that was not downloaded yet, or cannot be;
the error then says why. `Retry-After` says when to try again.

If `{path}` is a folder, returns a JSON direct-child listing.

### `GET /api/list?regexp=...`

Returns a recursive JSON listing of vault files and folders. Without parameters, that is
every known entry.

| Parameter | Meaning |
|---|---|
| `regexp` | Only entries whose full vault path matches this Go regexp, anywhere in the path. |
| `ignore_case=true` | Ignore letter case in `regexp`, without which it returns `400`. |
| `path` | Vault path of a folder: only what is inside it, at any depth. `404` if it does not exist, `400` if it is a file. |

Other parameters, a repeated one, and invalid regexps return `400`, because a listing that
silently ignores them is the whole vault.

### `PUT /api/notes/{path}`

Writes raw request bytes as a vault file.

- New files do not require `If-Match`.
- `If-None-Match: *` means "create only": if the file exists the request returns
  `412 Precondition Failed`. Any other `If-None-Match` value, or a combination
  with `If-Match`, returns `400`.
- `If-Match` on a path that does not exist returns `412 Precondition Failed`,
  because the note was deleted or renamed after the client read it.
- Existing files require an exact ETag in `If-Match`.
- The standards-compliant `ETag` response header is quoted, but `If-Match`
  accepts either the quoted header value or the bare hash to reduce agent and
  human copy/paste mistakes.
- Missing `If-Match` for an existing file returns `428 Precondition Required`.
- Non-matching `If-Match` returns `412 Precondition Failed`.
- An empty body returns `400`, unless `?empty=true` is given: a failed shell pipeline sends one.
  That goes for new files and files that are empty already, too. Other parameters return `400`.
- A path that exists as a folder returns `409 Conflict`.
- Successful writes return the new `ETag` and a small JSON response with the `path`
  that was written.
- If the server has stored the file but the local copy could not be written, the
  response also has `"mirror": "pending"`. The API repairs the copy by itself.

The following applies to all requests that change something:

- `overwrote` in the JSON: another device changed the same path at the same moment, after the
  last check of the API and before its change was stored, so that version was replaced. See
  "Conflict Guarantees" for when that can happen. For an append or edit, the API first tries to
  repair it.

  ```json
  "overwrote": {"path": "todo.md", "uid": 12346, "device": "phone", "time": "2026-12-27T10:00:00Z", "deleted": false, "hint": "Another device changed this note at the same moment. ..."}
  ```

  `uid`, `device` and `time` are those of the replaced version, which stays in the version
  history of its path in Obsidian. With `deleted: true`, the other device deleted the note, and
  the change created it again. For a rename, `path` can be the source: the renamed file then
  misses that change.

- `created_folders` in an error: the missing parent folders that were created on the server
  before the file was refused, or before the connection broke. They are not removed. The hint
  says so too. A folder that was being created when the connection broke is not in the list.
- `503 Service Unavailable` with `Retry-After`, and the same number as
  `retry_after_seconds` in the JSON: not connected, not up to date yet,
  or another write takes too long. The file was not changed. In the state `auth_rejected` the hint says that only
  the operator can help.
- `502 Bad Gateway` (connection lost, or an unknown reply) and `504 Gateway Timeout`
  (no reply): the write was sent and may or may not be stored. The mirror shows
  the truth after the reconnect.
- `413 Content Too Large`: the encrypted file is larger than the
  `perFileMax` of the server, or 199 MiB if it did not send one, or the request body is
  larger than 64 MiB (64 KiB for a rename). Nothing was sent.
- `500 Internal Server Error`: the server refused the change.

Example:

```http
PUT /api/notes/notes/todo.md
Authorization: Bearer <token>
If-Match: "abc123..."
Content-Type: text/markdown

updated body
```

### `DELETE /api/notes/{path}`

Deletes a vault file, or an empty folder.

- A file requires exact `If-Match`.
- `If-Match` accepts either the quoted `ETag` header value or the bare hash.
- Missing `If-Match` returns `428 Precondition Required`.
- Non-matching `If-Match` returns `412 Precondition Failed`.
- Missing files return `404`.
- A folder is only deleted if nothing is in it once everything that the server sent before is
  known, which is checked again directly before the deletion is sent. Otherwise the reply is `409 Conflict`, with the number of files and folders in it,
  at any depth, as `entries`. There is no recursive delete. A folder has no ETag, so the
  request has no `If-Match`; with one, it returns `409`.
- If another device adds a file to the folder in the same moment, within about one round trip,
  the API cannot notice that before the deletion. It sends a `push` with `folder` and
  `deleted` for the folder alone. The server then deletes only the entry of the folder: the
  file stays, as a probe of the real server showed, see `open-questions.md`, 14.
- Entries that the API left out because of their path, see "Path Rules", or that it cannot
  decode, are not counted.
- Successful deletes return `204 No Content`. Only if the deletion replaced a version that the
  API had not seen, the reply is `200` with `overwrote`.

### `POST /api/append/{path}`

Adds the request body, which must be UTF-8 text and not empty, at the end of a file. An empty
body returns `400`. Only with `?empty=true`, it creates an empty file if there is none.

- The text goes after the version that the server has at that moment. If the mirror does
  not have that version yet, it is downloaded first.
- A newline comes between the existing text and the new, unless the file is empty or
  ends with one. `newline=none` leaves it out. Nothing is added after the new text.
- A file that does not exist is created, with its parent folders. `must_exist=true`
  returns `404` instead.
- `If-Match` is optional. If it is there, it works as for `PUT`.
- `409 Conflict`: the path is a folder, the file is not UTF-8 text, only a similar path
  exists, or a problem with the key, see below.
- If another device changes the file at the same time, the append starts again from the
  new version, at most 5 times. After that it returns `503` with `Retry-After`, and
  nothing was written.
- If it turns out after the upload that it replaced a version of another device, the API
  downloads that version, appends the text to it, and uploads the result, so that both
  changes are in the file. The reply then has `"merged_with_concurrent_change": true`. It does
  that at most twice, and not if the version is a deletion or not text, if the file was
  changed again since, or if the second version has the text already or is from a third
  device. Then the reply has `overwrote`.
- The reply has the `ETag` of the new version and

  ```json
  {"ok": true, "path": "log.md", "etag": "abc123...", "size": 123, "created": false}
  ```

With the header `Idempotency-Key`, at most 200 printable ASCII characters, the same
request can be sent again after `502`, `504` or a lost reply, and the text appears once:

- If the text was stored, the reply is that of the first request, with
  `"repeated": true`. The `ETag` is the one after the append, and can be old by now.
- If the outcome was unknown, the API compares the hash of the file with what it was before
  and what it would be. If the file is exactly the result, the text was stored. If it is
  still the version from before, the text is appended now. If it is anything else, the reply
  is `409` and nothing is changed, also if the text is in the file: another device could have
  written it there.
- If the file does not exist any more, or was created and deleted since the first request,
  the reply is `409` too, and nothing is created. Otherwise a deleted note would come
  back, or the text would be in a renamed note and in a new one. The same goes for a file
  that did not exist before if a full listing or a restart came in between, because neither
  the listing nor the index has deleted files.
- The same key with another path or text, or for an edit, returns `409`, and nothing is done.
- A key is remembered for 24 hours after its last use, also across restarts, but only the
  last 256 of appends, edits and renames together. After that, a repeated request appends the text
  again. After a restart, a file that did not exist before the first request and does not
  exist now returns `409` too.
- If the key cannot be recorded, because `.ob1/api-cache/` cannot be written, the reply is
  `503` and nothing is sent.

### `POST /api/edit/{path}`

Replaces a piece of text in a file.

```json
{"old": "- [ ] call Ann", "new": "- [x] call Ann"}
```

- `old` must be exactly once in the version that the server has at that moment. The bytes are
  compared: no regular expression, no whitespace normalization, and letter case, Unicode form
  and line endings count. In a note with `\r\n` line endings, `old` and `new` need `\r\n` too.
- `409 Conflict` with `occurrences` in the JSON if `old` is there 0 times, or more than once.
  Places that overlap count separately, and counting ends at 100. Nothing is changed then.
- Both fields are required. `new` may be empty, which deletes the text. `400`: `old` is empty
  or equal to `new`, a field is missing or unknown, the JSON is not valid UTF-8, or has half
  of a surrogate pair as a `\u` escape. A request that would leave an empty file returns
  `400` too, unless `?empty=true` is given.
- Only UTF-8 text files, else `409`. The file must exist, else `404`. The request body may have
  64 MiB, as for an append.
- `If-Match` is optional. If it is there, it works as for `PUT`.
- If another device changes the file at the same time, the edit starts again from the new
  version, at most 5 times. After that it returns `503` with `Retry-After`. So an edit of
  another place is kept, and one of the same place gives `409`.
- If it turns out after the upload that it replaced a version of another device, the API makes
  the edit in that version, as for an append. If `old` is not in it exactly once, the edit stays
  as it was stored, and the reply has `overwrote`.
- The API reads the current version from the mirror. If that is behind, the edit waits up to
  30 seconds for the download, then returns `503`. Edits are made one after the other, and
  one that has to wait longer than 30 seconds for its turn returns `503`.
- The reply has the `ETag` of the new version and

  ```json
  {"ok": true, "path": "todo.md", "etag": "abc123...", "size": 123}
  ```

`Idempotency-Key` works as for an append, with the same rules for `"repeated": true` and
`409`, and is remembered as long. After an unknown outcome:

- The file has the result of the edit: it was stored.
- The file is still the version from before: it was not, and the edit is made now. The same
  contents in a newer version do not count, because somebody can have undone the edit.
- Anything else: the reply is `409` and nothing is changed, also if `new` is in the file.
  Another device could have written it, at another place.

A key that was used for an append is refused for an edit, and the reverse.

### `POST /api/rename`

Renames or moves a file.

```http
POST /api/rename
If-Match: "abc123..."

{"from": "inbox/idea.md", "to": "projects/idea.md"}
```

- `If-Match` is required and has the ETag of the source. It is missing: `428`. It does not
  match: `412`.
- Both paths are complete vault paths with the rules above. A path that starts or ends
  with a slash returns `400`.
- `400`: the JSON is not valid UTF-8, or has half of a surrogate pair as a `\u` escape.
- `resume` is optional. `true` says that an earlier attempt was interrupted, see below. Do
  not send it otherwise.
- `409 Conflict`: the source is a folder, the target exists or is a folder, a path
  differs only in letter case or Unicode form from another existing file, or both are the
  same path. A rename that changes only the letter case of the source is possible, on
  every filesystem.
- Missing parent folders of the target are created. A folder that is empty
  after that is not removed; `DELETE` does that.
- Links to the note in other notes are not changed.
- The reply has the `ETag` of the file and

  ```json
  {"ok": true, "from": "inbox/idea.md", "to": "projects/idea.md", "etag": "abc123...", "size": 123}
  ```

The sync protocol has no atomic rename. The API sends a `push` for the target, with the
hash of the body and with the source as `relatedpath`, uploads the body if the server asks
for it, and then deletes the source. This is what the official client sends. Before the
deletion it waits for a pong again, and checks that both files are still the same.
**The earlier versions stay under the old name.** The server records the rename, but the
version history of the new path starts with it. How the Obsidian apps show that is not known.

If the rename stops after the first change, the error has the state of both paths:

```json
{"error": "the rename is not complete (...)", "hint": "...", "paths": {"inbox/idea.md": "exists", "projects/idea.md": "unknown"}}
```

- The values are `exists`, `missing` and `unknown`. One of the two always has the text.
- `502`, `504`: the connection broke. `500`: the server refused the second change. The same
  request with `"resume": true` completes the rename: if the target has the contents of the
  source, only the source is deleted. If the source is gone
  already and the target matches `If-Match`, nothing is left to do. Both replies have
  `"resumed": true`. With `resume`, the client says that it started the rename: the API does
  not check that.
- Two notes can have the same contents without any rename, such as two empty ones. So
  without `resume`, a target with the contents of the source returns `409`, and nothing is
  deleted. If the source does not exist, and the target matches `If-Match`, the reply is `404`
  and says so: another device can have deleted the source of an unrelated note. The only
  exception is a rename with the same paths and contents that the API has started itself. It
  records that in `keys.json` before the first change, so this works after a restart too. A
  completed rename can be repeated until the API restarts or something happens to the source.
- `409`: another device changed one of the files in between. Both are kept.

### `GET /api/ripgrep?q=...`

Runs ripgrep on the mirror.

| Parameter | Meaning |
|---|---|
| `q` | Required. The pattern, a Rust regular expression. |
| `path` | Vault path of a folder or file to search in. `404` if it does not exist. |
| `glob` | Only files that match, or with a leading `!`, no files that match. Can be repeated, at most 20 times; the last one that matches wins. A glob with a slash in it starts at the vault root. |
| `files_only=true` | Return the paths of the files with a match, not the lines. `context` and `max_count` then have no effect. |
| `all=true` | Search all text files, not only Markdown. Files with a NUL byte are skipped. |
| `hidden=true` | Also search files and folders whose name starts with a dot. Not needed for a folder that is part of `path`. |
| `ignore_case=true`, `fixed=true`, `word=true` | Ignore letter case, take `q` literally, match whole words. |
| `multiline=true` | A match may span lines. |
| `context=N` | 0 to 5 lines around each match. |
| `max_count=N` | At most 1 to 1000 matching lines from each file. The rest of the file is left out, and `truncated` does not tell. Default: no limit per file. |
| `limit=N` | At most 1 to 1000 matches in all files together, 100 by default. Lines of `context` do not count. With `files_only=true`, the number of files, 10000 by default. |

Other parameters, a repeated one except `glob`, and wrong values return `400`.

- Command-line flags are never accepted, because some of them run programs. `rg` is
  invoked with `exec.CommandContext`, not a shell, with one argument per value: `--glob=`
  with a glob, and the pattern and the path after `--`. It ignores its own configuration.
- Only Markdown files are searched, which is `.md` in any letter case, also if a `glob`
  matches others.
- Ignore files such as `.gitignore`, in the vault or around the mirror, have no effect.
- Results have the exact vault path of a file. Files that are in the mirror folder but not
  in the vault never appear, and symbolic links are not followed.
- An invalid pattern or glob returns `400` with the message of ripgrep.
- `503` if `rg` is not in the `PATH` of the API. It is looked for at startup, which gives
  a warning, for each search, and for `search.available` in the status.

```json
{
  "matches": [
    {"path": "a.md", "line": 1, "text": "before", "context": true},
    {"path": "a.md", "line": 2, "column": 5, "text": "the needle"},
    {"path": "b.md", "line": 7, "end_line": 9, "column": 1, "text": "three\nlines\nof text"}
  ],
  "truncated": false,
  "warnings": ["not searched, because ...: A.md"]
}
```

- Matches are sorted by path. `line` and `column` start at 1. `column` counts bytes and is
  that of the first match in the line. `end_line` is there if `text` has several lines.
- Lines around a match have `context: true` and no `column`.
- `text` ends after 4096 bytes, and then has `cut: true`. If the line is not valid UTF-8,
  `text_base64` has the bytes, and `text` has U+FFFD in place of the wrong ones.
- With `files_only=true` there is `"files": ["a.md", "b.md"]` instead of `matches`.
- `truncated: true` says that there is more: the reply has at most `limit` matches or
  files, and 4 MiB of text, and a search is stopped after 30 seconds. `hint` then says how
  to narrow the search.
- `warnings` is left out if there are none. It names files that were not searched, because
  their name collides, they are not downloaded, they cannot be read, or something removed
  them from the mirror. One such file does not make the search fail.
- Before a search, the API looks if the files to search in are in the mirror. If some were
  removed, it starts a scan at once, which restores them. If `path` itself is missing, the
  reply is `503` with `Retry-After`. The same goes for all searches while the mirror folder
  is gone or another one is in its place.

### `GET /api/properties`

Lists the notes whose properties (YAML frontmatter) match, sorted by path. It reads the start of
every note in question for each request; there is no index, and it does not need ripgrep.

| Parameter | Meaning |
|---|---|
| `folder` | Vault path of a folder or file, like `path` of `/api/ripgrep`. |
| `glob` | Like there, but only once, and without `rg`. |
| `where=name=value` | The property equals the value, or is a list with an element that does. Repeatable: another name is another condition, the same name again allows another value. |
| `not=name=value` | Leaves out the notes for which this is so. Repeatable. |
| `has=name` | The property is there and not empty. Repeatable. |
| `missing=name` | The property is absent or empty. Repeatable. |
| `field=name` | Return only these properties. Repeatable. All by default. |
| `limit=N` | At most 1 to 1000 notes, 100 by default. |

All conditions have to hold; without any, all notes match. `name=value` is split at the first `=`. At most 100 names and values.

- Only `.md` files, in any letter case of that, and files in dot folders only if `folder` is in one.
- The properties are between a first line `---`, after an optional byte order mark, and the next line
  that is exactly `---`. Lines can end with `\r\n`. A note without that, or with nothing or only comments in
  there, has no properties, so it only matches without `where` and `has`.
- Names are compared without regard to letter case, and if a note has two that differ only in that, either counts.
- Values are compared as the text in the note, without space around it, YAML quotes and regard to
  letter case. Two decimal numbers are compared by value, exactly. A date is text.
- A value that is one `[[wikilink]]` also equals its target, the last part of the path in that, both without `.md` and
  `#heading`, and its alias. The value in the condition can have brackets or not.
- For `tags` and `tag`, one leading `#` is ignored on both sides. Tags in the text are not properties.
- A list in a list counts as its elements. A mapping equals nothing, but is not empty for `has` if it has something in it.
- Empty are null, text of only spaces, `[]`, `{}`, and a list with only such elements. To compare with an empty value is `400`.
- YAML aliases are replaced by what they stand for. The merge key `<<` is a property like any other.

```json
{
  "notes": [
    {"path": "books/a.md", "properties": {"status": "reading", "pages": 400, "tags": ["book"]}}
  ],
  "truncated": false,
  "warnings": ["left out, because the YAML of their properties is not valid, ...: b.md"]
}
```

- Numbers are written as in the note. What JSON cannot have, such as `007`, `0x1F` or `.inf`, is text, and
  so are dates. The properties are in the order of the note.
- `truncated` is set at `limit`, 4 MiB of text, or after 30 seconds, and `hint` says how to narrow the query.
- `warnings` names notes of which it is not known whether they match: not downloaded, removed from
  the mirror, properties not closed within the first 64 KiB, or not valid YAML. A property that is there
  twice, a second YAML document, values that are more than 256 KiB with aliases replaced, or nested more than
  32 deep count as not valid. Up to five are named for each reason.
- Files whose names collide in the mirror are read, unlike in a search.
- As in a search, the contents are not compared with their hash, because most of a note is not read.
- `503` as for a search.

### `POST /api/properties`

Changes properties of one `.md` file and nothing else in it. The body is JSON:

```json
{"path": "books/a.md", "set": {"status": "done", "tags": ["book", "poetry"]}, "remove": ["rating"]}
```

At least one of `set` and `remove` is needed. A value is a string, a number, a boolean, or a list of these, which replaces
the whole list. The reply has `path`, `etag`, `size` and `changes`, such as
`["status: develop -> done", "rating: removed", "tags: added [book, poetry]"]`. `If-Match` is optional, as for an edit, and
so is everything that is said there about changes of other devices. If all is as asked already,
nothing is stored and `changes` is empty. So a request can be repeated without an `Idempotency-Key`, which has no effect here.

The frontmatter is never written anew. The API finds the bytes of a value from its place in the YAML, and
replaces these:

- Properties keep their order. New ones come last, sorted by name. Comments, blank lines, indentation, line ends, a byte order mark and
  the text stay byte for byte. The comments and blank lines between the items of a list go only if the property is removed,
  and a comment on the line of a value or item goes with that line.
- A list in brackets stays one, and so does a list in lines. Items that stay keep their quotes and comments. A new list, or one in
  the place of a scalar, has lines with `  - `. An empty list is `[]`.
- If the old value, or all items of the old list, have the same quotes or none, the new one gets the same if it can be
  written like that. So the text `800` in the place of `400` has no quotes, and the number 5 in the place of `"4"` is `"5"`.
- Otherwise there are double quotes only if YAML needs them, or if a string would be read as a number, boolean or null. Dates have none.
- Names match without regard to letter case, and keep their spelling. For `tags` and `tag`, a leading `#` is dropped.
- A note without frontmatter gets it at the top. After the last property is removed, the two lines `---` stay.

Refused, with nothing changed:

| Status | Reason |
|---|---|
| `400` | A value that is null, an object or has a list in a list; a name that is empty, or given twice, also in both `set` and `remove` or in other letter case; a number of 2^53 or more, which is not exact in JSON; more than 100 properties; frontmatter that would be larger than 64 KiB; a path without `.md`. |
| `404` | The note does not exist. It is not created. |
| `409` | The property is a mapping, is on several lines, has a YAML tag, is a list with other than scalars (such as `[[link]]` without quotes), or is there twice. The frontmatter has an anchor or alias, is `{in: braces}`, has unusual line breaks, is not valid, or is not closed. |
| `500` | The check of the result has failed. |

Before anything is stored, the new text is read again, without what the change has found out: every property has to have
the value and place that it should, and the text after them has to be the same bytes. For example, an
indented comment after a removed property can become part of a literal text before it. That is found here.

When somebody changes a property in Obsidian itself, that may write all of the frontmatter in another format.

## Listing Shape

JSON list entries use this shape:

```json
{
  "path": "notes/todo.md",
  "name": "todo.md",
  "type": "file",
  "size": 123,
  "mtime": 1760000000000,
  "etag": "abc123..."
}
```

`type` is `file` or `folder`. Folders omit `etag`, and so do files that have no
local copy yet. JSON `etag` fields use the bare hash; HTTP `ETag` headers use the
RFC-required quoted form.

## Error Shape

Predictable agent mistakes should return JSON with an actionable `hint` when a
clear recovery path exists:

```json
{
  "error": "If-Match does not match current ETag",
  "hint": "Refetch the file, merge your intended change with the latest body, then retry with the new ETag."
}
```

An error with a `Retry-After` header has the same number of seconds as `retry_after_seconds`.
An unknown endpoint returns `404` with a hint that names the endpoints, and a path that is
not in the vault `404` with a hint that says how to look for it.

Helpful hints are expected for authentication failures, invalid paths, invalid
regexp or ripgrep parameters, missing or stale `If-Match`, unsupported folder
operations, and temporary remote sync failures.

## Conflict Guarantees

A write goes over the connection that also delivers the changes of other devices:

1. The API sends a ping and waits for the pong, so that it has applied everything
   the server sent before.
2. It checks `If-Match` against the version on the server, which can be newer than
   the one in the mirror.
3. It creates missing parent folders and repeats the check.
4. It sends the file. If a change of the same file comes in before the last piece is
   sent, it closes the connection to cancel the upload and repeats the check.
5. It reports success only after the acknowledgement of every piece.

An append adds the text to the newest version, uses the same steps with that version in
place of `If-Match`, and starts again if it is not the newest any more. An edit does the same
with the text replaced.

If the client goes away while the write waits for its turn, for the connection or for the
pong, nothing is sent, except for parent folders that were created already. From the
first message of the upload on, the write runs to its end.

The sync protocol has no compare-and-swap for `push` or delete operations. A change
that the server accepts from another device after it sent the last message that the
API has seen, and before it has the last piece of the upload, is overwritten. That
window is about one round trip, and cannot be closed.

The API notices it, because the server sends all changes in the order in which it stores
them, and that of the API itself before it acknowledges it. So a write is never silently
stored over a version that the API did not know, with two exceptions: if the connection
breaks before the acknowledgement (`502` or `504`), the API cannot know it, and neither can it
if the server does not send its own change back. The replaced version is reported as
`overwrote`, and stays in the version history of the note in Obsidian. An append or edit is
repeated on top of it if possible. Writes through the API itself are sent one by one
and cannot overwrite each other.

## MCP Server

`/mcp` offers the same operations as tools of the Model Context Protocol. `doc/mcp.md` lists
them. It is a second front of the same functions, not of the REST API:

- Path rules, preconditions, edits, keys and search parameters, and
  the errors with their hints belong to the functions that both fronts call. A test compares
  both for each operation. The handlers only read requests and write replies.
- An error has the same words in both, except where these name parts of an HTTP request. For
  that case, it has a second message or hint, next to the first one in the code. The text of a
  tool never tells an agent to send an HTTP request.
- The transport is Streamable HTTP without sessions, with JSON replies, so `GET` and `DELETE`
  return `405`. There are no notifications, resources, prompts or requests to the client.
- The token is checked first, as for `/api`. Before that, a request with an `Origin` header
  whose host is not `localhost` or a loopback address gets `403`. The SDK refuses requests to
  a loopback address with any other name in `Host`.
- Results only have text, and images from `read_note`: no `structuredContent`, and no `outputSchema` in
  the list of tools. Clients differ in which of the two they show to the agent, so with both, a part of them
  would miss what is only in one. Versions, URLs and commands are on lines of their own, after a label.
- A refused call is a result with `isError`. Its text has the error, the hint, and the
  additional fields of the REST reply, such as `retry_after_seconds`. Protocol errors are only
  for calls of unknown tools and malformed messages.
- When the reply would be `502` or `504`, the text begins with `OUTCOME UNKNOWN`, and says for
  each tool how to find out.
- While the state is not `live`, every result has one line with the state and the age of the
  mirror. The results of changes, also refused ones, have the notice of rejected changes.
  Calls that do not fit the schema of the tool are answered by the SDK, without either line.
- With `--read-only`, changing tools are not registered, so a call is a protocol error. With
  `--write-path`, their descriptions name the folders. The sync engine checks every write again.
- `rename_note` has no `resume`. The engine remembers an interrupted rename for a day, so the same
  call completes it. After that, the hint says to delete the source if both have the same version.
- Text with half of a surrogate pair, or that is not UTF-8, is refused, because decoding would
  replace it. That is looked for in the JSON itself, so a genuine U+FFFD is allowed.
- No tool leaves a note without text: a change is refused if the result would be empty or have
  nothing but whitespace. REST only looks at files of zero bytes, and has `?empty=true`. An edit
  or append is also not made again on top of a version of another device if that would be the
  result; then the reply has `overwrote`. A rename does not look at the text.
- No tool, error or instruction says where files are on the disk, and none mentions the mirror
  folder: agents with these tools have no reason to go there. Paths of the API in the texts of
  errors are replaced. The REST API still has them, for operators and scripts.
- `read_note` returns a PNG, JPEG, GIF or WebP file of up to 2 MiB as image content, recognized
  by its first bytes. For a larger one, and any other file that is not UTF-8, it returns the type
  and size, and names `get_download_url`.
- `read_note` decides from the size in the index and the extension whether it returns content at
  all. If not, the file is not opened, and the version is the one in the index. Otherwise the
  whole file is read once, at most 8 MiB, because its hash has to be that of the version. A larger
  note is never returned in part: the result has its size and version, says that it is too large, and names `get_download_url`.
- Results are smaller than those of REST, because they fill the context of an agent: 200 paths,
  48 KiB of matches, 2000 lines or 64 KiB of a note. Each says when it is not complete.
- The list of tools and the instructions together have at most 7424 bytes. A test checks that.

### Transfers

`get_download_url` and `get_upload_url` return a `curl` command with a URL
`/transfer/<token>/<name>`, for files that are not text.

- The route is the only one without the bearer token. A test walks the table of routes. The token
  has at least 128 random bits. Only its hash is kept, in memory, and compared in constant time. It
  lives 10 minutes. Of at most 100 URLs, expired and used ones make place, oldest first; if there
  is not enough, no URL of the call is issued.
- The token is in no log, error or status: the request log only has `/transfer`, and `(unknown)`
  for a path that is no endpoint. A second line has the path in the vault and the outcome.
- `to` and `local_file` name files on the side of the agent. They only go into the command, quoted for
  `sh`, except that a leading `~/` is the home folder. The server neither opens nor checks them, but refuses
  a line break or NUL, because the command has to be one line.
- The base of a URL is the local address of the connection that the MCP request came in on. The port
  in `Host` has to be the same, and so does an IP address in it, except that all loopback
  addresses are equal. Otherwise there is no URL. A name cannot be checked, so it is not used.
- A download of one file is for one version: `409` if it has changed or is gone. The copy in the
  mirror is hashed before the first byte, and again while it is sent. The last piece is held back
  until the hash is right, else the connection is broken off. `Range` gets `416`, because a part cannot be compared.
- Several files are a tar archive, in the versions of the moment. All are looked up before the
  first byte (`409` or `503`). If one is wrong later, the archive ends within a file, because GNU tar takes one
  that ends between two files for complete. The command does not use a pipe, whose status
  is that of `tar`: some versions accept an empty archive.
- An archive is refused with the names of one pair if two paths, or a file and a folder of another
  file, are equal after Unicode normalization and case folding. `separate` gives them different local names.
- A file that the index has without a copy in the mirror gets `503`, from the tool and from the URL.
  The error names up to ten of these files, and `retry_after_seconds` is when the last of them is tried again.
- An upload is a `PUT` that goes through the same function as `PUT /api/notes`. The write
  limit is checked when the URL is issued, before the body is read, and by the engine. After `200`, `502` and `504`
  the URL is used up, and says so with `410`. `502` and `504` have the version of what was sent in
  `uploaded_version`.
- Unknown URLs get `404`, expired ones `410`, wrong methods `405`. All errors have the words of
  the MCP tools, because the agent has those.
- Two transfers run at a time, from the first byte of the body until the file is stored. A connection on which nothing moves for 30 seconds is
  closed.

## Out Of Scope

- Renaming folders, and updating links after a rename.
- Folder creation as a standalone API.
- Deletion of folders that are not empty.
- Agent-facing websocket or SSE update stream.
- Unauthenticated localhost access.
