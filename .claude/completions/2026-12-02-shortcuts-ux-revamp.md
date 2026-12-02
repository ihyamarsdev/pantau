# Shortcuts section UX revamp

- Frontend only (`app/shortcuts/00-shortcuts.js`, `app/palette/00-palette.js`, `app/domains/00-domains.css`); `/api/shortcuts`, the `shortcut` struct and `/shortcut-login/<id>` are unchanged.
- Filter box (name, host, group; `/` focus, Enter opens first match, Esc clears; reset on every open of the section). `render()` draws the header, `renderBody()` the tiles, so the box keeps focus.
- Tile actions moved to one `⋮` menu built with `dockerFloatingMenu`: Edit, Move left/right (swap with the neighbour of the same group, then the existing whole-list PUT), Copy address, Delete. Move is hidden while filtering.
- Group headings fold (`localStorage` `pantau_sc_collapsed`) and show a count; a filter shows folded groups.
- Command Palette lists shortcuts for a typed query only (`EXT.shortcuts`, 15s cache like the other sources).
- e2e: `shortcuts.e2e.ts` and `shortcuts-login.e2e.ts` open the menu instead of `[data-sc-edit]`/`[data-sc-del]`; new test for filter, fold, move and palette.
- Not covered by a test: the `/` key, Enter in the filter, Copy address.
- Decided against: drag and drop, pin/favorite, custom icon/color/description (need new fields), a new ADR.
