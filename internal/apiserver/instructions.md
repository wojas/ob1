# ob1 Safe Notes API: guide for agents

This API reads, searches and changes the notes of an Obsidian vault. It keeps a local
copy of the vault, the mirror, in sync with Obsidian Sync, and refuses to overwrite a
version that you have not seen. The notes are real and valuable. Read this text before
the first request of a session; `GET /api` returns it.

- Send `Authorization: Bearer <token>` with every request. Get the token from the operator
  or the environment.
- Never read or touch anything in a `.ob1/` directory. It holds credentials and state.
- Errors are JSON with `error` and `hint`. The hint is your next step. With `503` there is
  also `retry_after_seconds`.

```sh
api() { curl -sS -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" "$@"; }
base=http://127.0.0.1:27123   # from the operator
```

## Requests

| Request | Effect |
|---|---|
| `GET /api/notes/<path>` | The bytes of a file, or the direct children of a folder as JSON. `GET /api/notes` lists the root. |
| `GET /api/list?regexp=<re>` | Every file and folder, or those whose path matches a Go regexp. `ignore_case=true` ignores letter case, `path=<folder>` lists only what is inside that folder. |
| `GET /api/ripgrep?q=<re>` | Search in the text, see below. |
| `PUT /api/notes/<path>` | Create or replace a file with the request body. |
| `POST /api/append/<path>` | Add text at the end of a file. |
| `POST /api/edit/<path>` | Replace a piece of text in a file: `{"old": "...", "new": "..."}`. |
| `POST /api/rename` | Rename or move a file. |
| `DELETE /api/notes/<path>` | Delete a file, or an empty folder. |
| `GET /api/status` | Details of the synchronization. |

Not possible: creating or renaming folders (a file creates its folders), paths
with `.ob1`, ripgrep flags, and shell commands. Do not work around that.

## Paths

- Relative to the vault, with slashes, percent-encoded in URLs: `projects/My%20note.md`.
  No leading slash in JSON, no `.`, `..` or empty segments, no backslashes.
- Letter case matters. Use paths exactly as listings, search results and the header
  `X-Ob1-Path` of a `GET` show them. That header is percent-encoded, so it can be put into
  a URL as it is.
- A write returns `409` if only a file exists whose name differs in letter case or in the
  Unicode form of an accent. The hint has its path.
- Dot folders such as `.obsidian/` can be read and written. That affects the apps, so
  change them only when asked.

## Is the copy current?

Every reply has `X-Ob1-Sync-State`, and `X-Ob1-Last-Sync` with the time of the last sync.
`GET /api/status` has the reason, but you need not call it before each request.

| State | Meaning |
|---|---|
| `live` | Up to date. |
| `syncing`, `offline` | A recent change can be missing. Reading works. Writing can return `503`. |
| `stale` | No sync for minutes or longer. Reading works; tell the user when age matters. No writing. |
| `mirror_error` | The copy cannot be updated, for example because the disk is full or not mounted. Reading returns old texts. Tell the operator, and do not write until it is solved. |
| `auth_rejected` | Tell the operator to run `ob1 login` and restart the API. Do not keep trying to write. |

If `mirror.readable` in `GET /api/status` is `true`, you may also read the files in the
folder `mirror.path` with `cat`, `rg` and the like. Never create, change, move or delete
anything there: it does not reach the vault, is undone, and is reported to the operator.
Files in `mirror.collisions` are missing there. If it is `false`, stay out of that path.

## Changing a note

A `GET` returns the header `ETag`, which stands for exactly that text. `If-Match` accepts
it with or without quotes, and also the `etag` of listings and replies.

```sh
api -D headers -o note.md "$base/api/notes/projects/plan.md"      # read, keep the ETag
api -X PUT -H "If-Match: $etag" --data-binary @note.md "$base/api/notes/projects/plan.md"
api -X PUT -H "If-None-Match: *" --data-binary @new.md "$base/api/notes/projects/new.md"
api -X DELETE -H "If-Match: $etag" "$base/api/notes/projects/old.md"
```

- An existing file needs `If-Match` with the ETag of the text that your change is based
  on. Never take a new ETag without reading the new text.
- `If-None-Match: *` creates a file, and returns `412` if it exists.
- An empty body is refused with `400` for a file that is not empty. `?empty=true` empties it.
- The reply to a `PUT` has the new `ETag` for your next change.
- Another device can still change a note in the same moment as you. After writing to a
  note that somebody is editing, `GET` it again and check.

## Append

For logs, daily notes and lists. No `GET` and no ETag needed.

```sh
api -X POST -H "Idempotency-Key: $(uuidgen)" --data-binary $'- 14:05 called Ann\n' "$base/api/append/daily/2026-12-27.md"
```

- Your text starts on a new line. `?newline=none` adds it right after the last character.
- The file is created if it does not exist. `?must_exist=true` prevents that.
- With an `Idempotency-Key`, you can repeat the same request after a failure, and the text
  appears once. Use a new key for each text. Keys are forgotten when the API restarts.
  A `409` can mean that the note was changed, deleted or renamed in the meantime: look for
  your text first, as the hint says.
- Text files only.

## Rename

```sh
api -X POST -H "If-Match: $etag" -d '{"from": "inbox/idea.md", "to": "projects/idea.md"}' "$base/api/rename"
```

- `$etag` is that of the source. The target must not exist. Files only; for a folder, rename
  its files one by one.
- Links such as `[[idea]]` or `[x](inbox/idea.md)` in other notes are not changed. Search for
  them and fix them if the name or a linked path changes.
- Obsidian Sync records the rename, but keeps the earlier versions under the old name. So
  rename only when asked. Do not copy and delete instead: then nothing links the new note to
  its earlier versions.
- If it fails halfway, `paths` in the error says which of the two exist. Nothing is lost.
  Send the same request again with `"resume": true` in the JSON to complete it. That deletes
  the source if the target has the same text, so never send it for any other reason.

## Search

```sh
search() { api -G "$base/api/ripgrep" "$@"; }
search --data-urlencode 'q=budget 202[67]' -d ignore_case=true -d context=2
search --data-urlencode 'q=TODO (urgent)' -d fixed=true --data-urlencode 'path=projects'
search -d q=invoice -d files_only=true --data-urlencode 'glob=!archive/**'
# Front matter with "status: done", wherever it is between the two --- lines:
search -d multiline=true -d files_only=true --data-urlencode 'q=\A---\n([^-\n].*\n|-[^-\n].*\n)*status: *done'
```

| Parameter | Meaning |
|---|---|
| `q` | Rust regular expression, no look-around. Required. |
| `path` | Search in this folder or file only. |
| `glob` | Only matching files, or without them if it starts with `!`. Repeatable. `projects/**`, `*.canvas`. |
| `files_only=true` | Only the paths. |
| `all=true` | All text files instead of only Markdown. |
| `hidden=true` | Also dot folders such as `.obsidian/`. |
| `ignore_case`, `fixed`, `word`, `multiline` | `=true`: ignore letter case, literal text, whole words, matches across lines. |
| `context=0..5` | Lines around each match, marked with `context: true`. |
| `limit=1..1000` | Matches in all files together, 100 by default. |
| `max_count=1..1000` | Matching lines from each file. `truncated` does not tell if this left some out. |

Always look at `truncated` and `warnings`: with `truncated: true` there is more than you
see, so narrow the search, and `warnings` names files that were not searched. A `503` says
nothing about matches: wait for `Retry-After` and search again.

## When something fails

| Status | What to do |
|---|---|
| `400` | Fix the request as the hint says. |
| `401` | The token is missing or wrong. Ask the operator. |
| `404` | Look for the path with `GET /api/list`. |
| `409` | The path is a folder, exists, or is spelled differently; or a rename or append needs a look at the file. Follow the hint. |
| `412` | The note has changed. `GET` it, merge your change into the new text, and retry with the new ETag. For a delete or rename, check that you still want it. If the `GET` returns `404`, the note was deleted or renamed: look for it, and do not create it again at the old path unless you mean to. |
| `413` | More than 64 MiB, or too large for the sync server. Nothing was sent. |
| `428` | Add `If-Match` from a `GET`. |
| `503` on a read | The file is not downloaded yet, or "initial sync in progress". It does not mean that the file is missing. Wait for `Retry-After`, and do not write the file before a `GET` succeeds. |
| `503` on a write | Nothing was changed. Wait for `Retry-After` and send the same request again. |
| `502`, `504` | The write may or may not be stored. Wait ten seconds. Append with a key: send the same request again. Rename: the same, with `"resume": true`. Everything else: `GET` the file, and write again only if your change is not there. |
| `500` | The sync server refused the change, or something is wrong. Read the file before you try again, and tell the operator if it repeats. |

`"mirror": "pending"` in the reply to a write means that it is stored, but that reads show
it a little later. Do not send it again.
