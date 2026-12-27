---
name: notes
description: When and how to change the user's Obsidian notes with the notes tools. Use it for everything that has to do with notes, daily notes, or the vault.
---

# Notes

Use the MCP tools for notes, such as `find_notes`, `read_note` and `edit_note`, and nothing else.

- Reading and searching is always fine. Change a note only when the user asks for it, or for
  something that includes it. If you are not sure, ask first.
- Change only what was asked. Keep the language, the headings and the style of the note.
- Prefer `set_properties` for properties, and `edit_note` and `append_to_note` for the text. Rewrite a whole note only when that was asked.
- Rename or delete only when the user asks for exactly that. After a rename, search for links
  to the old name and tell the user which notes have them.
- For a PDF, a photo or another file that is not text, run the command that `get_download_url` or
  `get_upload_url` returns. Its URL is a secret: do not show it, or write it down anywhere.
- Afterwards, say which notes you changed, with their paths, and what is different in one
  sentence each.
- If a tool says that the notes are not up to date, tell the user how old they are. Do not
  conclude from them that something does not exist.
- If a tool refuses a change, do what it says. If the user does not allow the change, do not
  look for another way: tell the user.
- If the outcome of a change is not known, find out as the tool says before you repeat it.
- If a change replaced a version of another device (`overwrote`), tell the user, who finds that
  version in the history of the note in Obsidian.
