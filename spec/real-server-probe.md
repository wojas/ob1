# Probe run against the real sync server

Phase 6 of `spec/daemon-plan.md`. It was run once, on 2026-12-26, see the results at the
end. Another run needs the owner's approval before the first connection.

## Scope and limits

- Only the separate test vault ("Test", end-to-end encrypted). Never another
  vault: the probe program takes the vault folder as an argument and refuses to
  run unless the configured vault name is exactly `Test`.
- One scripted run, in the order below, stopping at the first unexpected
  server error. No loops, no retries, no parallel load.
- Budget for the whole run: at most 8 websocket connections, about 60 protocol
  messages, about 12 MB uploaded, about 15 minutes, most of it idle waiting.
  For comparison, the official client on one device makes more traffic than
  this in a normal hour of note taking.
- Not probed, because finding the answer means provoking the server: rate
  limits, the maximum number of connections, token expiry, uploads near
  `perFileMax`.
- Every message sent and received is written to a local transcript, with the
  token, key hash and file bodies left out.

## Steps

Two connections, A and B, stand for the daemon and another device.

| # | Step | Answers (number in `spec/open-questions.md`, 2026-12-26) |
|---|---|---|
| 1 | Connect A with `initial:true`; record the `init` reply, the listing, `ready`. | 6, 8 |
| 2 | Connect B the same way. | |
| 3 | A uploads a 1 KB note. Record the reply to the metadata and to the piece; whether A gets an echo; what B receives and in which order. | 1, 4, 5 |
| 4 | A uploads a new version of that note. Does it get a new uid? B pulls the old uid. | 4, 6 |
| 5 | A uploads an empty note; B pulls it. Record the hash and the replies. | 3 |
| 6 | A uploads a 5 MB file (three pieces). While B pulls it, A uploads a 1 KB note. Does B see the push between two pieces? | 1, 5 |
| 7 | B pulls a uid that does not exist. Record the error shape. | 2 |
| 8 | A starts a three-piece upload and closes the connection after the first piece. Reconnect A: is anything stored? | 9 |
| 9 | Reconnect A with `initial:false` and the cursor from step 1. Are all later changes replayed? | 6 |
| 10 | A creates a folder and a note in it, renames the note with `relatedpath` and does not delete the source yet. Record what B receives, then both listings. | rename questions of 2026-03-09, 11 |
| 11 | A deletes the source of step 10. Then ask the server for the version history of the new path. | 11 |
| 12 | A deletes the note, then the folder. Record what B receives. Reconnect B with its old cursor: are the deletes replayed? | 6 |
| 13 | A sends nothing for 150 seconds, then pings. Is the connection still open? | 7 |
| 14 | Delete everything the probe created. Final listing must equal the listing of step 1. | |

Step 9 deletes the note of step 5 before A reconnects, because otherwise there is no
tombstone that could be replayed.

## Running it

The program is `cmd/ob1-probe`. It uses the login of `ob1` and a folder in which
`ob1 vault setup` was run for the test vault.

```sh
go build -o ob1-probe ./cmd/ob1-probe
./ob1-probe plan      # steps, connections and limits; does not connect
./ob1-probe run <vault-dir> --transcript probe.jsonl --report probe.md
./ob1-probe cleanup <vault-dir> --transcript cleanup.jsonl   # only after an aborted run
```

- `run` writes the report also as `probe.json`. It refuses to overwrite files.
- All paths it creates start with `ob1-probe-`. It sends no change for any other path.
- It opens at most 7 connections. The limits in the code are 8 connections, 150
  messages, 12 MiB of file bodies and 25 minutes.
- It stops at the first error reply, except in step 7 and during the silence of step 13.
  A refused pull of the old uid in step 4 and a refused `history` request are recorded
  too, and the run goes on; after a refused `history` it sends no more of those.
  It then exits with status 1, lists what probably still exists, and sends nothing more.
  Read the report before running `cleanup`, which deletes everything in the vault that
  starts with `ob1-probe-`.
- Close the Obsidian app on the test vault during the run. A change by another device
  makes the final listing differ.
- The transcript and the report contain paths and device names of the vault. Do not
  commit them.

## The folder probe

`ob1-probe folder` answers question 14 of 2026-12-26: what happens to a note when the folder
that has it is deleted. It ran once against the test vault on 2026-12-26: the server
replied `{"res":"ok"}`, sent a deletion event for the folder only, and a new listing had the
note and not the folder. The run took 2 connections, 7 messages and 16 seconds.

```sh
./ob1-probe folder <vault-dir> --transcript folder.jsonl --report folder.md
```

1. Connect A with `initial:true`.
2. A creates a folder and uploads a 1 KB note into it.
3. A deletes the folder only. Record the reply, and every event that follows.
4. Connect B with `initial:true`. Is the folder in the new listing, and the note?
5. B deletes what is left, the note first, while A is still connected.

- The safeguards are those of `run`: the vault name, the prefix of the paths, new files only,
  and a stop at the first unexpected error. A refused or closed connection in step 3 is a
  finding, and the run goes on.
- The limits in the code are 2 connections, 20 messages, 4 KiB of file bodies and 3 minutes.
  Expected are 2 connections, 1 KiB, less than half a minute, and 7 messages if the note
  stays, 6 if it is deleted too, or 8 if the folder stays as well.
- With 2 connections in total, B can either watch the deletion or make a new listing. It makes
  the listing. The events of the deletion are those that A receives: the server sends each
  event to all connections, also to the one that caused it.

## After the probe

- Record each answer in `spec/open-questions.md` and adjust the engine and the
  test server where the real server differs.
- Then run `ob1 api` itself against the test vault for an hour, with a handful
  of API writes and a few edits made in the Obsidian app, and compare the
  mirror with a fresh `ob1 pull`.

## Results of the run of 2026-12-26

The run went through all steps and left the vault as it was: 6 connections, 50 messages
sent, 112 received, 7.3 MB uploaded, 186 seconds. Details are in `spec/open-questions.md`.

- Upload: `{"res":"next"}` to the metadata, `{"op":"next"}` to each piece but the last,
  `{"op":"ok"}` to the last. `ob1` did not accept these; that is fixed.
- Empty files, folders, renames and deletes: `{"res":"ok"}`, without a body.
- The sender gets an echo of every change, before the final reply.
- Every revision has a new `uid`, events come in `uid` order, and `ready` has the highest.
- A listing has no tombstones; a replay has the newest event of each path, with tombstones.
- `size` in events and in the history counts encrypted bytes, 28 more than the file has.
- A superseded `uid` can still be pulled. An unknown one gives `{"deleted":true}`.
- An upload that is broken off after the first piece is not stored.
- A rename leaves the old path in place until the client deletes it.
- The history of the new path has only the rename, with a reference to the old path. The
  earlier versions stay in the history of the old path, also after it is deleted.
- The server closes a connection about 120 seconds after the last message of the client.
- Inconclusive: whether an event can come between two pieces of a pull.

## `ob1 api` against the test vault, 2026-12-26

After the fix of the upload replies, `ob1 api` ran against the test vault for a few
minutes, with a second folder as another device. It used two connections; the other
device used three.

- Through the API: create, a second create refused with 412, read, replace, a stale
  replace refused with 412, three appends of which one repeated its key, a 3 MiB file
  (two pieces), an empty file, a rename into a new folder with a non-ASCII name, a
  search, and deletes. All behaved as documented.
- A fresh `ob1 pull` in the second folder was identical to the mirror.
- A change uploaded with `ob1 put` from the second folder was in the mirror within two
  seconds, and a write with the ETag from before it got 412.
- Folders deleted by the other device disappeared from the mirror.
- Not done: the hour with edits from the Obsidian app. A restart asks for the full
  listing by design, so a resume from the stored cursor after a lost connection was not
  seen with the real server; the probe covered what the server replays.
- The API cannot delete folders, so the two folders of this run stayed behind empty
  until `ob1-probe cleanup` removed them.

A second short run on the same day, with the changes that followed the first one: the
sizes in the list were the real file sizes, `POST /api/edit` changed a note and refused
a text that was not there, an empty `PUT` was refused, the note and then its empty
folder were deleted through the API, a direct edit of the read-only mirror failed with
"permission denied", and `ob1 rm` in the directory of the running API was refused. A
second `ob1 pull` on the other device downloaded nothing.
