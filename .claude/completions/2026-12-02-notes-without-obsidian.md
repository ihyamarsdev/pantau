# Notes without the Obsidian CLI

- Decision record: `docs/adr/0092-notes-without-obsidian-cli.md`. Branch `feat/notes-native` (on top of `feat/shortcuts-ux-revamp`).
- Backend: `internal/web/notes.go` (vault registry in setting `notes_vaults`, `vaultWalk`, parsing, `noteIndex`, search, `noteMove` link rewrite, trash, mtime) and `handlers_notes.go` (`/api/notes/*`, was `/api/obsidian/*`). `SetNotesDataDir` is called from `main.go`.
- Frontend: `app/notes/00-notes.js` (vault menu + add form, save conflict dialog via `showConfirm` extra button), `app/agent/00-agent.js` (endpoint, prompts).
- Removed: `docker/obsidian/`, the `obsidian` compose service and Dockerfile stage, `socat` from the runtime image.
- Link resolution exists twice on purpose: `noteIndex.resolve` (Go) and `resolve()` (JS). Change both together.
- Tests: `internal/web/notes_test.go`, `e2e/tests/notes.e2e.ts`.
- Not covered by a test: the conflict dialog in the browser (the 409 is covered in Go), Make default / Remove vault in the browser (covered through the handler).
- Known, not from this change: `TestFindToolsRanksClusterSummariesFirst/workload` fails on the base commit too; `make sec` reports G703 on the vault file paths (8 now, 7 before; the G702 from running the CLI is gone).
- Decided against: an index, a file watcher, reading Obsidian's settings, auto-import of Obsidian's vault list, a trash UI, graph view.
