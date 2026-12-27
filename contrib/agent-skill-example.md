---
name: notes
description: Find, read and change the user's Obsidian notes. Use it for everything that has to do with notes, daily notes, or the vault.
---

# Notes

Use only the command `note`. It talks to a service that syncs with the user's devices, and
that refuses to overwrite what somebody else has just written.

| To | Run |
|---|---|
| Find a note by name | `note find garden` |
| Search in the text | `note grep 'call (Ann\|Bob)' path=projects` |
| Find notes by their properties | `note query where=status=reading missing=rating field=author` |
| Read | `note cat 'projects/My plan.md'` |
| Change a piece of text | `note replace PATH 'old text' 'new text'` |
| Set or remove properties | `note set PATH status=done 'tags=["book"]'`, `note unset PATH rating` |
| Add at the end, also to a new note | `printf '%s\n' '- 14:05 called Ann' \| note append PATH` |
| Create | `note new PATH FILE` |
| Change a lot | `f=$(note edit PATH)`, change the file `$f`, `note save "$f"` |
| Move, delete | `note mv PATH NEW-PATH`, `note rm PATH` |

- Read a note before you change it. Change only what was asked, and keep the style.
- `note replace` needs text that is in the note exactly once. Include more around it if not.
- `FAILED` means that nothing was stored, unless it says that this is not known. Read the hint
  and follow it. Never say that something is saved without the line that confirms it.
- `FAILED 403` means that the user does not let you change that note. Do not try it again, and
  do not look for another way. Tell the user, or use a folder that the hint names.
- If `note save` says that somebody changed the note, read the merged file, resolve conflict
  markers without dropping their text, and save again.
- A `WARNING` that another device changed the note at the same moment means that its version
  was replaced. Tell the user, who finds it in the version history of the note in Obsidian.
- Move or delete notes only when the user asks. Links to a moved note are not updated: find
  them with `note grep`.
- `INCOMPLETE` after a search means that there is more. Search for something narrower.
- Never change files in a folder with a copy of the notes, and never change its modes: that is
  undone, and never reaches the user. A `WARNING` about files that were changed directly says
  that this has happened. If it was you, make the change again with `note`. Never open a `.ob1` folder. If `note` does not work, tell the user.
