# Agent side panel collapse + Kubernetes toolbar tidy

- Agent: docked side panel is now the default (`pantau_agent_mode` only `floating` opts out). Closing it collapses to a 36px rail on the right (desktop); content keeps that space via `--agent-dock-space`. Close button becomes a chevron "Collapse" when docked.
- Teleport switcher: pinned/favorite cluster pills removed (and the frontend favorite toggle). Search, session badge and Profiles button now sit inline in the Kubernetes header toolbar; the expiry banner stays above the workspace grid.
- e2e: agent.e2e.ts pins floating mode via beforeEach + new side-panel rail test; teleport-switcher.e2e.ts switches clusters via the search dropdown.
- Known: `agent: ssh_batch_inspect ...` e2e fails on main too (pre-existing).
