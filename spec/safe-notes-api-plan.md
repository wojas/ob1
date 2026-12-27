# Safe Notes REST API Plan

## Summary
Add a long-running `ob1 api --listen HOST:PORT` command for authenticated vault access. It keeps `.ob1/api-cache/` continuously synchronized from remote updates, exposes REST operations over loopback by default, and requires ETag preconditions for existing-file modification and deletion.

## Key Changes
- Add `ob1 api --listen 127.0.0.1:PORT`; no default port. Reject missing port and non-loopback hosts unless `--allow-non-loopback` is explicitly set.
- Reject `ob1 --dry-run api` before generating auth, starting the server, creating `.ob1/api-cache/`, or writing any state.
- Generate `.ob1/api-auth.json` once if missing, mode `0600`, with a random bearer token; reuse it on later starts.
- Require `Authorization: Bearer <token>` for every `/api` route, including `GET /api`.
- Add README and command help documenting auth, ETag requirements, cache behavior, path constraints, DELETE behavior, and Markdown-only ripgrep.

## API Behavior
- `GET /api` returns `text/markdown` agent instructions with concrete examples.
- `GET /api/notes/{path}` returns raw file bytes for files and includes `ETag: "<sha256>"`; for folders, it returns a direct-child JSON listing.
- `GET /api/notes` lists the vault root.
- `GET /api/list?regexp=...` returns a recursive JSON listing of vault files and folders matched against full vault paths; without `regexp`, it returns everything.
- `PUT /api/notes/{path}` writes raw request bytes. New files require no `If-Match`; existing files require exact `If-Match: "<previous-etag>"`, with `428` when missing and `412` on mismatch.
- Successful `PUT` returns the new `ETag` header and a small JSON status body.
- `DELETE /api/notes/{path}` deletes a file only with exact `If-Match`; missing precondition returns `428`, mismatch returns `412`, folders are rejected, and no rename endpoint is added.
- JSON list entries use: `path`, `name`, `type` as `file` or `folder`, `size`, `mtime`, and `etag` for files.

## Cache And Safety
- Maintain `.ob1/api-cache/` as the API server’s materialized remote cache, updated at startup and continuously as remote websocket updates are detected.
- Store only vault content under `.ob1/api-cache/files/`; keep metadata/index state separately under `.ob1/api-cache/index.json`.
- Use `os.OpenRoot`/`os.Root` for all cache filesystem operations, combined with strict slash-path validation rejecting absolute paths, empty file targets, `.`, `..`, backslashes, NULs, and path escape attempts.
- Use atomic temp-file-then-rename writes inside the `os.Root` cache for fetched and updated files.
- Implement `/api/ripgrep?q=...` against `.ob1/api-cache/files/`, constrained to `.md` files only.
- Expose only safe ripgrep params: `ignore_case`, `fixed`, `word`, `context` with a small max, and `max_count` with a bounded max.
- Invoke ripgrep with `exec.CommandContext` and explicit argument slices, never a shell; pass `--` before query data and never accept arbitrary flags.
- Record in `spec/open-questions.md` that the remote sync protocol does not document server-side compare-and-swap writes, so API ETag checks are enforced using the freshest known websocket snapshot immediately before push/delete.

## Test Plan
- Add API integration tests for auth, `GET /api`, file GET with ETag, folder listing, recursive regexp listing, new-file PUT returning ETag, existing PUT requiring `If-Match`, ETag mismatch, successful conditional PUT, DELETE requiring `If-Match`, and folder DELETE rejection.
- Add cache tests proving startup materializes remote files, remote updates refresh `.ob1/api-cache/`, and ripgrep does not need to trigger cache population.
- Add ripgrep tests proving only `.md` files are searched and unsafe flag/injection inputs are treated as data or rejected.
- Add path-safety tests for encoded traversal, slash normalization, symlink/path escape attempts where practical, and `os.Root`-backed cache access.
- Add command tests for required `--listen`, loopback-only default binding, non-loopback rejection, auth-file permissions, token reuse, and `--dry-run api` writing no state.
- Run `go test ./...`.
