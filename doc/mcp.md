# MCP server: the notes as tools for agents

`ob1 api` is also a server for the [Model Context Protocol](https://modelcontextprotocol.io).
An agent gets typed tools, such as `read_note` and `edit_note`, and does not have to build
requests with `curl`. The tools work on the same mirror, with the same checks, as the
[REST API](safe-notes-api-agent-guide.md), which stays for scripts.

It is always on, at `/mcp` of the address given with `--listen`. The transport is Streamable
HTTP, without sessions. There is no stdio transport.

## Connecting an agent

An agent needs the URL, such as `http://127.0.0.1:27123/mcp`, and the token of the REST API
in the header `Authorization: Bearer <token>` of every request.
[`running-as-a-service.md`](running-as-a-service.md#giving-an-agent-the-token) says how to
hand over the token. In the examples it is in the environment variable `OB1_SAFE_NOTES_TOKEN`.

Many clients read a JSON file like this one. The names of the fields differ:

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
- A result has a line `Sync state: ...` whenever the local copy is not up to date. The results
  of changes have `rejected_changes` if files were edited directly in the mirror folder in
  the last 24 hours.
- For a file that is not text, `read_note` returns only its size and version, and with
  `--mirror` where it is in the mirror folder.
- Only REST can empty a note, and search in other files than Markdown or in dot folders.

## Access

- With `--read-only`, the tools that change something do not exist. With `--write-path`, their
  descriptions name the folders in which changes are possible, and others are refused.
- A request with an `Origin` header, as browsers send it, is only accepted from a page of this
  machine: `localhost` or a loopback address. Others get `403`.
- A request that arrives at a loopback address must also have a loopback name in its `Host`
  header. A reverse proxy on the same machine has to set that header, for example to
  `127.0.0.1:27123`.
- Requests can have at most 64 MiB.
