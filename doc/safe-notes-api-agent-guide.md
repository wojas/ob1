# Safe Notes API Agent Guide

This guide is for AI agents and automation using `ob1 api`.

The operator starts the API from the vault root, usually as a service (see
`running-as-a-service.md`):

```sh
ob1 api --listen 127.0.0.1:27123
```

Receive the bearer token from the user, process supervisor, or a purpose-built
environment variable, then send it on every `/api` request:

```http
Authorization: Bearer <token>
```

Never read, write, delete, rename, or otherwise inspect files under `.ob1/`.
That directory is private ob1 state. Use only the HTTP API described here for
vault content, with one exception: see "Reading The Mirror Folder".

## Is The Copy Up To Date?

Reads, listings and searches come from a local copy of the vault, the mirror. Every
reply says how current that is:

```http
X-Ob1-Sync-State: live
X-Ob1-Last-Sync: 2026-12-26T10:00:00Z
```

| State | What it means for you |
|---|---|
| `live` | Up to date. |
| `syncing` | The API is catching up. A recent change can be missing. Check again in a few seconds. |
| `offline` | No connection for a short time. Reading works. A write returns `503`. |
| `stale` | No sync for some minutes or longer. Reading works, but the notes can be old: say so to the user when it matters, with the time in `X-Ob1-Last-Sync`. |
| `auth_rejected` | The account token of the API is not valid any more. Tell the operator to run `ob1 login` and to restart `ob1 api`. Do not keep trying to write. |

`GET /api/status` has the same word in `state` and the details, such as
`sync.last_error`, `mirror.pending` (files still being downloaded) and
`mirror.unavailable` (files that cannot be downloaded). You do not have to call it before
each request; the headers are enough.

## Reading The Mirror Folder

If `mirror.readable` in `GET /api/status` is `true`, the operator has put the mirror in a
folder that you may read, at `mirror.path`. You can use `rg`, `cat` and the like there.
If it is `false`, do not touch that path.

- Never create, change, move or delete anything in that folder, and do not change file
  modes. An edit there does not reach the vault. It is moved away, the old version is
  put back, and the operator gets to see it. If you did it by mistake, make the change
  again with a `PUT`.
- To change a note, `GET` it through the API first. You need the ETag, and the folder can
  be some minutes behind in noticing a wrong edit by somebody else.
- Files listed in `mirror.collisions` are not in the folder. Read them through the API.

## Allowed Operations

- `GET /api` returns the live API instructions.
- `GET /api/status` returns the state of the synchronization as JSON.
- `GET /api/notes/<path>` reads a file, or lists direct children when `<path>`
  is a folder.
- `GET /api/notes` lists the vault root.
- `GET /api/list` lists every known file and folder.
- `GET /api/list?regexp=<go-regexp>` filters the full listing by vault path.
- `PUT /api/notes/<path>` creates or updates one file with the raw request body.
- `DELETE /api/notes/<path>` deletes one file.
- `GET /api/ripgrep?q=<text>` searches the server-maintained synchronized
  Markdown mirror.

The API intentionally does not support rename, move, standalone folder creation,
folder deletion, arbitrary shell commands, direct `.ob1/` state access, or
arbitrary ripgrep flags.

## Paths

Use vault-relative slash paths such as `notes/todo.md`.

Do not send:

- absolute paths
- `.` or `..` segments
- empty path segments such as `notes//todo.md`
- backslashes
- NUL bytes
- a `.ob1` segment anywhere, in any letter case

Letter case matters: `Note.md` and `note.md` are two files. The Unicode form of
accented letters does not: a path finds the existing file in either form. New
files get composed (NFC) names. The reply to a `PUT` has the actual `path`.

Other dot folders such as `.obsidian/` can be read and written. Changes there
affect the Obsidian apps, so make them only when asked.

If a path is rejected, call `GET /api/list` to discover the current vault paths
and retry with a normalized vault-relative path.

## ETags And Conflict Recovery

File reads return:

```http
ETag: "<sha256>"
X-Ob1-ETag: <sha256>
```

HTTP `ETag` is quoted. `X-Ob1-ETag` and JSON `etag` fields are bare hashes.
`If-Match` accepts either form.

For existing-file updates:

1. `GET /api/notes/<path>`.
2. Keep the returned ETag.
3. Send `PUT /api/notes/<path>` with the raw new body and `If-Match`.
4. If the API returns `412`, refetch the file, merge your intended change with
   the current body, and retry with the new ETag.
5. If that refetch returns `404`, the note was deleted or renamed. Look for its
   new path with `GET /api/list`. Send the `PUT` without `If-Match` only if you
   really mean to create a note at the old path.

For new files, send `PUT` without `If-Match`. Add `If-None-Match: *` to be sure
that you create the file: if it exists by then, the API returns `412`. No other
`If-None-Match` value is accepted.

For deletes:

1. `GET /api/notes/<path>`.
2. Confirm the current body is the file you intend to delete.
3. Send `DELETE /api/notes/<path>` with `If-Match`.
4. If the API returns `412`, refetch and only retry if deleting the current
   version is still correct.

Missing `If-Match` on existing-file `PUT` or any `DELETE` returns `428`.

## Error Responses

Errors are JSON:

```json
{
  "error": "If-Match does not match current ETag",
  "hint": "Refetch the file, merge your intended change with the latest body, then retry with the new ETag."
}
```

Use `hint` as the next action when it is present. Predictable errors are meant
to be recoverable:

- `400`: fix the path, regexp, ripgrep parameter, or request body.
- `401`: get the API bearer token from the user or process supervisor and send
  it in `Authorization`.
- `404`: call `GET /api/list` to verify the path.
- `409`: the operation targets a folder or folder/file conflict; choose a file
  path or another operation.
- `412`: refetch, merge or reconfirm, then retry with the new ETag. The hint
  says so when the file no longer exists, or exists although you sent
  `If-None-Match: *`.
- `428`: add `If-Match` from a prior `GET`.
- `413`: the file is larger than the sync server accepts. Nothing was sent.
- `503` on a `GET`: the API has no intact copy of the file yet. Wait for the
  seconds in `Retry-After` and retry. Do not write the file before a `GET`
  succeeds. If the error says that the download failed, tell the operator. "initial
  sync in progress" means that the API does not know the vault yet. Nothing follows from
  that about what exists; `GET /api/status` shows the progress.
- `503` on a `PUT` or `DELETE`: nothing was changed, because the API is not
  connected to the sync server or still catching up. Wait for the seconds in
  `Retry-After` and send the same request again.
- `502` or `504` on a `PUT` or `DELETE`: the connection broke during the write,
  which may or may not be stored. Do not repeat it blindly. Wait about ten
  seconds, `GET` the file, and compare: if your change is there, you are done. If
  not, retry with the ETag of that `GET`.
- `500`: the sync server refused the write, or something unexpected failed. Refetch
  the file before you try again.

A `PUT` can also succeed with `"mirror": "pending"` in the reply. The file is
stored in the vault, but `GET` and search show it only after the API has repaired
its local copy. Do not send it again.

## Search

Use:

```http
GET /api/ripgrep?q=needle
```

Allowed query parameters:

- `ignore_case=true`
- `fixed=true`
- `word=true`
- `context=N`, where `N` is 0 through 5
- `max_count=N`, where `N` is 1 through 1000

Do not put ripgrep flags in `q`. The API passes `q` as search data after `--`
and searches the synchronized Markdown mirror only. The mirror is intended to be
a complete, up-to-date copy of the vault's Markdown files while the API server
is healthy.

Search does not cover:

- files that could not be downloaded yet; `GET /api/list` shows them without
  `etag`
- a file whose name differs from that of another file only in letter case or
  Unicode form, if the filesystem of the API server cannot keep both; it can be
  read and written as usual

## Long-Running Sync

The API keeps a complete local mirror of the vault. Changes by other devices
arrive over one connection to the sync server. When that connection breaks, the
API reconnects by itself, at first after 2 seconds and then less and less often,
and catches up with what it missed.

Reads and searches use the mirror and never wait for the network. While a newer
version of a file is being downloaded, `GET` and `GET /api/list` show the previous
one with its own ETag, and a write with that ETag returns `412`.

Before a write, the API asks the sync server for everything that happened before,
and only then checks your ETag. The sync protocol has no conditional upload, so a
change that another device makes at the very moment of your write can still be
overwritten. After writing to a note that somebody is editing, `GET` it again and
check the result.

On startup, the API checks every mirrored file against its hash, downloads the
ones that do not match again, and reconciles its stored sync version and file listing against
the remote vault so upstream deletes are removed from the local mirror.

The API writes private operator diagnostics under `.ob1/api-cache/logs/`. Agents
must not read or modify those logs directly; ask the user or operator for any
diagnostic excerpts needed to troubleshoot API behavior.
