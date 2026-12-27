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
    # tools: {include: [find_notes, search_notes, query_notes, read_note, notes_status]}   # register only these
    # trust: untrusted   # ask the user before every tool call that is not marked read-only
```

This is taken from the configuration reference of Hermes Agent, and was checked against the
logic of its client: a test sends the same requests. It was not tried with a live connection.
The five tools in the comment are marked read-only. `get_download_url` is too.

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
| `find_notes` | `regexp`, `folder`, `glob`, `sizes` | Paths of files and folders, with the size of files other than `.md`, or with `sizes` of all files. The Go regular expression ignores letter case, and so does `glob`, which only finds files. At most 200. |
| `search_notes` | `query`, `fixed`, `folder`, `glob`, `context`, `limit` | Lines of Markdown notes that match a Rust regular expression, or with `fixed` a literal text. |
| `query_notes` | `folder`, `glob`, `where`, `not`, `has`, `missing`, `fields`, `limit` | The `.md` notes whose properties (YAML frontmatter) match all conditions, with these properties. The rules are in the [specification](../spec/safe-notes-api.md#get-apiproperties). At most 48 KiB. |
| `read_note` | `path`, `offset`, `limit` | The text and its `version`. At most 2000 lines or 64 KiB at once. |
| `append_to_note` | `path`, `text`, `must_exist`, `idempotency_key` | Adds text on a new line at the end. Creates the note unless `must_exist` is set. |
| `edit_note` | `path`, `old`, `new`, `idempotency_key` | Replaces `old`, which must be in the note exactly once. |
| `set_properties` | `path`, `set`, `remove` | Sets or removes properties, and leaves the rest of the note byte for byte. See [below](#properties). |
| `create_note` | `path`, `text` | Never replaces an existing note. |
| `replace_note` | `path`, `text`, `version` | Replaces the whole text, if the note still has that version. |
| `rename_note` | `from`, `to`, `version` | Renames or moves one file. Links in other notes are not changed. |
| `delete_note` | `path`, `version` | Deletes a file, or without `version` an empty folder. |
| `get_download_url` | `paths`, `folder`, `glob`, `separate`, `to` | A `curl` command that downloads files as they are, see [below](#files-that-are-not-text). |
| `get_upload_url` | `path`, `version`, `local_file` | A `curl` command that stores one local file. Without `version`, it never replaces a file. |
| `notes_status` | | State of the synchronization, write limit, rejected changes. |

- Every result is text, and has all there is to say, also for the transfer of files. Values to copy
  have a line of their own, such as `version: ...`, `url: ...` and `command: ...`. There is no
  structured content and no output schema, because some clients show the agent only that, and others only the text.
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
- The result of a call that is repeated with its `idempotency_key` has the version of the first call.
- A key that was used over REST is refused by the tools, and the reverse.
- With an `idempotency_key`, the same call can be repeated after an unknown outcome. It is refused
  if the note was changed since and it cannot be told whether the first call was stored, and also
  if the key cannot be recorded. Nothing is changed then.
- No tool leaves a note that is empty or has nothing but whitespace.
- `read_note` shows PNG, JPEG, GIF and WebP images of up to 2 MiB. For larger ones, and other files
  that are not text, it returns only the type, size and version, and names `get_download_url`. That a file is not
  text can also follow from its extension, such as `.pdf`.
- `read_note` does not read files of more than 8 MiB. It returns the size and version, and names `get_download_url`.
- The tools do not say where files are on the disk, also not with `--mirror`.
- Only REST can leave an empty file, and search in other files than Markdown or in dot folders.

## Properties

`set_properties` never writes the frontmatter anew. It replaces only the values that change:

- The order, comments, blank lines, line ends, quotes and the form of lists stay. A new property comes last.
- Repeating a call is safe. If everything is as asked, it stores nothing and says so.
- It refuses, and changes nothing, if the property has properties of its own, has a value on several lines, is a list
  with more than simple values, or is there twice, and if the frontmatter has YAML anchors, aliases or errors. `edit_note` can
  change these.
- Before it stores the note, it reads the result again and compares it with the old text.
- **Obsidian itself does not promise the same**: when somebody later changes a property in its Properties editor, it may
  write all of the frontmatter anew, in its own format.

All rules are in the [specification](../spec/safe-notes-api.md#post-apiproperties).

## Files that are not text

An agent cannot read a PDF with `read_note`, or store a photo with `create_note`. For that,
`get_download_url` and `get_upload_url` return a command such as

```sh
curl -fsS -o 'report.pdf' 'http://127.0.0.1:27123/transfer/<token>/report.pdf'
curl -sS --fail-with-body -T 'photo.jpg' 'http://127.0.0.1:27123/transfer/<token>/photo.jpg'
```

The agent runs it, so the bytes do not go through the model. **It needs a shell with `curl`**
(7.76 or later for uploads), `tar` for archives, and access to the port of the API from that
shell. An agent in a sandbox without network can use all other tools, but not these.

- The token in the URL is random and only good for this. The token of the API stays in the
  settings of the MCP client. A URL works for 10 minutes and until the API restarts. Whoever has it
  can use it, so the results tell the agent to keep it secret. It is in no log. At most 100 URLs
  work at the same time.
- **Download**: the URL of one file is for the version that the result names, and can be used
  again. If the file has changed or is gone, the agent has to ask for a new URL. The API compares
  what it sends with the hash of the file, and breaks the connection off if that differs. Parts of a
  file (`Range`) are not possible.
- **Several files**: `paths` is a list, and `folder` means everything in a folder at any depth,
  with `/` for the whole vault. `glob` narrows `folder`, and finds the same as in `find_notes`.
  `*.pdf` is for names, a pattern with a slash such as `photos/2026/**` for whole paths in the vault, and
  a leading `!` for all other files. The URL then returns an uncompressed tar archive, and the command
  unpacks it to `notes-copy`. The list of files stays as it was in the call, and each has the version of
  the moment of the download. At most 1000 files and 256 MiB: for more, the tool says how much it is.
  With `separate`, there is a URL and a command for each file instead, for at most 20.
  Two files whose paths only differ in letter case or in the Unicode form of a letter cannot be in one
  archive, because one would replace the other on many systems. `separate` stores each under a name of its own.
- **Local names**: with `to`, the command stores the download there: a file name for one file in `paths`, else a
  folder. In a folder, an archive keeps the paths of the vault. With `local_file`, the command for an upload has the name of that
  file. Without it, the command has the name in the vault, and the agent puts its own file there. Both are
  only for the command: the server never looks at such a file. They are quoted, so a shell runs nothing in them. A leading
  `~/` is the home folder. The commands for downloads replace local files that have the same names.
- **Upload**: one file for each URL, of at most 64 MiB, and not empty. The checks are those of all other
  changes. The URL works for one upload that was stored, or whose outcome is not known. After a
  refusal, which changes nothing, it can be used again.
- A file that the server has not downloaded itself yet is refused, also if it is one of several. The
  error names such files, up to ten of them, and says when to try again.
- What is downloaded is a copy. A change to it does not reach the vault.
- At most two transfers run at the same time. Another one waits for 5 seconds, and then gets `503`.

The URL has the IP address and port at which the MCP request arrived, and never a name from that
request. If the address in the MCP settings has another port or IP address, such as with a tunnel
to another local port or in a container behind NAT, the two tools refuse. With an SSH tunnel, use
the same port on both sides. Behind a reverse proxy that sets the `Host` header to the address of
the API, the URL only works on the machine of the API. The connection is plain HTTP, as for the API itself.

## Access

- With `--read-only`, the tools that change something do not exist. With `--write-path`, their
  descriptions name the folders in which changes are possible, and others are refused.
- A request with an `Origin` header, as browsers send it, is only accepted from a page of this
  machine: `localhost` or a loopback address. Others get `403`.
- A request that arrives at a loopback address must also have a loopback name in its `Host`
  header. A reverse proxy on the same machine has to set that header, for example to
  `127.0.0.1:27123`.
- Requests below `/transfer/` need no `Authorization` header, but the token in their URL.
- Requests can have at most 64 MiB.
