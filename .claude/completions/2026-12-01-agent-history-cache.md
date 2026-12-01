# Agent: cache prompt untuk riwayat + log cached_size

- `agent_llm.go` body(): cache_control pada blok terakhir messages (breakpoint ke-3, setelah tools & system), jadi tiap step multi-step turn hanya bayar penuh untuk tambahan baru.
- `llmResult.CachedTokens`: Anthropic `cache_read_input_tokens`, OpenAI `prompt_tokens_details.cached_tokens`; dicatat sebagai `cached_size` di log "model call finished".
- Test: assertion di TestLLMAnthropicToolCallRequestAndStream.
- Belum: shrinkOldToolResults masih memotong bertahap (merusak prefix cache), konteks dinamis masih di system prompt.
- Catatan: TestAgentSoulMentionsEveryTool sudah gagal sebelum perubahan ini (tool kube_manifest* belum disebut di agent_soul.md).

## Lanjutan (hari yang sama)
- `shrinkOldToolResults`: titik potong bergerak per kelipatan agentStaleKeep (4), bukan tiap hasil baru → prefix cache stabil di antaranya. 4–7 hasil terbaru tetap utuh.
- Memory/fingerprint/knowledge pindah dari system prompt ke `llmMessage.Context` pada pesan user (in-memory saja, tidak disimpan ke DB). System prompt = SOUL + skill domain + custom skills → stabil antar-turn.
- `agent_soul.md`: tambah kube_manifests, kube_manifest_save, kube_manifest_exec, kube_export_workloads → TestAgentSoulMentionsEveryTool lulus.
- Masih gagal (sudah gagal sebelum perubahan): TestFindToolsRanksClusterSummariesFirst/workload — kube_export_workloads menyalip kube_workload_summary untuk query "workload".
