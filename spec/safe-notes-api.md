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

- File bodies live under `.ob1/api-cache/files/`.
- API metadata/index state lives outside `files/` under `.ob1/api-cache/`.
- Private operator diagnostics live under `.ob1/api-cache/logs/` as JSON lines.
  They should include paths, counts, sync decisions, and errors, but never
  bearer tokens or file bodies.
- `.ob1/api-cache/index.json` stores the last synced remote version and listing.
  Startup must load it, verify every referenced local file against its hash in
  the index, prune untracked partial cache files, and perform a full remote
  reconciliation so files deleted upstream are deleted locally. A file that is
  missing or does not match its hash is downloaded again.
- An empty or corrupt `index.json` is renamed to
  `index.json.corrupt-<timestamp>` and the whole vault is downloaded again.
- A downloaded body is stored only if its size and hash match what the server
  announced. An error reply never becomes a file.
- The cache is populated at startup and refreshed while the server is running.
- Remote update detection is driven by the sync websocket, with implementation
  allowed to use a conservative resync fallback to recover from missed updates.
- Watch reconnects and failed fallback polls must use bounded backoff so a
  long-running API process can survive network hiccups without repeatedly
  pounding the remote server.
- Normal `GET`, list, and ripgrep requests read from this synchronized mirror
  and do not wait for a new remote fetch.
- `PUT` and `DELETE` refresh metadata before checking ETags and sending remote
  mutations.

All cache filesystem access must be rooted. The implementation should use
`os.OpenRoot` / `os.Root` for `.ob1/api-cache/files/` operations where possible,
plus explicit vault-path validation.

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
without a body or ETag.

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
- Successful writes return the new `ETag` and a small JSON response.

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

`type` is `file` or `folder`. Folders omit `etag`. JSON `etag` fields use the
bare hash; HTTP `ETag` headers use the RFC-required quoted form.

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

The local API enforces ETag checks immediately before remote mutation using the
freshest metadata it can obtain.

The current Obsidian sync protocol documentation does not describe a server-side
compare-and-swap precondition for `push` or delete operations. That means the
API prevents stale agent mistakes and local concurrent API writes, but a remote
client racing after the final metadata refresh may still win or lose according
to the underlying sync server behavior.

## Out Of Scope

- Rename/move endpoints.
- Folder creation as a standalone API.
- Folder deletion.
- Agent-facing websocket or SSE update stream.
- Unauthenticated localhost access.
