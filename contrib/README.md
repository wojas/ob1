# note: a command line for scripts, and for agents without MCP

Agents use the MCP tools of `ob1 api` instead, see [`mcp.md`](../doc/mcp.md), and
[`agent-skill-mcp-example.md`](agent-skill-mcp-example.md) is a text for them. `note` is for
agents without MCP, and for scripts.

`note` wraps the REST API of [`ob1 api`](../spec/safe-notes-api.md) in commands that an
agent can use without thinking about ETags, retries and URL encoding:

```sh
note find garden
note grep 'call (Ann|Bob)' path=projects
note query where=status=reading missing=rating field=author
note cat 'projects/My plan.md'
note replace 'projects/My plan.md' '- [ ] call Ann' '- [x] call Ann'
note set books/a.md status=done rating=4 'tags=["book", "poetry"]'
echo '- 14:05 called Ann' | note append daily/2026-12-27.md
```

`note help` lists all commands. It is an example: copy it and change it as you like.

## Setup

It needs bash, curl, jq, and git for merging. Copy `note` to a folder in the `PATH` of the
agent, and write the URL and the token of the API to `~/.config/ob1-api.env`, or to the
file that the environment variable `NOTE_ENV` names:

```sh
OB1_SAFE_NOTES_URL=http://127.0.0.1:27123
OB1_SAFE_NOTES_TOKEN=...
```

The file must have mode `0600`; `note` refuses it if other users can read it. bash
executes it, so nobody else may write to it either.
[`running-as-a-service.md`](../doc/running-as-a-service.md) says where the token comes from.
[`agent-skill-example.md`](agent-skill-example.md) is a text that tells an agent how to use
the commands.

## What it does

- A change prints one line, such as `saved: PATH`, and exits with 0. Everything else prints
  `FAILED` with the hint of the API, and exits with 1, or with 2 for wrong arguments.
- If the operator limits the changes, one outside of the allowed folders prints `FAILED 403`
  and the folders that are allowed. It is not tried again.
- After a change, a `WARNING` says if files were changed directly in the mirror folder in the
  last 24 hours. Those changes were undone.
- If another device changed the note at the same moment and its version was replaced, a
  `WARNING` says so. That version is in the version history of the note in Obsidian. `append`
  and `replace` first try to put both changes in the note.
- After `503`, when nothing was changed, it waits as long as the API says, if that is at most
  20 seconds, and tries again, up to 4 times in all.
- `append`, `replace`, `set` and `unset` repeat a request with an unknown outcome once, with the same
  `Idempotency-Key`, so the text is not added twice.
- `set` and `unset` leave everything else in the note as it is. They fail for nested properties and values
  on several lines: use `replace` for those.
- `note edit PATH` puts a copy in a new temporary folder and prints its name. `note save FILE`
  stores it. If somebody else has changed the note, it merges their version into the copy with
  `git merge-file` and stores nothing, so that the agent reads the result first. The copies are
  not deleted.
- The token is not in the arguments of any process.
- `mv` and `rm` act on the version that is there at that moment. The agent should have read
  the note.
