# 2026-12-01 — kube_compare_repo (GitOps drift in one call)

**Why:** the agent took ~75 tool calls and two "lanjut" (25-step limit) to answer "does cluster X match repo Y",
pairing repo_read_file with kube_describe by hand and looping find_tools for an ArgoCD tool that does not exist.

**Done**
- `internal/inspector/kube.go`: `KubeGetJSON(hostID, kinds, ns)` — `kc get <kinds> -o json` through the normal kube
  runner (registered clusters, SSH hosts, Teleport), kinds validated by regex.
- `internal/web/agent_tools_kube_compare.go`: tool `kube_compare_repo` (read-only, kubernetes domain, find_tools
  keywords drift/gitops/argocd/...). Renders every kustomization under `path` with local `kubectl kustomize`,
  fetches live objects per namespace, subset-diffs (fields set in Git only; named lists matched by name; quantities
  normalised under resources), reports in_sync / drift / missing_live / only_live. Secrets never fetched.
- `agent_soul.md`: search `find_tools` once per need; use `kube_compare_repo` for cluster-vs-repo questions.
- Tests: `agent_tools_kube_compare_test.go`.

**Findings, not changed**
- The HTTP 400 "messages wajib diisi" after "lanjut" is not Pantau: both request builders always send a non-empty
  messages array and the same history succeeded on retry. Model `mahiru` is a combo on the LLM gateway; an upstream
  in that combo returned it.
- FIXED: `handlers_kube_manifests.go:279` joined `s.reposDir` with the already-absolute `repo.Dir`, so Git-sourced
  saved manifests resolved to `<repos>/<repos>/...`. Now uses `repo.Dir`; regression test
  TestBuildManifestExecRequestUsesAbsoluteRepoDir (fails on the old line).
- Pre-existing failing tests on HEAD: TestAgentSoulMentionsEveryTool (kube_export_workloads, kube_manifest*),
  TestFindToolsRanksClusterSummariesFirst/workload.

**Not verified:** a live run against a cluster (needs the container rebuilt). All 32 kustomizations of
kubernetes-manifest-staging render in the running container.
