# MCP server: the notes as tools for agents

This is how agents reach the notes: `ob1 api` is a server for the
[Model Context Protocol](https://modelcontextprotocol.io) with typed tools, such as `read_note`
and `edit_note`. The [REST API](safe-notes-api-agent-guide.md) and the command
[`note`](../contrib/README.md) are for scripts, and for agents without MCP. They have the same
checks.

It is always on, at `/mcp` of the address given with `--listen`. The transport is Streamable
HTTP, without sessions. There is no stdio transport.

## Connecting an agent

An agent needs the URL, such as `http://127.0.0.1:27123/mcp`, and the token of the REST API
in the header `Authorization: Bearer <token>` of every request.
[`running-as-a-service.md`](running-as-a-service.md#giving-an-agent-the-token) says how to
hand over the token.

**Hermes Agent**, in its configuration file:

```yaml
mcp_servers:
  notes:
    url: "http://127.0.0.1:27123/mcp"
    headers:
      Authorization: "Bearer ${OB1_NOTES_TOKEN}"   # the variable goes in ~/.hermes/.env
    # tools: {include: [find_notes, search_notes, read_note, notes_status]}   # register only these
    # trust: untrusted   # ask the user before every tool call that is not marked read-only
```

This is taken from the configuration reference of Hermes Agent, and was checked against the
logic of its client: a test sends the same requests. It was not tried with a live connection.
The four tools in the comment are the ones that are marked read-only.

In the other examples, the token is in the environment variable `OB1_SAFE_NOTES_TOKEN`. Many
clients read a JSON file like this one, with other names for some fields:

```json
{
  "mcpServers": {
    "ob1": {
      "type": "http",
      "url": "http://127.0.0.1:27123/mcp",
      "headers": {
        "Authorization": "Bearer ${OB1_SAFE_NOTES_TOKEN}"
      }
    }
  }
}
```

**Claude Code** reads exactly this from `.mcp.json` in the project, and fills in the
variable. Or add it on the command line, which stores the token itself in its configuration
([documentation](https://code.claude.com/docs/en/mcp)):

```sh
claude mcp add --transport http ob1 http://127.0.0.1:27123/mcp \
  --header "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN"
```

**Codex**, in `~/.codex/config.toml` ([documentation](https://developers.openai.com/codex/mcp)):

```toml
[mcp_servers.ob1]
url = "http://127.0.0.1:27123/mcp"
bearer_token_env_var = "OB1_SAFE_NOTES_TOKEN"
```

**Gemini CLI**, which also stores the token itself
([documentation](https://github.com/google-gemini/gemini-cli/blob/main/docs/tools/mcp-server.md)):

```sh
gemini mcp add --transport http --header "Authorization: Bearer $OB1_SAFE_NOTES_TOKEN" ob1 http://127.0.0.1:27123/mcp
```

Do not commit a file that has the token in it. The server gives the agent short instructions
for the use of the tools. [`contrib/agent-skill-mcp-example.md`](../contrib/agent-skill-mcp-example.md)
is an example of what you can add: when to change notes, and how to report that.

## Tools

| Tool | Arguments | What it does |
|---|---|---|
| `find_notes` | `regexp`, `folder` | Paths of files and folders. The Go regular expression ignores letter case. At most 200. |
| `search_notes` | `query`, `fixed`, `folder`, `glob`, `context`, `limit` | Lines of Markdown notes that match a Rust regular expression, or with `fixed` a literal text. |
| `read_note` | `path`, `offset`, `limit` | The text and its `version`. At most 2000 lines or 64 KiB at once. |
| `append_to_note` | `path`, `text`, `must_exist`, `idempotency_key` | Adds text on a new line at the end. Creates the note unless `must_exist` is set. |
| `edit_note` | `path`, `old`, `new`, `idempotency_key` | Replaces `old`, which must be in the note exactly once. |
| `create_note` | `path`, `text` | Never replaces an existing note. |
| `replace_note` | `path`, `text`, `version` | Replaces the whole text, if the note still has that version. |
| `rename_note` | `from`, `to`, `version` | Renames or moves one file. Links in other notes are not changed. |
| `delete_note` | `path`, `version` | Deletes a file, or without `version` an empty folder. |
| `notes_status` | | State of the synchronization, write limit, rejected changes. |

- Paths are those of the vault, without any encoding.
- `version` is the ETag of the REST API. Changes return the new one.
- A refused call has `isError` set, and its text says why and what to do. If it begins with
  `OUTCOME UNKNOWN`, the change may or may not be stored.
- `created_folders` in an error: the parent folders that were created before the note was refused.
  They are not removed.
- `rename_note` never takes an unrelated note for its result: if the source is gone, and the target
  has the same text, it only says "Renamed" if the server has started that rename itself.
- A result has a line `Sync state: ...` whenever the local copy is not up to date. The results
  of changes have `rejected_changes` if files of the server were edited without the tools in
  the last 24 hours.
- `overwrote` in the result of a change means that another device changed the note at the same
  moment, and that this version was replaced. It is in the version history of the note in
  Obsidian. For `append_to_note` and `edit_note`, the server first tries to make the change again
  on top of that version, and then says `merged_with_concurrent_change`.
- A key that was used over REST is refused by the tools, and the reverse.
- With an `idempotency_key`, the same call can be repeated after an unknown outcome. It is refused
  if the note was changed since and it cannot be told whether the first call was stored, and also
  if the key cannot be recorded. Nothing is changed then.
- No tool leaves a note that is empty or has nothing but whitespace.
- `read_note` shows PNG, JPEG, GIF and WebP images of up to 2 MiB. For larger ones, and other files
  that are not text, it returns only the type, size and version. That a file is not text can also
  follow from its extension, such as `.pdf`.
- `read_note` does not read files of more than 8 MiB. It returns the size and version, and says so.
- The tools do not say where files are on the disk, also not with `--mirror`.
- Only REST can leave an empty file, and search in other files than Markdown or in dot folders.

## Access

- With `--read-only`, the tools that change something do not exist. With `--write-path`, their
  descriptions name the folders in which changes are possible, and others are refused.
- A request with an `Origin` header, as browsers send it, is only accepted from a page of this
  machine: `localhost` or a loopback address. Others get `403`.
- A request that arrives at a loopback address must also have a loopback name in its `Host`
  header. A reverse proxy on the same machine has to set that header, for example to
  `127.0.0.1:27123`.
- Requests can have at most 64 MiB.
