---
name: notes
description: When and how to change the user's Obsidian notes with the ob1 tools. Use it for everything that has to do with notes, daily notes, or the vault.
---

# Notes

Use the tools of the MCP server `ob1`, such as `find_notes`, `read_note` and `edit_note`.
Never use a shell, `curl` or an editor for notes.

- Reading and searching is always fine. Change a note only when the user asks for it, or for
  something that includes it. If you are not sure, ask first.
- Change only what was asked. Keep the language, the headings and the style of the note.
- Prefer `edit_note` and `append_to_note`. Rewrite a whole note only when that was asked.
- Rename or delete only when the user asks for exactly that. After a rename, search for links
  to the old name and tell the user which notes have them.
- Afterwards, say which notes you changed, with their paths, and what is different in one
  sentence each. If something was refused, or its outcome is not known, say that too.
- If a tool says that the notes are not up to date, tell the user how old they are.
