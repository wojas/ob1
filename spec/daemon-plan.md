# Notes daemon plan

Plan for turning `ob1 api` into an always-on daemon that agents use to read,
search and edit an Obsidian Sync vault. Written 2026-12-26 against commit
`a4f8351` (branch `safe-api`). It replaces `spec/safe-notes-api-plan.md` as the
forward plan; `spec/safe-notes-api.md` stays the API specification and is
updated per phase.

## Goal

- One background process per machine keeps a complete, current local copy of
  the vault, driven by the sync websocket.
- Agents read and search that copy with no network round trip.
- Agents never edit the copy. Every change goes through the REST API, which
  refuses to overwrite a version the agent has not seen.
- The owner never loses a note or its history because of the daemon or an
  agent using it.

## Where this comes from

- The owner's request of 2026-12-26.
- The April 2026 discussions between the owner and an assistant bot that uses
  the vault. The owner's own points there: HTTP API in ob1, search
  by calling ripgrep, version header on updates, path regexp on listings, the
  server takes care of sync. Open at the time: renames, front matter index,
  which ripgrep options.
- The problems that motivated it on the bot's machine: files edited behind
  ob1's back, conflict markers written into a note, and delete-and-reupload
  used as a workaround, which loses history.
- The code already on `safe-api`, and an audit of it (2026-12-26, probed
  against a stub server; findings are numbered F1 to F19 below).

## What exists today

`ob1 api --listen HOST:PORT` on `safe-api` already does most of what was asked:

- A full mirror under `.ob1/api-cache/files/`, an index with the sync cursor,
  and a full reconciliation at startup.
- A websocket watcher with ping, idle timeout and reconnect backoff, plus a
  5-minute polling fallback.
- `GET` for files and folders, a recursive listing with a path regexp, ripgrep
  search over Markdown, and `PUT` and `DELETE` guarded by `If-Match`.
- Bearer token auth, loopback by default, `os.Root` containment of the mirror,
  atomic file and index writes.

It ran read-only against the real vault for a day in May 2026: 3,075 files,
472 MB, watcher connections lasting 15 to 130 minutes and reconnecting in 2 to
8 seconds. No write has ever gone through it to a real server.

## What is wrong with it

Findings from the audit. "Probed" means ob1 behaves this way when a stub server
sends that reply; whether the real server sends it is a separate question.

Notes can be lost or damaged:

| # | Finding |
|---|---|
| F1 | A rejected upload chunk (`{"err":...}`) is reported as success. The mirror shows the new text, the server keeps the old, and a restart silently reverts it. |
| F2 | A failed download becomes an empty file in the mirror, permanently. With the ETag from the listing an agent can then overwrite the real note. |
| F3 | The ETag is checked on one connection and the upload happens on a second. A remote edit in between is overwritten. The gap can be minutes after a large change. Same for delete. |
| F4 | The watcher keeps its own copy of the state and replaces the daemon's with it, so the mirror can go backwards after an API write. If the server does not echo the write, the mirror stays stale and a stale read can overwrite a newer version. |
| F5 | `.ob1/...`, `.obsidian/...` and other hidden paths can be read and written. An uploaded `.ob1/vault.json` overwrites the real one on a later CLI `ob1 pull`. |
| F6 | `PUT` with `If-Match` on a note that was deleted or renamed remotely recreates it. |
| F7 | `--debug` logs the account token. |

The daemon stops working or serves wrong data:

| # | Finding |
|---|---|
| F8 | Only watcher reads have a timeout. One silent connection hangs all writes, live updates and shutdown. |
| F9 | One file that cannot be downloaded blocks all syncing and prevents restart. |
| F10 | A file replaced by a folder of the same name (or the reverse) blocks syncing permanently. |
| F11 | On macOS, names that differ only in case or Unicode form share one mirror file; a case-only rename makes the note disappear. |
| F12 | A `PUT` can be committed remotely and still return 500. |
| F13 | Agents cannot see that the mirror is stale. The daemon does not start offline, and an expired token gives endless silent retries. |
| F14 | No signal handling; SIGTERM kills the process mid-upload. |
| F15 | Two daemons can run in one directory and damage each other's mirror. |
| F16 | A live update arriving between two pieces of a download aborts it. |
| F17 | Search: paths come back as `./a.md`, context lines are dropped, `.MD` files and hidden folders are skipped, an `.ignore` file in the vault hides notes, a bad regexp returns 500. |
| F18 | Logs are never rotated. |
| F19 | An empty or corrupt index prevents startup. |

Structure behind several of these: every operation opens its own websocket
connection and replays the listing (a `PUT` uses two or three), all writes hold
one global lock across network calls, and every change rewrites and fsyncs the
whole 1 MB index.

Missing relative to what was asked: rename, append, the ripgrep options
(multiline, glob, path prefix, files only), a status endpoint, a way to run it
as a service.

## Decisions made in this plan

1. **Keep the REST API and the ETag model.** They match what the owner asked
   for in April and the audit found them sound for non-racing use.
2. **Fix the data-loss bugs first, as small patches on the current code**, before
   any restructuring and before any write to a real vault.
3. **Replace the connection handling with one sync engine.** One long-lived
   connection, one reader that dispatches messages, one shared state that only
   moves forward, changes applied per event. Uploads, downloads and the final
   hash check before a push all use that connection. This removes F3's large
   gap, F4, F8 and F16 together, and makes a write one round trip.
4. **Verify every body by hash.** A downloaded file is stored only if it
   matches the hash in the listing; an upload counts only after a known good
   acknowledgement and, where the server echoes, after the echo.
5. **`.ob1` in any letter case is blocked always**, as any path segment, in the
   API and in the CLI. Other dot paths such as `.obsidian/` stay readable and
   writable, because agents need to inspect and fix plugins and styles (owner,
   2026-12-26). Search skips dot folders unless `hidden=true` is given.
6. **Search stays ripgrep with a fixed set of options**, never raw flags
   (`--pre` runs programs). Added: multiline, glob, path prefix, files only,
   working context lines, optional non-Markdown text files.
7. **Append is added** as a server-side operation that needs no `If-Match`.
8. **Rename is always offered** (owner, 2026-12-26: without it agents improvise
   one). It sends a `relatedpath` push followed by a delete of the source, as
   the CLI `mv` does, checks the source ETag and refuses an existing target.
   The server records the rename and keeps the earlier versions under the old
   name (probe of 2026-12-26).
9. **`--dry-run` keeps refusing `ob1 api`.** There is no per-request dry run.
10. **The mirror keeps real file names**, and `--mirror DIR` puts it in a
    visible folder that agents may read directly (owner, 2026-12-26). Files
    there are read-only; a file changed behind the daemon's back is detected by
    its hash and replaced, never uploaded. Names that collide on the local
    filesystem are detected, served through the API from a side store, and
    reported in the status endpoint.
11. **Changes are journaled to a local git repository** (owner, 2026-12-26):
    ob1 commits every mirror change itself with a Go git implementation, to a
    branch of its own that no other instance writes to, never merging, with an
    optional asynchronous push. See phase 5b.
12. **The remote server is treated gently.** One connection, bounded backoff,
    and a hard budget on new connections per time window; when the budget is
    used up the daemon waits and says so in its status.
13. **One pull request** for phases 1 to 5b (owner, 2026-12-26).
14. **Not in this plan:** a front matter index, an MCP layer, an event stream
    for agents. Nothing here prevents adding them on top later.

## Phases

Each phase is a series of commits in one pull request, with tests, README, help text
and `spec/open-questions.md` kept current, as `AGENTS.md` requires.

### Phase 1: test server that can show the bugs

The repository's fake server cannot reproduce most findings. Extend
`internal/testserver` with: live pushes to other connections, a new uid per
revision, cursor resume with `initial:false`, tombstones, error replies in each
known shape, `perFileMax`, and fault injection (silent connection, dropped
connection, delayed reply, a push between download pieces). The audit's stub
server is the starting point.

Done when each of F1 to F6 and F8 to F10 has a failing test.

### Phase 2: stop the data loss

Small patches on the current code:

- F1: accept a chunk acknowledgement only if it is a known good reply.
- F2: fail a download on any error reply, size mismatch or hash mismatch;
  verify mirror files against the index at startup and re-download on mismatch.
- F5: reject `.ob1` (any case) and dot segments in the API and in
  `safeLocalTarget`.
- F6: `If-Match` on a missing path returns 412.
- F7: redact `token` and `keyhash` in debug logs.
- F19: a corrupt index is set aside and a full sync runs.

Done when the phase 1 tests for these pass. After this phase the daemon is safe
to run read-only.

### Phase 3: sync engine

- One connection with a single reader; requests are queued and matched to
  replies; live pushes are applied as they arrive (F16).
- One state, keyed by path, that never moves to an older version (F4).
- The expected hash is checked on the same connection immediately before the
  push (F3). The protocol has no compare-and-swap, so a gap of one round trip
  remains; this is documented, not hidden.
- A write is confirmed by its echo when the server sends one, and reported as
  "committed, mirror pending" instead of 500 when only the local step fails (F12).
- A deadline on every network operation, and no lock held across an unbounded
  call (F8).
- A file that cannot be downloaded is marked unavailable and retried on its
  own; everything else keeps syncing (F9). The index is saved in batches during
  the first sync and updated incrementally afterwards.
- File/folder swaps and empty directories handled (F10); case and Unicode
  collisions detected, API paths normalised to NFC (F11); `perFileMax` honoured.
- A periodic full reconciliation (default once a day) on top of the watcher.

Done when all phase 1 tests pass, and a soak test with random remote and API
writes plus injected faults ends with the mirror equal to the server.

### Phase 4: running as a service

- Signal handling and a bounded graceful shutdown (F14).
- A lock on the cache directory, and the port bound before syncing (F15).
- Start from the existing mirror when offline and serve it read-only (F13).
- `GET /api/status`: connected or not, cursor, time of the last successful
  sync, counts of unavailable and colliding files, pending writes.
- A staleness header on reads when the last sync is older than a threshold;
  writes are refused while disconnected.
- A clear, non-retrying state when the token is rejected, shown in status.
- Log rotation by size and age (F18).
- launchd and systemd unit examples, and a documented way to hand the bearer
  token to an agent.

### Phase 5: API additions

- `POST /api/notes/{path}?append` (exact form set in the spec): appends under
  the write lock against the current remote version.
- Search options from decision 6, and the F17 fixes.
- Rename, if phase 6 allows it (decision 8).
- Rewrite the agent guide and the live `GET /api` text.

Phase 5 does not depend on phase 3 and can run in parallel with it, except
rename.

### Phase 5b: git journal

- `internal/gitjournal`, built on go-git, writing commits directly as objects;
  it needs no second checkout of the vault.
- `--git-repo PATH`, `--git-branch NAME` (default `ob1/<hostname>`) and
  `--git-push REMOTE` on `ob1 api`.
- Text files only by default, all files with `--git-all` (owner, 2026-12-26).
- One commit per burst of changes; at startup one commit that makes the
  branch equal to the vault as the engine knows it, not to the mirror folder, whose
  names and files can differ. The branch only moves forward from its own tip;
  if something else moved it, journaling stops and status reports it. It goes on
  when the branch is back, or after a restart.
- A journal failure never blocks syncing or API writes, nor the start of the API.

### Phase 6: the real server

Needs a separate test vault. Nothing in phases 1 to 5 touches a real vault.

Questions to answer, each recorded in `spec/open-questions.md`:

1. Are pushes echoed to the sending connection and to others on the same
   account, always, and in uid order?
2. What do a failed download and a rejected chunk look like?
3. Is an upload committed before the last acknowledgement? What if the
   connection drops mid-upload?
4. Is `uid` a safe cursor? Does every revision get a new uid?
5. Does `initial:false` replay all deletes, and how old may a cursor be?
6. Can a push arrive between the pieces of a download?
7. Is `relatedpath` a real move that keeps history? What do other clients see?
   What does a folder delete or rename send?
8. `perFileMax`, connection limits, rate limits, token lifetime.

Questions 1 to 6 can change phase 3 details, so a short probe run against the
test vault should happen before phase 3 is finished, not after.

### Phase 7: rollout

1. Read-only against the real vault on one always-on machine for a week; compare the
   mirror with a fresh `ob1 pull` at the end.
2. Writes enabled for one agent, limited to one folder by an allowlist flag.
3. Replace the bot's pull, edit, put workflow with an API-based skill.
4. Remove the folder limit.

## How the work is done

- Implementation and research by Opus 5.6 delegates, one per pull request, each
  in its own worktree. Fable sets the brief, reviews the diff and runs the
  tests before anything is proposed for merge.
- An independent review by another model on phases 2 and 3, where a mistake
  costs notes.
- Nothing is pushed and no real vault is written to without the owner's
  approval.

## Open decisions for the owner

Answered on 2026-12-26 and worked into the text above: a test vault will be
created, an always-on desktop machine runs the daemon first, agents may read the mirror
directly, ob1 journals to git itself, and the work goes into one pull request.

Still open: what the phase 6 probe run may do against the real server, and how
it is limited so the account is not put at risk.
