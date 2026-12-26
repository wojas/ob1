# Open Questions

This file tracks protocol or behavior details that are unclear from available
documentation and observed traffic.

## 2026-03-09

1. `push` rename semantics with `relatedpath` and missing parent folders
- Context: `mv` uses metadata-only `push` with `path` (new path) and `relatedpath` (old path).
- Unclear: If the destination parent folder does not already exist remotely, does the server:
  - auto-create missing parent folders, or
  - reject the rename until folder-create `push` operations are sent first?
- Current client behavior: proactively creates missing destination parent folders before rename.
- Why this matters: impacts interoperability and whether rename is atomic vs multi-step across clients.

2. `push` rename validation fields (`size` and `pieces`) for metadata-only moves
- Context: On a real server, rename via `relatedpath` returned `{"err":"Bad request (size)"}` when `size` was omitted.
- Context (continued): after adding `size`, server returned `{"err":"Bad request (pieces)"}` until `pieces` was also sent.
- Unclear: Are `size` and `pieces` required for all file `push` operations including metadata-only rename across all server versions/regions?
- Current client behavior: includes both `size` and `pieces` for rename pushes.
- Why this matters: required-field differences can cause cross-client rename failures even when paths and hashes are valid.

3. `relatedpath` rename semantics: move vs copy+delete
- Context: A real-server rename request with `path` + `relatedpath` created the new path, but a subsequent pull restored the original name unless the original path was explicitly deleted.
- Unclear: Is `relatedpath` intended to atomically move entries, or to copy metadata/body to a new path while requiring a separate delete of the old path?
- Current client behavior: after rename push, sends an explicit delete push for the source path.
- Why this matters: without explicit source deletion, clients can appear to rename successfully but revert after sync.

## 2026-04-24

1. Server-side compare-and-swap semantics for file writes/deletes
- Context: The local Safe Notes REST API requires ETags for existing-file `PUT`
  and all `DELETE` requests so agents cannot accidentally overwrite stale
  content.
- Unclear: The documented websocket `push` protocol does not expose a
  server-enforced precondition such as "only update/delete if the previous
  plaintext hash is X".
- Current client behavior: the local API refreshes metadata immediately before
  mutation and enforces ETag checks locally before sending `push` or delete
  operations.
- Why this matters: local ETag checks prevent stale agent mistakes and
  concurrent local API writes, but cannot prove atomicity against a remote
  client that changes the same path after the final metadata refresh.

## 2026-12-26

1. Reply to an upload piece
- Context: after each binary piece of a `push` the server sends a JSON reply.
  The official client waits for it but ignores its contents.
- Unclear: what the server sends for an accepted piece, whether the reply to
  the last piece differs from the others, and what a rejected piece looks like.
- Current client behavior: only `{"res":"ok"}` without an error field counts as
  accepted. Any other reply fails the upload, and the error contains the reply.
- Why this matters: if the real server acknowledges in another form, `put` and
  API writes report a failure although the file was stored. The reverse, a
  rejected upload reported as stored, would lose the new text.

2. Replies to a failed `pull`
- Context: the official client treats only a reply with `err` as an error.
- Unclear: the reply when a body is missing, purged or belongs to a superseded
  or deleted revision, and whether `size` always equals the bytes sent.
- Current client behavior: a download fails on `err`, `res:"err"`,
  `status:"err"`, `deleted:true`, a size that differs from the bytes received,
  or a body that does not match the hash in the listing. Nothing is written.
- Why this matters: one file that the server cannot deliver correctly makes
  `pull` and an API sync fail as a whole, and prevents the API from starting.

3. Empty files and files without a hash
- Context: for an empty file the official client sends `size` 0, `pieces` 0 and
  the SHA-256 of the empty string as `hash`.
- Unclear: whether the server or older clients ever deliver a file with an empty
  `hash` field, and whether `size` 0 in a listing always means an empty file.
- Current client behavior: a file with no hash and `size` 0 is treated as an
  empty file and gets the hash of one. A file with no hash and another size is
  accepted if it decrypts to a non-empty body. The API then lists it without
  `etag` and refuses to change or delete it.
- Why this matters: without a hash a download cannot be verified, and an ETag
  check has nothing to compare with.

4. Replay and echo behavior assumed by `internal/testserver`
- Context: the official client matches a push against its own last upload until
  the final reply to that upload, so the server must echo changes to the sender,
  and must send the echo of a file upload before the final reply.
- Unclear: whether that echo always comes, whether a replay after a cursor sends
  only the newest revision of each path, whether it includes every tombstone,
  and whether a superseded `uid` can still be pulled.
- Current test server behavior: echo before the final reply (can be switched
  off), newest revision per path in `uid` order, all tombstones unless `initial`
  is set, and old uids stay downloadable.
- Why this matters: tests that pass against these assumptions prove nothing
  about a server that behaves differently.
