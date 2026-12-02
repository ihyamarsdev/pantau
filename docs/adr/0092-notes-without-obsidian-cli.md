# 0092. Notes without the Obsidian CLI (native Markdown vaults)

Notes used to be an Obsidian vault driven by the official `obsidian` CLI. They are now plain Markdown folders that
Pantau lists, searches and links by itself. The file format is unchanged.

## Context

1. **The CLI only works while the Obsidian desktop app runs.** On a server that meant a headless Electron app: the
   Docker setup carried a second Debian image with Xvfb, GTK and a socat bridge just so `obsidian files` could answer.
   With the app closed, Notes showed "Obsidian CLI unavailable".
2. **Pantau already owned the note bodies.** The CLI's `content=` argument cannot carry arbitrary bytes, so notes were
   read and written straight on disk. The CLI was only used for nine lookups: vaults, files, folders, search,
   backlinks, links, outline, tags, and the link-updating move, trash and daily note path.
3. **The agent depended on it too.** `notes_search`, `notes_read` and `notes_list` failed whenever the app was closed.

## Decision

1. **A vault is a name and an absolute folder, stored in the `notes_vaults` setting** (JSON list; the first entry is
   the default). With an empty list Pantau creates the vault `notes` in `<data>/notes`. Vaults are added, made default
   and removed from the vault menu on the Notes page; removing never deletes files.
2. **A vault folder must exist and be writable, and may not be `/`, the home folder itself, or a folder that contains
   Pantau's data directory.** There is no allowlist of roots: an operator already has a terminal and a file manager
   on every host, so the three refusals only stop a typo from exposing the database and secrets.
3. **Everything is computed by scanning the folder on request, with no index.** One `filepath.WalkDir` lists the
   vault; search, backlinks and a move read each `.md` file up to 8 MB. Entries that start with a dot (`.trash`,
   `.git`, another app's config folder) and symlinks are never listed and cannot be addressed.
4. **Link resolution is the same in Go and in the browser** (`noteIndex.resolve` in `notes.go`, `resolve()` in
   `00-notes.js`): a path from the vault root, a path relative to the linking note, then the file name alone, first
   in path order.
5. **A move rewrites wikilinks so each one reaches the file it reached before.** Links are resolved before the
   rename; afterwards a link is rewritten only if it would no longer reach the same file, or if it was written as a
   path that is no longer correct. `[[a]]`, `[[a|alias]]`, `[[a#heading]]` and `![[a]]` are handled, a folder move
   included; links inside code and plain Markdown links `[text](a.md)` are left alone. Each changed note is replaced
   through a temp file and a rename.
6. **Search is a subset of Obsidian's**: terms are ANDed and case-insensitive; plain words and `"exact phrases"`
   match the text or the path, `tag:#name` matches a tag and its nested tags, `path:` the folder, `file:` the name.
   Regex, `line:`, `section:`, `OR` and negation are not supported.
7. **Tags and outline**: tags come from frontmatter `tags`/`tag` (list or string) and inline `#tags`; the outline
   from ATX headings. Fenced code and inline code are ignored. Setext headings are not headings here.
8. **A save is refused when the file changed on disk since the editor loaded it** (HTTP 409). The editor sends the
   modification time it loaded and asks the operator whether to overwrite or load the version on disk. The same
   folder can still be edited by another app, so a silent overwrite would lose text. There is no file watcher.
9. **Delete moves to `.trash/` in the vault** (`name 1.md` when the name is taken); the daily note is
   `YYYY-MM-DD.md` in the vault root, by the server's local date.
10. **The API moved from `/api/obsidian/*` to `/api/notes/*`**, with no alias for the old paths (the only callers were
    Pantau's own pages), and the `obsidian` Docker service, image stage and bridge scripts are removed.

## Consequences

- Notes and the agent's notes tools work on any server, with no desktop app and a smaller Docker setup.
- **Upgrade step:** a vault that came from Obsidian is not listed any more. Add its folder once from the vault menu
  (in Docker: the folder mounted at `/vault`) and make it the default if the agent should use it.
- A scan costs time proportional to the vault size on every search, backlink list and move. This is fine for a few
  thousand notes; an index is the upgrade path if it becomes slow.
- Obsidian settings are not read: a custom daily note folder or format, and the "new link format" preference, do not
  apply. Graph view, canvas, plugins and templates are not provided.
- Two apps may still write the same note between the check and the write of a save; the window is a few
  milliseconds and the loser's text is still in its own editor.
