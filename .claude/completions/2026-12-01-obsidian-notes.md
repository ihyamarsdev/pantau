# Notes (Obsidian vault) feature — 2026-12-01

- Backend: `internal/web/obsidian.go` (CLI runner, vault resolve, path safety, read/write),
  `internal/web/handlers_obsidian.go` (`/api/obsidian/*`: vaults, tree, note, meta, raw, folder, move, delete, search, daily, import).
- Agent: `internal/web/agent_tools_notes.go` — `notes_search`, `notes_read`, `notes_list`, `notes_write` (append/overwrite of an existing note is gated); documented in `agent_soul.md`; `notes_write` is mutating-safe in `agent_risk.go`.
- UI: `internal/web/static/app/notes/` (bundle `/app/notes.js|css`), side-nav item `navItemNotes`, section `sectionNotes`.
- Uses the official `obsidian` CLI (1.12+, app running). CLI quirks: exits 0 with `Error:` on stdout; unknown `vault=` silently targets the active vault (we validate against `vaults verbose`); empty results are sentences, not `[]`.
- Bodies are written straight to the vault folder (CLI `content=` cannot carry arbitrary bytes); file moves/deletes go through the CLI so links update and trash is used; folders are renamed on disk / moved to `.trash`.
- In Docker the CLI reaches a headless Obsidian in the `obsidian` compose service (see below).
- Tests: `internal/web/obsidian_test.go` (fake CLI script).

## Docker (same day)
- Dockerfile stage `obsidian` (debian-slim + Obsidian tarball, SHA-256 pinned per arch, Xvfb) runs the app headless as compose service `obsidian`; the Alpine pantau image cannot run Electron.
- `docker/obsidian/bridge.sh` (socat, port 27124, not published) runs whitelisted CLI commands; `docker/obsidian/client.sh` is `/usr/local/bin/obsidian` in the pantau image.
- Both services mount `${OBSIDIAN_VAULT:-./vault}` at `/vault` (same path: Pantau writes note files directly).
- Real CLI quirk: `move` does not create the destination folder; the handler creates it first.
- UI look follows the Border theme (Akifyss/obsidian-border, MIT): dark palette scoped to `#notesRoot` in `00-notes.css`; reading view is the default (persisted as `view`).
