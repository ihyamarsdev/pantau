# Agent context for Notes/Secrets/Repos + @ mentions

- Agent panel now detects `notes`, `secrets`, `repos` pages (own pill + chips) instead of falling back to Fleet.
- New thread scope types `notes|secrets|repos` (store.AgentScopeTypes, agentScopeFor); domain routing: secrets→automation, notes→core.
- `@` in the agent input opens a picker (hosts, clusters, notes, repos, vault secret keys) inserting `@kind:name`; agent_soul.md explains the syntax.
- Notes exposes `Notes.state()` for the panel.
