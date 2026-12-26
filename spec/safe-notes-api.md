# Safe Notes REST API

This document specifies the local REST API exposed by `ob1 api`.

## Command

`ob1 api --listen HOST:PORT` starts a long-running local HTTP server for agent
access to the configured vault.

- `--listen` is required and must include an explicit host and port.
- By default, the host must be loopback: `127.0.0.1`, `::1`, or `localhost`.
- Non-loopback binds require an explicit `--allow-non-loopback` flag.
- `--dry-run` is rejected before auth files, caches, remote state, or other
  state can be written.

## Authentication

Every `/api` request requires:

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

- File bodies live under `.ob1/api-cache/files/`, under their vault paths.
- `.ob1/api-cache/collisions/` holds files whose name is taken, see "Colliding
  names". The names there are hashes of the vault paths.
- API metadata/index state lives outside `files/` under `.ob1/api-cache/`.
- Private operator diagnostics live under `.ob1/api-cache/logs/` as JSON lines.
  They should include paths, counts, sync decisions, and errors, but never
  bearer tokens or file bodies.
- `.ob1/api-cache/index.json` stores the sync cursor and, per path, the remote
  version and the version in the mirror. It is written at most every 5 seconds,
  also during the first sync, and when the API stops.
  Startup must load it, verify every referenced local file against its hash in
  the index, prune untracked partial cache files, and perform a full remote
  reconciliation so files deleted upstream are deleted locally. A file that is
  missing or does not match its hash is downloaded again. After a crash this and
  the replay of changes since the saved cursor cover what the index misses.
- An index of an earlier version (`schema_version` 1) is read as a mirror in which
  every file has the listed version.
- An empty or corrupt `index.json` is renamed to
  `index.json.corrupt-<timestamp>` and the whole vault is downloaded again.
- A downloaded body is stored only if its size and hash match what the server
  announced. An error reply never becomes a file.
- Normal `GET`, list, and ripgrep requests read from this synchronized mirror
  and do not wait for a new remote fetch.
- A mirrored file that something else changed or removed is detected by its hash
  when it is read, and downloaded again. It is never uploaded.

All cache filesystem access must be rooted. The implementation should use
`os.OpenRoot` / `os.Root` for `.ob1/api-cache/files/` operations where possible,
plus explicit vault-path validation.

## Synchronization

`internal/syncengine` uses one long-lived websocket for everything: live changes,
downloads, uploads and deletes.

- One goroutine reads the connection. Pushes, `ready` and `pong` are events; any
  other text frame answers the request in progress, and binary frames belong to
  the download in progress. Requests are sent one at a time.
- Every network operation has a deadline: 60 seconds for a reply, 20 for a pong,
  2 minutes for each 2 MiB piece. After a missed deadline, or a reply that does
  not fit, the connection is closed and opened again. An idle connection is
  checked with a ping every 20 seconds.
- Changes are applied per path to one state, and only if their `uid` is not older
  than what is known for that path. The mirror follows that state.
- After a disconnect, the API resumes from its cursor. At startup, once a day, and
  when the order of two changes is in doubt, it asks for the full listing instead
  and removes what is not in it. That listing is the newest information there is,
  so it also wins over a version with a higher `uid`.

Connections are limited to spare the server:

- The first reconnect comes after 2 seconds, doubling to 60. A connection that
  lasted 5 minutes resets this.
- If the server refuses the connection, for example because the account token is
  not valid any more, the wait is 60 seconds, doubling to 1 hour.
- At most 12 connections are opened in 10 minutes. The times are kept in
  `.ob1/api-cache/connections.json`, so restarts count too. When the limit is
  reached, the API waits.

Downloads:

- Until a new version is downloaded and verified, the previous one is served with
  its own ETag, in `GET` as well as in listings.
- A file that cannot be downloaded or stored is retried after 1 minute, doubling to
  1 hour, or as soon as it changes again. Nothing else waits for it, the start of
  the API included. A lost connection counts from the second time in a row.
- While the local disk is full, one download at a time finds out if that changed.
- A file that takes the name of a folder, or the reverse, replaces it. Folders
  without files are not created in the mirror.

Colliding names:

- At startup the API finds out whether the filesystem of the mirror ignores letter
  case or the Unicode form of names.
- If several vault paths have the same local name, the first one in byte order
  keeps it. The others are stored in `collisions/`. They can be read and written
  as usual, but ripgrep does not search them. The same goes for the files below a
  path that is a file itself.
- After a rename that only changes the letter case of a folder, that folder can
  keep its old name in the mirror, which then shows in ripgrep results.

The engine has a status (connection, cursor, times of the last sync, counts and
first paths of pending, unavailable and colliding files, connection budget,
refused token) and can report each change of the mirror to an observer. Neither
has an endpoint yet.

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
- escape `.ob1/api-cache/files/` after URL decoding

Remote entries with such a path are left out of the mirror and the listing.

A path is looked up exactly as given, and if that does not exist, in any other
Unicode form with the same NFC form. New files and folders get the NFC form of the
requested name, inside the folder that exists. Letter case is never ignored.

Other dot paths, such as `.obsidian/plugins/x/main.js`, can be read and written:
agents need them to inspect and fix plugins and styles.

Folders may be listed, but this API does not support folder writes, folder
deletes, or renames.

## Endpoints

### `GET /api`

Returns `text/markdown` agent instructions. The instructions must explain auth,
ETags, conflict handling, allowed methods, path constraints, and ripgrep
constraints with examples.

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

Returns a recursive JSON listing of vault files and folders.

- Without `regexp`, returns every known entry.
- With `regexp`, matches against full vault paths using Go regexp syntax.
- Invalid regexps return `400`.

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
- A path that exists as a folder returns `409 Conflict`.
- Successful writes return the new `ETag` and a small JSON response with the `path`
  that was written.
- If the server has stored the file but the local copy could not be written, the
  response also has `"mirror": "pending"`. The API repairs the copy by itself.

The following applies to `PUT` and `DELETE`:

- `503 Service Unavailable` with `Retry-After`: not connected, not up to date yet,
  or another write takes too long. The file was not changed. Missing parent
  folders may have been created.
- `502 Bad Gateway` (connection lost, or an unknown reply) and `504 Gateway Timeout`
  (no reply): the write was sent and may or may not be stored. The mirror shows
  the truth after the reconnect.
- `413 Content Too Large`, `PUT` only: the encrypted file is larger than the
  `perFileMax` of the server, or 199 MiB if it did not send one. Nothing was sent.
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

Deletes a vault file.

- Requires exact `If-Match`.
- `If-Match` accepts either the quoted `ETag` header value or the bare hash.
- Missing `If-Match` returns `428 Precondition Required`.
- Non-matching `If-Match` returns `412 Precondition Failed`.
- Missing files return `404`.
- Folder deletes are rejected.
- Successful deletes return `204 No Content`.

### `GET /api/ripgrep?q=...`

Runs ripgrep against the synchronized mirror under `.ob1/api-cache/files/`,
constrained to Markdown files.

- Only `.md` files are searched.
- `q` is required.
- Arbitrary command-line arguments are never accepted.
- The implementation must invoke `rg` with `exec.CommandContext`, not a shell.
- The implementation must pass `--` before query data.

Allowed query parameters:

- `ignore_case=true`
- `fixed=true`
- `word=true`
- `context=N` with a small bounded maximum
- `max_count=N` with a bounded maximum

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

The sync protocol has no compare-and-swap for `push` or delete operations. A change
that the server accepts from another device after it sent the last message that the
API has seen, and before it has the last piece of the upload, is overwritten. That
window is about one round trip. Writes through the API itself are sent one by one
and cannot overwrite each other.

## Out Of Scope

- Rename/move endpoints.
- Folder creation as a standalone API.
- Folder deletion.
- Agent-facing websocket or SSE update stream.
- Unauthenticated localhost access.
