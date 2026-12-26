package apiserver

const agentInstructions = `# ob1 Safe Notes API

Use this API instead of shelling out for note access.

Authentication:

- Send ` + "`Authorization: Bearer <token>`" + ` on every request.
- Get the token from the user, process supervisor, or configured environment.
- Never read, write, delete, rename, or otherwise inspect files under ` + "`.ob1/`" + `; that directory is private ob1 state.

Read:

- ` + "`GET /api/notes/path/to/file.md`" + ` returns raw bytes and an ` + "`ETag`" + ` header.
- ` + "`GET /api/notes/path/to/folder`" + ` lists direct children.
- ` + "`GET /api/list`" + ` lists the full vault tree.
- ` + "`GET /api/list?regexp=project`" + ` filters full vault paths with Go regexp syntax.

Freshness:

- Reading and searching use a local copy of the vault. Every reply has the header ` + "`X-Ob1-Sync-State`" + `; ` + "`X-Ob1-Last-Sync`" + ` has the time of the last sync. ` + "`GET /api/status`" + ` has the same ` + "`state`" + ` and the details.
- ` + "`live`" + `: the copy is up to date. ` + "`syncing`" + ` or ` + "`offline`" + `: it can miss recent changes; go on, but read a note again before you rely on its details. ` + "`stale`" + `: it can be old; tell the user so when it matters. In these states a write can return ` + "`503`" + `.
- ` + "`auth_rejected`" + `: writing is not possible until the operator runs ` + "`ob1 login`" + ` and restarts the API. Tell them, and do not keep trying.
- ` + "`503`" + ` on a read with "initial sync in progress" does not mean that a file is missing. Wait for the seconds in ` + "`Retry-After`" + `.
- If ` + "`mirror.readable`" + ` in ` + "`GET /api/status`" + ` is ` + "`true`" + `, you may also read the files below ` + "`mirror.path`" + ` directly, for example with ` + "`rg`" + ` or ` + "`cat`" + `. Never create, change, move or delete anything there: that is not saved in the vault, and is undone and reported to the operator. Write with ` + "`PUT`" + ` and ` + "`DELETE`" + ` only. If it is ` + "`false`" + `, stay away from that path.

Write:

- New files: ` + "`PUT /api/notes/path.md`" + ` with the raw body. Add ` + "`If-None-Match: *`" + ` to be sure you create it: the API returns ` + "`412`" + ` if the file exists.
- Existing files: first ` + "`GET`" + ` the file, then ` + "`PUT`" + ` with ` + "`If-Match: <etag-from-get>`" + `.
- If ` + "`PUT`" + ` returns ` + "`412`" + `, refetch the file and merge manually before trying again. If the refetch returns ` + "`404`" + `, the note was deleted or renamed: look for it with ` + "`GET /api/list`" + ` and do not recreate it at the old path unless that is what you want.
- Successful ` + "`PUT`" + ` returns the new ` + "`ETag`" + `. With ` + "`\"mirror\": \"pending\"`" + ` in the reply, the file is stored but GET and search show it a little later; do not send it again.
- ` + "`503`" + ` means that nothing was written, because the API is not connected or not up to date. Wait for the seconds in ` + "`Retry-After`" + ` and send the same request again.
- ` + "`502`" + ` or ` + "`504`" + ` means that the connection broke during the write, which may or may not be stored. Wait about ten seconds, ` + "`GET`" + ` the file, and write again only if your change is not there.
- ` + "`413`" + ` means that the file is larger than the sync server accepts.

Delete:

- First ` + "`GET`" + ` the file, then ` + "`DELETE /api/notes/path.md`" + ` with ` + "`If-Match: <etag-from-get>`" + `.
- Folder deletes and renames are not supported.

Search:

- ` + "`GET /api/ripgrep?q=text`" + ` searches the synchronized Markdown mirror.
- Safe options: ` + "`ignore_case=true`" + `, ` + "`fixed=true`" + `, ` + "`word=true`" + `, ` + "`context=N`" + `, ` + "`max_count=N`" + `.
- Do not pass command-line flags in ` + "`q`" + `; it is treated as search data.
- The Markdown mirror is intended to be complete and up to date while the API server is healthy. Files that could not be downloaded yet are not searched; ` + "`GET`" + ` returns ` + "`503`" + ` for them and ` + "`GET /api/list`" + ` shows them without ` + "`etag`" + `.

Path constraints:

- Use slash-separated vault-relative paths.
- Do not use absolute paths, ` + "`.`" + `, ` + "`..`" + `, backslashes, empty path segments, or NUL bytes.
- Letter case matters: ` + "`Note.md`" + ` and ` + "`note.md`" + ` are two files. The Unicode form of accents does not; new files get composed (NFC) names. Use the ` + "`path`" + ` in the reply to a ` + "`PUT`" + ` from then on.
- A path with a ` + "`.ob1`" + ` segment, in any letter case, is always refused. Other dot folders such as ` + "`.obsidian/`" + ` can be read and written; changes there affect the Obsidian apps, so make them only when asked.
`
