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
- Answer (probe of 2026-12-26): it is a copy. The server stores the new path without asking for
  the body and leaves the old path as it is, until the client deletes it.

## 2026-04-24

1. Server-side compare-and-swap semantics for file writes/deletes
- Context: The local Safe Notes REST API requires ETags for existing-file `PUT`
  and all `DELETE` requests so agents cannot accidentally overwrite stale
  content.
- Unclear: The documented websocket `push` protocol does not expose a
  server-enforced precondition such as "only update/delete if the previous
  plaintext hash is X".
- Current client behavior: the local API sends a `ping` on the connection that
  delivers all changes, waits for the `pong`, checks the ETag against the state
  after that, and uploads on the same connection. It cancels the upload if a change
  of the same path comes in before the last piece is sent.
- Remaining race: a change that the server accepts from another device after the
  `pong`, and that has not reached the API before it sends the last piece, is
  overwritten. That is about one round trip. A delete has no pieces, so the window
  is the time until the server has the request. The API sees this afterwards, because the
  event of the other device comes before the echo of its own change, and reports it. An
  append or edit is made again on top of the replaced version.
- Why this matters: local ETag checks prevent stale agent mistakes and
  concurrent local API writes, but cannot prove atomicity against a remote
  client that changes the same path at the same moment.

## 2026-12-26

1. Reply to an upload piece
- Context: after each binary piece of a `push` the server sends a JSON reply.
  The official client waits for it but ignores its contents.
- Unclear: what the server sends for an accepted piece, whether the reply to
  the last piece differs from the others, and what a rejected piece looks like.
- Current client behavior: only `{"op":"next"}` counts as accepted for a piece that is
  not the last, and only `{"op":"ok"}` for the last. For the metadata, `{"res":"ok"}`
  means done and `{"res":"next"}` that the body is wanted. None of them counts if the
  reply also has `err` or `error`, or `err` as its `status`. Any other reply fails the
  upload, nothing more is sent, and the error contains the reply.
- Why this matters: if the real server acknowledges in another form, `put` and
  API writes report a failure although the file was stored. The reverse, a
  rejected upload reported as stored, would lose the new text.
- Answer (probe of 2026-12-26): `{"res":"next"}` to the metadata, `{"op":"next"}` to each piece
  but the last, `{"op":"ok"}` to the last. An empty file, a folder, a delete and a
  rename get `{"res":"ok"}` to the metadata. Before this run the client accepted only
  `{"res":"ok"}`, so it reported every upload with a body as failed.
- Still open: what a rejected piece looks like, and whether a file whose hash the
  server already has is answered with `{"res":"ok"}` when it is not a rename.

2. Replies to a failed `pull`
- Context: the official client treats only a reply with `err` as an error.
- Unclear: the reply when a body is missing, purged or belongs to a superseded
  or deleted revision, and whether `size` always equals the bytes sent.
- Current client behavior: a download fails on `err`, `res:"err"`,
  `status:"err"`, `deleted:true`, a size that differs from the bytes received,
  or a body that does not match the hash in the listing. Nothing is written.
  The API keeps the connection open after an error reply, also between two pieces,
  and assumes that no more pieces follow.
- Why this matters: one file that the server cannot deliver correctly makes
  `pull` fail as a whole. The API skips the file and tries it again later. If the
  server closes the connection after such an error, or does send the remaining
  pieces, each attempt costs a connection.
- Answer (probe of 2026-12-26): a `uid` that does not exist is answered with
  `{"deleted":true}`, which is not an error reply, and the connection stays usable. A
  superseded `uid` still returns its old body. `size` was equal to the bytes sent.
- Still open: the reply for a body that is missing or purged, and an error between two
  pieces.

3. Empty files and files without a hash
- Context: for an empty file the official client sends `size` 0, `pieces` 0 and
  the SHA-256 of the empty string as `hash`.
- Unclear: whether the server or older clients ever deliver a file with an empty
  `hash` field, and whether `size` 0 in a listing always means an empty file.
- Current client behavior: a file with no hash and `size` 0 is treated as an
  empty file and gets the hash of one. A file with no hash and another size is
  accepted if it decrypts to a non-empty body. The API then uses the hash of that
  body for this `uid`.
- Why this matters: without a hash a download can only be verified by its
  decryption, and until then an ETag check has nothing to compare with.
- Answer (probe of 2026-12-26): the event of an empty file has `size` 0 and the hash of the empty
  file. A pull of it is answered with `pieces` 0 and `size` 0.
- Still open: whether older clients left files without a hash.

4. Replay and echo behavior assumed by `internal/testserver`
- Context: the official client matches a push against its own last upload until
  the final reply to that upload, so the server must echo changes to the sender,
  and must send the echo of a file upload before the final reply.
- Unclear: whether that echo always comes, whether a replay after a cursor sends
  only the newest revision of each path, whether it includes every tombstone,
  and whether a superseded `uid` can still be pulled.
- Current test server behavior: echo before the final reply (can be switched
  off), newest revision per path in `uid` order, all tombstones unless `initial`
  is set, and old uids stay downloadable. `history` returns all revisions of exactly
  the requested path, newest first.
- Why this matters: tests that pass against these assumptions prove nothing
  about a server that behaves differently.
- Answer (probe of 2026-12-26): all of this is right. The echo came before the final reply every
  time, also for folders, renames and deletes. A replay had one event per path, the
  newest, with tombstones, in `uid` order; a listing with `initial` had no tombstones.
- Found on the way: `size` in an event and in the history is the size of the encrypted
  body, 28 bytes more than the file, and 0 for an empty file. The event of a rename has no
  `relatedpath`.
- Sizes in the client: the API converts the size when it reads an event, and only has sizes
  of files after that. The snapshot cache of the CLI (`.ob1/cache.json`) keeps the size of
  the server. Before this was known, `pull` and `get` compared it with the size of the local
  file. The two never matched, so they read and hashed every file, with or without
  `--verify`: slow, but nothing was missed. After that was fixed, a file with the listed size and time was
  skipped unless `--verify` was given, so a changed note of the same size and time was
  missed. Now they hash every file again of which the vault has a hash, on purpose. `list` showed 28 bytes too many. `status`
  does not use sizes. `put` does not save the snapshot that it gets back, in which the size
  was that of the file, so `experimental mv` always sent the encrypted size from a listing.
  That snapshot now has the encrypted size too.

5. Order of the echo, the acknowledgement and changes of other devices
- Context: the API applies events in the order in which they arrive, and an echo
  tells it the `uid` of its own upload.
- Unclear: whether events arrive in `uid` order, whether every event that the
  server accepted before a `ping` arrives before the `pong`, and whether an event
  can arrive after the acknowledgement of an upload that replaced it.
- Current client behavior: an event is applied if its `uid` is not lower than the
  one known for that path. Without an echo, the acknowledged upload counts as the
  newest version. If another change of the same path came in during such an
  upload, the API asks for the full listing. A change that comes in after the
  acknowledgement is taken to be newer.
- Why this matters: if a `pong` can overtake events, the ETag check misses remote
  changes. If the server sends no echo and delivers an event late, the mirror shows
  the wrong one of two versions until the next full listing, at most a day later.
- Answer (probe of 2026-12-26): all events came in `uid` order, and the echo always before the
  acknowledgement.
- Still open: whether an event of another device can arrive between two pieces of a pull
  (in this run it came after the last piece, which proves nothing), and whether a `pong`
  can overtake an event.

6. The sync cursor
- Context: the API resumes with the highest cursor it has seen, which is the `uid`
  of an event or the `version` of `ready`.
- Unclear: whether a lower `uid` can still arrive later, how old a cursor may be,
  and whether a `ready` after a full listing covers everything in that listing.
- Current client behavior: during a replay the cursor only moves at `ready`, so an
  interrupted replay starts again. A full listing once a day, and at a start if the last one
  is more than an hour old, repairs what a resume missed.
- Why this matters: a change that is skipped stays invisible until that listing.
- Answer (probe of 2026-12-26): every revision gets a new, higher `uid`, and the `version` of
  `ready` is the highest `uid`. A resume from a cursor replayed every path that had
  changed since, deletes included.
- Still open: how old a cursor may be. The oldest one in this run was half a minute old. And
  what the server does with one that is too old, or higher than its own version. The API asks
  for the full listing after an error reply to a resume, and if `ready` has a lower
  version than the cursor.

7. Refused connections
- Context: the official client reports every error reply to `init` as a failed
  authentication.
- Unclear: which messages mean a rejected token, and which a temporary problem or
  a limit; whether the server or a proxy answers with an HTTP status instead; and
  how many connections per account are acceptable.
- Current client behavior: every error reply to `init`, and an HTTP 4xx status,
  counts as refused. The API waits 1 minute, doubling to 1 hour. It opens at most
  12 connections in 10 minutes in any case. HTTP 429 and 503 are taken for a request to
  wait, for the time in `Retry-After` if there is one, up to 1 hour; neither has been seen. Every error reply to `init`, in any of
  the shapes in `spec/api-full.md`, and HTTP 401 and 403, are shown as
  `auth_rejected`, together with the text of the server; other HTTP 4xx are not.
- Why this matters: a temporary error delays the API more than needed, and
  `auth_rejected` then sends the operator to `ob1 login` for nothing; the reverse
  could get the account blocked. A real token rejection has not been observed, so
  the text and shape of one are still to be recorded.
- Answer (probe of 2026-12-26): a successful reply is `{"perFileMax":…,"res":"ok","userId":…}`. A
  connection without a message of the client gets a websocket ping after about 40 seconds
  and then every 20, and is closed without a status about 120 seconds after the last
  message, although the websocket pongs were sent. Only messages such as `{"op":"ping"}`
  keep it open.
- Consequence for the API: it sends a ping if it has *sent* nothing for 20 seconds, whatever
  it receives. That includes the time of a long listing or download, during which it does
  not wait for the pong.
- Still open: token rejection, limits on rate and connections, and whether the server reads
  a ping while it sends a long listing or download. If not, one that takes longer than 120
  seconds could still be cut off.

8. Upload limit
- Context: the official client compares `perFileMax` with the size of the plain
  file. The encrypted body, whose length is sent as `size`, is 28 bytes larger.
- Unclear: which of the two the server checks.
- Current client behavior: the API refuses a file if its encrypted size is over the
  limit.
- Why this matters: a file within 28 bytes of the limit is refused although the
  official client uploads it.
- Answer (probe of 2026-12-26): `perFileMax` was 208666624, which is 199 MiB.
- Still open: uploads near the limit were not tried.

9. Cancelling an upload
- Context: the protocol has no message to cancel an upload.
- Unclear: whether closing the connection before the last piece discards the
  upload in all cases.
- Current client behavior: the API closes the connection when another device
  changes the file during the upload, and reports that nothing was stored.
- Why this matters: if the server stored it anyway, the change of the other device
  would be overwritten. The mirror would show that after the reconnect.
- Answer (probe of 2026-12-26): an upload that was broken off after the first of three pieces was
  not stored. Another device got no event, and a new listing did not have the file.

10. Entries that cannot be decoded
- Context: a push event has a path that is encrypted with the vault key. The official
  client is not known to handle one that cannot be decrypted.
- Unclear: whether real vaults have such entries, for example from another key or
  encryption version, and whether they ever become readable.
- Current client behavior: the API removes no file because of a listing with such an
  entry, and does not move its cursor past one, live or in a replay. It asks for
  everything after that cursor again at each reconnect, and for the full listing once a
  day. `pull`, `get`, `list` and the like fail.
- Why this matters: with one permanently unreadable entry, deletions that a resume does
  not deliver stay invisible, and each reconnect replays a bit more. The status shows it.

11. Renames through the API
- Context: `POST /api/rename` sends what the official client sends for a rename: a `push`
  of the new path with `relatedpath`, hash, encrypted `size` and `pieces`, the body if the
  reply is not `ok`, and then a delete of the old path. See also 2026-03-09, 1 to 3.
- Unclear: whether the version history of the old path is then available under the new
  one, on the server and in the apps; whether the server deletes the old path by itself;
  what other devices do between the two messages; and whether a case-only rename works on
  devices with a filesystem that ignores letter case.
- Current client behavior: the API works with either answer to the second question. The
  specification, the agent guide and `GET /api` say that the earlier versions stay under
  the old name.
- Why this matters: an agent that tidies up a vault could cut many notes off from their
  history. To be tested with a separate vault before agents may rename in a real one.
- Answer (probe of 2026-12-26): the history of the new path has one item, the rename, with the old
  path in `relatedpath`. The earlier versions stay in the history of the old path, which
  the server still returns after the old path is deleted. The server does not delete the
  old path by itself. Another device gets an event for the new path, and one for the
  delete.
- Still open: how the apps show the history of a renamed note, what they do between the
  two messages, and case-only renames.

12. An append with an unknown outcome
- Context: after a lost connection, the API finds out from the contents of the file
  whether an append was stored.
- Unclear: whether the server can still store an upload of a closed connection after it
  has answered on a new one.
- Current client behavior: it assumes that it cannot. The same goes for a `PUT`.
- Why this matters: otherwise a repeated append could put the text into the file twice.
- Answer (probe of 2026-12-26): an incomplete upload was not stored, see 9.
- Still open: the same for a connection that breaks right after the last piece.

13. The `last` field of `history`
- Context: the official headless client has a method that sends `history` with a path and
  `last`, but nothing in it calls that method.
- Unclear: whether `last` is the highest number of revisions to return or the `uid` to
  continue from, whether it may be left out, and what other fields a reply has.
- Current client behavior: only `ob1-probe` sends `history`. It uses the highest known
  `uid` plus one, which asks for all revisions with either meaning.
- Why this matters: with the wrong value the history of a renamed note looks empty
  although it is there.
- Answer (probe of 2026-12-26): with that value the server returned all revisions, newest first, as
  `{"items":[…],"more":false}`. An item has `deleted`, `device`, `folder`, `path`,
  `relatedpath` (null unless a rename created it), `size` (null for a delete), `ts` and
  `uid`.
- Still open: what `last` means, whether it may be left out, and when `more` is true.

14. Deleting a folder that is not empty
- Context: `DELETE` of the API sends a `push` with `folder` and `deleted` after it has
  checked that nothing is in the folder. Another device can add a file in that moment.
- Unclear: whether the server refuses the push then, or deletes only the entry of the folder,
  or also what is in it.
- Current client behavior: it relies on the second. It checks once more directly before it
  sends the push, but the protocol has no condition for the server to check. The official
  headless client keeps a local folder that has something in it when it receives the deletion.
- `internal/testserver` does the second: the file stays.
- Answer (`ob1-probe folder`, 2026-12-26): the real server does the second too. It replies
  `{"res":"ok"}` and sends a deletion event for the folder alone. A new listing then has the
  note and not the folder. So a note written in that moment is not lost.
- Why this matters: with the third, a note that is written within about one round trip of the
  deletion would be gone from the server, except for its version history.

## 2026-12-27

1. What Obsidian takes as the properties of a note
- Context: `GET /api/properties` and `query_notes` read the YAML frontmatter with rules of their own,
  see `spec/safe-notes-api.md`.
- Unclear: whether Obsidian applies the merge key `<<`; what it does with a property that is there
  twice, or twice in different letter case; whether it takes a line `---` with spaces after it for the
  end; and whether it splits a text such as `tags: a, b` into two tags.
- Current client behavior: `<<` is a property like any other. A repeated name makes the
  properties invalid, and two names that differ in letter case both count. The line must be exactly
  `---`. `tags: a, b` is one value.
- Why this matters: a query could miss a note that Obsidian shows for the same property. Notes with
  properties that are not valid are named in a warning.

2. How Obsidian writes the properties of a note
- Context: `POST /api/properties` and `set_properties` replace only the bytes of the values that change.
- Unclear: what the Properties editor of Obsidian does with comments, quotes and lists in brackets when
  somebody changes another property there, and whether it reads words such as `yes` and `on`, or
  times such as `12:30`, as text.
- Current client behavior: such words and times are written without quotes, because they are text in YAML
  1.2. The documentation says that Obsidian may write all of the frontmatter anew.
- Why this matters: the format that this API keeps can be lost with the next change in the app, and another
  program with YAML 1.1 can read `yes` as true.
