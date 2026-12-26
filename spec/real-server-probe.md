# Probe run against the real sync server

Proposal for phase 6 of `spec/daemon-plan.md`. Nothing here has been run. It
needs the owner's approval before the first connection.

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

## After the probe

- Record each answer in `spec/open-questions.md` and adjust the engine and the
  test server where the real server differs.
- Then run `ob1 api` itself against the test vault for an hour, with a handful
  of API writes and a few edits made in the Obsidian app, and compare the
  mirror with a fresh `ob1 pull`.
