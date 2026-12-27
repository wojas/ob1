# ob1 Safe Notes API: guide for agents

Read, search and change the notes of an Obsidian vault. The notes are real and valuable.
Agents use the MCP tools, such as `read_note`. REST is for scripts and agents without MCP.
Get the URL and the token from the operator or the environment. Never read or touch a
`.ob1/` directory: it holds credentials. Start every script with this:

```sh
set -eu
base=$OB1_SAFE_NOTES_URL/api   # such as http://127.0.0.1:27123/api
api() { curl -sS --fail-with-body -H "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" "$@"; }
```

```sh
# Find a note by name, and search in the text
api -G "$base/list" -d ignore_case=true --data-urlencode 'regexp=garden' | jq -r '.error // .entries[].path'
api -G "$base/ripgrep" -d ignore_case=true --data-urlencode 'q=call (Ann|Bob)'
# Read. In URLs, paths are percent-encoded
api "$base/notes/projects/My%20plan.md"
# Change a piece of text. "old" must be in the note exactly once
jq -n --arg old '- [ ] call Ann' --arg new '- [x] call Ann' '$ARGS.named' |
  api --data-binary @- "$base/edit/projects/My%20plan.md"
# Add text at the end, on a new line. Creates the note if needed
key='2026-12-27 14:05 called Ann'   # another one for each text, the same to repeat it
printf '%s\n' '- 14:05 called Ann' |
  api -H "Idempotency-Key: $key" --data-binary @- "$base/append/daily/2026-12-27.md"
# Create a note, but never replace one
printf '%s\n' '# Seeds' '' 'Buy beans.' |
  api -X PUT -H 'If-None-Match: *' --data-binary @- "$base/notes/projects/seeds.md"
```

**A refused request** makes `api` fail and prints JSON with `error` and `hint`. The hint is
your next step. With `-o FILE`, that JSON is in the file: a body is a note only if the
command succeeded, so never send it back after a failure.

- `4xx`: the request was refused. Do what the hint says.
- `503`: nothing was changed. Wait `retry_after_seconds`, then send the same request again.
- `502`, `504`: the change may or may not be stored. Wait ten seconds. Append and edit with
  an `Idempotency-Key`: repeat the same request. Everything else: `GET` the note first.
- `rejected_changes` in any reply: files were changed directly in the mirror folder. That was
  undone and is not in the vault. See "The mirror folder".

## Other requests, and paths

`GET /api/notes/<folder>` returns the direct children of a folder as JSON, `GET /api/notes`
those of the root, and `GET /api/list?path=<folder>` everything in a folder. `regexp` of
`/api/list` has Go syntax; without parameters, it returns the whole vault.

Not possible: creating or renaming folders (a file creates its folders), paths with `.ob1`,
ripgrep flags. Do not work around that.

Paths are relative to the vault, without `.`, `..`, empty segments or backslashes. Use them
exactly as listings show them: a write to one that differs only in letter case or accents
returns `409`. Change dot folders such as `.obsidian/` only when asked: that affects the apps.

## What you may change

The operator can make the API read-only, or allow changes in some folders only. `writes` in
`GET /api/status` is `"all"`, `"none"`, or the list of these folders. A change outside returns
`403`. Do not retry it, and do not look for another way: choose a path inside an allowed
folder, or tell the operator. For a rename, both paths must be inside. An allowed folder
itself cannot be deleted.

## Search

| Parameter | Meaning |
|---|---|
| `q` | Rust regular expression, no look-around. Required. |
| `path`, `glob` | Only this folder or file; only matching files, or with `!` all others (repeatable). |
| `files_only=true` | Only the paths. |
| `all=true`, `hidden=true` | Also files that are not Markdown; also dot folders. |
| `ignore_case`, `fixed`, `word`, `multiline` | `=true`: ignore case, literal text, whole words, matches across lines. |
| `context=0..5` | Lines around each match, with `context: true`. |
| `limit=1..1000` | Matches in all files together, 100 by default. |
| `max_count=1..1000` | Matching lines from each file; `truncated` is not set for the rest. |

Always look at `truncated` (there is more: narrow the search) and `warnings` (files that
were not searched).

```sh
api -G "$base/ripgrep" --data-urlencode 'q=TODO (urgent)' -d fixed=true -d path=projects --data-urlencode 'glob=!**/old/**'
```

## Properties

`GET /api/properties` lists the `.md` notes whose properties (YAML frontmatter) match all
conditions, with the properties. Use it instead of a search for `status: ...`:

```sh
api -G "$base/properties" -d folder=projects -d where=status=done -d where=status=next -d missing=rating -d field=author
```

| Parameter | Meaning |
|---|---|
| `folder`, `glob` | Only this folder; only matching files, or with `!` all others. |
| `where=name=value`, `not=name=value` | Equal, or a list with an equal element; not so. The same name again: any of these values. |
| `has=name`, `missing=name` | Not empty; absent or empty. |
| `field=name` | Return only these properties. All parameters above but the first two are repeatable. |
| `limit=1..1000` | Notes, 100 by default. |

Letter case does not matter, `400` equals `400.0`, a `#` before a tag is ignored, and a link matches by its
target, note name or alias. Not possible: ranges of dates or numbers, and tags in the text.
Notes in `warnings` have wrong YAML or were not read: they can match too.

`POST` sets and removes properties of one note, and leaves every other byte of it as it is:

```sh
api -d '{"path": "projects/Garden.md", "set": {"status": "done", "tags": ["home"]}, "remove": ["rating"]}' "$base/properties"
```

A value is a string, number, boolean, or a list of these, which replaces the whole list. It needs no ETag, and
repeating it is safe: `changes` is empty if all was as asked. `409` for nested properties, values
on several lines, YAML anchors and wrong YAML: use edit for these. Obsidian may write all properties
anew when somebody changes one there.

## Edit and append

- Edit compares exact bytes, without patterns; spaces and case count. A note with `\r\n` line
  ends needs them in `old` and `new`. `409` has the number of `occurrences`: for 0 read the
  note again, for more include more of the text around it. `"new": ""` deletes the text.
- Append: `?newline=none` adds no line break before the text, `?must_exist=true` never creates
  the note.
- Both work on the newest version and keep changes of others, so they need no ETag. The reply
  reports the rare exception as `overwrote`. Text files only.
- Keys are remembered for a day. After a `409` for a repeated key, look for your text first:
  the note was changed, deleted or renamed.

## Replace, rename, delete

These need the ETag of the version that you have read, in `If-Match`. Never take a new ETag
without reading the new text. Replies in JSON have it as `etag`.

```sh
path=$(jq -rn --arg p 'projects/My plan.md' '$p|@uri')   # percent-encoded
api -D headers -o plan.md "$base/notes/$path"
etag=$(tr -d '\r' < headers | awk 'tolower($1) == "x-ob1-etag:" { print $2 }')
cp plan.md before.md
# ... change plan.md, then:
api -X PUT -H "If-Match: $etag" --data-binary @plan.md "$base/notes/$path"
```

After `412`, the note has changed. `GET` it to `theirs.md` with its new ETag, merge with
`git merge-file plan.md before.md theirs.md`, resolve all conflict markers, and `PUT` with
the new ETag. If that `GET` returns `404`, the note was deleted or renamed: look for it, and do
not create it again. For a delete or rename, check that you still want it.

- A write that leaves an empty file, also a new one, needs `?empty=true`.
- `overwrote` in the reply to any change: another device changed the note at the same moment,
  and your change replaced that version. Tell the user: it is in the version history of the
  note in Obsidian. A `DELETE` returns JSON only then.

```sh
# Only after reading the note:
etag=$(api "$base/notes/inbox" | jq -r '.entries[] | select(.name == "idea.md").etag')
api -H "If-Match: $etag" -d '{"from": "inbox/idea.md", "to": "projects/idea.md"}' "$base/rename"
api -X DELETE -H "If-Match: $etag" "$base/notes/projects/idea.md"
api -X DELETE "$base/notes/inbox"   # an empty folder; it has no ETag
```

- Rename only when asked: links in other notes are not changed (search for them), and the
  earlier versions stay under the old name. Do not copy and delete instead.
- The target must not exist. For a folder, rename its files one by one.
- If a rename fails halfway, nothing is lost, and `paths` says what exists. Only then send it
  again with `"resume": true`, which deletes the source if the target has the same text.

## Is the copy current?

Reads come from a local copy, the mirror. Every reply has the headers `X-Ob1-Sync-State` and
`X-Ob1-Last-Sync`; `GET /api/status` has the reason.

| State | Meaning |
|---|---|
| `live` | Up to date. |
| `syncing`, `offline` | A recent change can be missing. Writing can return `503`. |
| `stale` | No sync for minutes or longer. No writing. Tell the user when age matters. |
| `mirror_error` | Reads return old texts. Tell the operator, and do not write until it is solved. |
| `auth_rejected` | No writing. The operator has to run `ob1 login` and restart the API. |

## The mirror folder

`mirror.path` in the status is the folder with the local copy. You may read files there
directly, but never change them.

- Read there only while `mirror.readable` is `true`. It is `false` until all files have been
  downloaded, so a search there would miss notes. Files in `mirror.collisions` are never there.
- After "permission denied", do not change the modes: send the change through the API.
- `X-Ob1-Rejected-Changes` in the headers, or `rejected_changes` in the JSON: files were changed
  there directly in the last 24 hours. `mirror.foreign_changes` in the status lists them. If
  they were yours, make them again through the API.
- `ob1 put`, `rm`, `mv`, `get` and `pull` are refused in the directory of a running API.

## Other replies

- `401`: ask the operator for the right token. `404`: look for the path with `GET /api/list`.
- `413`: more than 64 MiB, or too large for the sync server. Nothing was sent.
- `503` on a read: not downloaded yet, which does not mean missing. Do not write the file
  before a `GET` succeeds.
- `500`: read the file before you try again, and tell the operator if it repeats.
- `"mirror": "pending"` after a write: stored, but reads show it later. Do not send it again.
