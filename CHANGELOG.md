# Changelog

## v0.4.4-kimi.7 — 2026-12-26 (karlorz fork, development; default-off diagnostics + Kimi-scoped candidate guards)

- Adds three default-off `cpa-apply-patch` flags, all gated strictly to the Kimi request path (`enabled` && `backend_kimi` && `ToFormat` in `openai-response`/`kimi` && `isKimiModel` on requested/exec/body model):
  - `kimi400_manifest` (default `false`): emits one compact stderr JSON line (`[cpa-apply-patch] kimi400_manifest {...}`) with post-plugin field paths, allowlisted structural type tags, counts, byte sizes, `call_id` presence states, reasoning `encrypted_content` presence states, pairing counts + sequence SHA-256 hash, and tool schema hashes. Never logs prompt text, descriptions, tool arguments/input/output values, tool names, raw `call_id`, headers, or auth metadata. Emits only on Kimi scope (zero manifest on GPT/Claude/xAI or non-Kimi `openai-response` models).
  - `kimi_reasoning_input_compat` (default `false`): removes `encrypted_content` (provider-foreign ciphertext omitted from Kimi `ResponsesReasoningItem` input schema) and explicit `null` `content` from `input` `type=reasoning` items on Kimi only, preserving `summary` and non-null `content` verbatim.
  - `kimi_agent_message_content_compat` (default `false`): on Kimi only, pre-flattens `agent_message` to `user` `message` keeping only Kimi-valid `ResponsesInputContentPart` parts (`input_text`/`input_image`, with `output_text` text mapped to `input_text`), preserving all readable text verbatim and never forwarding `type=encrypted_content` content parts. Non-Kimi paths keep `agentMessageAsUser` unchanged.
- Preserves `apply_patch`/`exec` custom-tool bridging, passthrough `custom_tool_call` restoration, `agent_message` flattening on non-Kimi routes, and `repair_orphan_tool_outputs` behavior. `registry.json` unchanged; no tag/release.

### 2026-12-26 follow-up — live ablation, one real Codex CLI fallback turn, and risk docs (docs + scoped test-only regression cases; production Go code unchanged from `531935b`)

- **No binary/deploy/version change**: deployed binary remains commit `531935b14598af3bdfe1a890ad4532e762a5b2ea` (`0.4.4-kimi.7`), `.so` sha256 `e212444b784a4e499a3e57871ea9c3786855140dd1862302bda3c7aa722f1484`. This follow-up changes only `README.md`, `CHANGELOG.md`, `configs/cpa-config.example.yaml`, and adds one test-only function `TestKimi400AgentMessageContentCompatEdgeCases` in `kimi400_test.go` (pinning label-only placeholder suppression when `author`/`recipient` present, `input_image`/`output_text` filtering, missing-`content` fail-through, and non-Kimi flag-off parity on the edge body). `main.go` and `kimi400.go` are byte-identical. No `.so` rebuild deploy, tag, release, `registry.json` change, or PR is made.
- **Live production configuration retained (verified by Chief `2A83F4E6` and coordinator `51bdaeb9`)**: `kimi_agent_message_content_compat: true` literal (B ON), `kimi_reasoning_input_compat: false` literal (A OFF), `kimi400_manifest: false` literal (manifest OFF), `repair_orphan_tool_outputs: true`, `routing.retry.request-retry: 0`, `enabled: true`, `backend_kimi: true`. `config.yaml` sha256 `7af65fa0c86e8200f5137e7aab1d2f0f2c8b37820a81173a12cc90f4590e3c0b`, container PID `2336074` healthy with `RestartCount=0`, other four plugin `.so` hashes unchanged. Overnight live budget closed at 4/4 live and 4/4 upstream requests (0 remaining); its receipts remain attached on item #202 (`call4` receipt sha256 `33a11b8df05012c0e2050a5d3403b1327551f3f58d2fbde44a03e6c42debc570`).
- **Direct-lane 2×2 ablation conclusion on exact L1 fixture** (fixture sha256 `3b16d984617098e28e5489e64466e3ef5e0a4b06b847db3ef84610deefddd9fd`, direct loopback `127.0.0.1:8317/v1/responses`): flag B (`kimi_agent_message_content_compat`) is necessary and sufficient among `{A,B}` on this fixture. `B=false` gave generic HTTP 400 `{"message":"Invalid request Error","type":"invalid_request_error"}` at both A absent/false (L1, manifest-only) and A=`true` (Call 2); `B=true` gave HTTP 200, `model="k3.1-pro"`, literal `status="completed"`, `incomplete_details=null`, and exact marker `KIMI400_L1_OK` (text len 13) at both A=`true` (Call 3) and A=`false` literal (Call 4). Flag A is unneeded; with A OFF, `reasoning.encrypted_content` goes upstream intact.
- **Active tradeoff and context-loss risk (documented in README)**: flag B is lossy for opaque `agent_message` payloads. On Kimi `agent_message` conversion it omits non-text parts (`type:"encrypted_content"` ciphertext parts, unreadable by Kimi without OpenAI keys) while keeping readable `input_text` (and `output_text`→`input_text`) verbatim, valid `input_image` URLs (`detail` allowlisted), the `From...to` label, and non-`agent_message` tool history. Any semantics existing only inside the omitted ciphertext are invisible and may be lost (invisible semantic context loss is possible; never lossless). Placeholder `[non-text agent content omitted]` appears **only** when `len(parts)==0` — so a pure-encrypted `agent_message` **with** `author`/`recipient` yields **only** the label text with no placeholder. Same-provider OpenAI routes are unaffected (original ciphertext forwarded verbatim; foreign fake ciphertext caused OpenAI 400 hydration failure on ch18). Switching back to OpenAI re-sends original rollout ciphertext items, with unverified switch-back acceptance of Kimi-turn items and asymmetric visibility (OpenAI may later read ciphertext Kimi never saw). `function_call_output` encrypted content parts (`FunctionCallOutputContentItem::EncryptedContent` exists in Codex 0.177.3 binary) are not filtered by flag B (untested residual shape).
- **Upstream practice and motive boundaries**: official OpenAI docs/OpenAPI document `ReasoningItem.encrypted_content` for `store=false` / ZDR stateless replay continuity (`reasoning` guide, deployment checklist, OpenAPI `ReasoningItem`); flag A (which would strip it) stays OFF. Codex `0.177.3` binary strings show a separate `ResponseItem::AgentMessage` type with `AgentMessageInputContent` variants `InputText` and `EncryptedContent` (and `FunctionCallOutputContentItem::EncryptedContent`); `agent_message` did not appear among top-level `InputItem` or 28 named `OutputItem` members in Context7's public OpenAPI result (nested `Item` union not expanded). No maintainer statement was found explaining the specific motive for `agent_message` ciphertext; none is asserted. Legacy `agentMessageAsUser` motivation is documented by fork commit `68004389521e81a766448899b20715a5e5ca1789` (`flatten MultiAgentV2 agent_message items so parent continuation after spawn_agent does not 400`). Live OpenAI behavior proved server-side hydration/decryption verification of `agent_message` ciphertext (400 `encrypted content hydration failed` on invalid ciphertext).
- **New bounded real-client acceptance under handoff `msg_059b9a5bdc0e` (exactly ONE local Codex CLI `0.177.3` invocation, 2026-12-26T03:16:01Z, fresh private temp `CODEX_HOME`, env-only bearer, `request_max_retries=0`, `stream_max_retries=0`, `read-only`, `approval_policy=never`, 14 `--disable` tool/feature flags, 0 MCP, 180 s hard bound — stopped after this single invocation)**:
  - `max_output_tokens=512` was **not enforceable** by Codex `0.177.3` (`--strict-config` rejected `model_max_output_tokens` and `max_output_tokens`; `model_catalog_json` override left wire `max_output_tokens` absent in offline loopback precheck). Applied the handoff's "output cap 512 if enforceable" clause with omission disclosed; observed `output_tokens` was 122 (not an enforced cap).
  - Outcome: exit `0` in `8393.3 ms` (`timed_out=false`), CLI `turn.completed=1`, `turn.failed=0`, terminal `error=null`, `stderr_bytes=0`, 0 tool executions (`tool_execution_item_count=0`), 0 `kimi400_manifest` lines. Final assistant text `"VISCTX_FEF936F361"` (17 chars) exactly matches the earlier user-turn visible context marker (`exact after strip=true`).
  - Route and attempts: single New API `request_id` `202612260316018850896488268d9d6k5gbfeHk`, CLI `thread_id` `66fdf233-4506-4fdf-b16c-2d5625828b1e`. Natural New API internal failover `use_channel=["18","71"]` — **2** gateway/CPA upstream attempts (≤ 4 bound), **ch72 (`kr01`) touched = false (0)**. Independent classes: **streaming = true** (PG `is_stream=true` on both rows, `"is_stream":true`, `stream ended: reason=eof`), **ch71 reached = true**, **actual Kimi reached = true** (ch71 PG consume row tokens match CLI usage + CPA `kimi` OAuth model logs), **terminal marker = exact match true**.
  - Attempt 1 (ch18, `model="gpt-6.1-sol"` unchanged, CPA **`codex` OAuth** via Codex WS stream): HTTP **400** (`PG logs` `type=5` error row `id=884945`, `use_time_s=0`, tokens `0/0`); exact upstream error `status_code=400, The encrypted content for item am_syn_66fdf233 could not be verified. Reason: encrypted content hydration failed: Encrypted content could not be decrypted or parsed.` — OpenAI rejected the fake ciphertext inside our `agent_message` item `am_syn_...`.
  - Attempt 2 (ch71, `model_mapping` `gpt-6.1-sol` → `kimi-k3.1-pro(max)`, CPA **`kimi` OAuth**, upstream model `k3.1-pro` via `KimiExecutor` source `normalizeKimiUpstreamModel`): HTTP **200** (`PG logs` `type=2` consume row `id=884946`, `use_time_s=8`, `prompt_tokens=7612`, `completion_tokens=122`, `quota=29460`; gateway Gin `200`; gateway billing log `预扣费后补扣费：＄0.058920`, `funding=wallet` on pre-check line — literal gateway accounting record). Upstream `max_output_tokens` absent (client omitted and `KimiExecutor` does not add one). Response `model` in `codex exec --json` events is not reported by `turn.completed` (labeled not reported in CLI JSON, upstream `k3.1-pro` from `KimiExecutor` code and CPA `k3.1-pro` window metadata).
  - CLI usage: `{"input_tokens":7612,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":122,"reasoning_output_tokens":100}` (`input_tokens`/`output_tokens` match PG `prompt_tokens`/`completion_tokens`). `agent_message` CLI completion items = 2 with identical text `VISCTX_FEF936F361` (plus 1 `reasoning` item). `AGENTTXT_F2B80B22` was not echoed because the prompt asked only for the visible context marker.
  - Post-run invariants unchanged: PID `2336074` healthy `RestartCount=0`, `config.yaml` sha `7af65fa0...`, B-only flags, `.so` sha `e212444b...`, channels 18/71/72 `status=1`, user `~/.codex` untouched, zero bearer written to temp files or printed, temp dir deleted.
  - Run receipt: `tasks/item202-ch71-codex-cli-acceptance-receipt.json` sha256 `c7c30f823fb83198b43fb239678b52fdbe4a7d67ec7cda669a8e48e98feb275f`; synthetic rollout `tasks/item202-ch71-codex-synthetic-rollout.json` sha256 `bd70b221bc0b469e607a577331041f5fc9a9e5f48b1b09d8e3bf96d0342733e7`.
  - Unverified: original Project Lead real thread (never replayed or resumed — no claim it is fixed), other Kimi request shapes, `function_call_output` encrypted parts, larger rollout fixtures, and real multi-turn Kimi→OpenAI switch-back. No claim item #201 WebSocket issue or Staff/Orca blockers are resolved.

## v0.4.4-kimi.6 — 2026-12-25 (karlorz fork, development)

- **Opt-in Kimi orphan tool-output repair** (`repair_orphan_tool_outputs`, default `false`): inside the after-auth request path after the existing custom-tool and `agent_message` rewrites, and gated by an explicit Kimi-only predicate (`backend_kimi` enabled AND `ToFormat` in `openai-response`/`kimi` AND `isKimiModel` on requested/exec/body model — independent of `backend_claude`/`backend_xai` bridges), rewrites `function_call_output` items with an empty call ID (`call_id`, `tool_call_id`, `callId` all blank — item `id` is never used as a call ID) into `{"type":"message","role":"user","content":[{"type":"input_text","text":"Tool output from <name>:\n<output>"}]}`. Label uses non-blank item `name` (fallback `tool`); string output text is preserved verbatim, non-null JSON output is preserved as raw JSON, and missing/null/blank output becomes `(empty)`. Malformed JSON or non-array `input` fails closed with original body unchanged; all-or-nothing write (`sjson` error returns original body).
- Preserves all paired `call_id` outputs, valid custom tool bridging (`exec` / `apply_patch` schema and `patchenv` normalization), `agent_message` flattening, and non-Kimi (`claude` / `codex` GPT / `xai` / non-Kimi `openai-response`) routes. No change to `cpa-apply-patch` response-side hooks.
- CI adds Go unit tests and an offline fake-upstream harness on real CPA `v8.1.37-0` `pluginhost` + `KimiExecutor` (hot-swap `.so` path, flag default-off neutrality, flag-on non-stream/stream final wire, rollback).

## v0.4.4-kimi.5 — 2026-12-01 (karlorz fork)

Fork of [zhangziming1124/cpa-apply-patch](https://github.com/zhangziming1124/cpa-apply-patch) `v0.4.4`. Live on cloud01 CPA `v8.1.8-2` (linux/arm64). Plugin metadata `author` / `github_repository` point at this fork so CPAMC “Open repository” opens [karlorz/cpa-apply-patch](https://github.com/karlorz/cpa-apply-patch).

- **Kimi Responses custom-tool bridge** (`backend_kimi`): rewrite nested `additional_tools` / `namespace` custom tools (`apply_patch`, `exec`) to `{input:string}` functions so Kimi/DeepSeek no longer 400 `Unsupported custom tool: 'exec'`.
- **Passthrough restore**: `response.intercept_after` / `response.intercept_stream_chunk` restore `{type: custom_tool_call, name: exec, namespace: functions}` on openai-response passthrough (CPA skips `ResponseAfterTranslator` on that hop).
- **Nested names**: map `functions.exec` / `functions__exec` back to `name=exec` `namespace=functions`.
- **agent_message flatten**: rewrite Codex MultiAgentV2 `input[].type=agent_message` to portable `message`/`user` with a From/To prefix (CPA #4801, Magpie #4108) so parent continuation after `spawn_agent` no longer 400s on Kimi.

Verified live: native Codex `custom_tool_call` exec `RETEST_CH71_OK`; parent `AGENT_MSG_OK` after spawn. DeepSeek scout `NEW_TASK` delivery is still open.

## v0.4.4 — 2026-07-31

- **流式热路径再抠**：文本/推理 SSE 帧不再对整个 normalize 信封做 json.Unmarshal。字节扫描读取头字段，并从尾部定位 Body（宿主字段顺序下 Body 在最后），避免扫过大段 OriginalRequest base64。
- 新增配置 debug_stream_timing：开启后把 normalize 耗时 avg/max 打到 CPA stderr，便于对照 per-chunk 开销。
- OriginalRequest 仅在真正需要改写 apply_patch 时按字段名抽取解码。

## v0.4.3 — 2026-07-30

- **流式出字卡顿修复**：`response.normalize_after` 热路径不再在每个 SSE 文本/推理 delta 上 base64 反序列化整份 `OriginalRequest`（常 1MB+）。先解析小字段 + `Body`，非 `function_call*` 相关事件立即透传；仅在可能改写 apply_patch 的帧上才加载 tools 名单。
- `function_call_arguments.delta/done` 只依赖进程内 tracker，不再扫 tools。
- 宿主侧仍会每片携带 OriginalRequest（CPA 限制），但插件侧避免了大字段解码，Desktop 一字一字出的观感应明显改善。

## v0.4.2 — 2026-07-27

- **Grok 原生 apply_patch 信封归一化**：模型常把首行写成 `*** Begin Patch ***`（尾部多 ` ***`），Codex 客户端校验直接失败并退回 shell 写盘。响应侧 `unwrapCustomToolInput` / 流式 delta 与请求历史改写统一归一为 `*** Begin Patch` / `*** End Patch`，继续走 `custom_tool_call` 原生路径与桌面审阅卡。
- 工具描述写明「首行/末行不得带尾部星号」，降低模型再生成错误信封的概率。

## v0.4.1

- xAI SSE：支持 standalone `data:` 行改写，Grok 响应侧恢复 `custom_tool_call`（见 v0.4.1 修复说明）。

## v0.4.0

- Config panel: add backend service toggles `backend_claude` / `backend_xai` (checkbox-style booleans) instead of hard-coding Claude only.
- Bridge Grok/xAI: when `backend_xai` is on, rewrite freeform apply_patch for grok* models on ToFormat=codex before CPA's xAI executor deletes custom apply_patch.
- Keep GPT/OpenAI codex native paths untouched (ToFormat=codex + non-grok models are not bridged).
- Absent boolean keys keep defaults (true/true) via overlay unmarshalling.

## v0.3.0 — 2026-07-26

26 个评审 agent 的对抗性终审后修复(3 高危 + 多项中低危):

- **[高] GPT 原生路径误伤**:请求改写从 BeforeAuth 移到 AfterAuth,并按上游格式门控(仅 `ToFormat=claude` 改写)——codex/xai 等原生支持 custom 工具的上游在任何配置下都不再被触碰。
- **[高] 通配符配置下响应侧静默断裂**:CPA 会用拦截器输出覆盖 `OriginalRequest`,导致响应侧扫不到 `type=custom` 声明。改为 `{"input": string}` schema 指纹识别桥接工具,`tools: ["*"]` 等通配配置恢复双向工作;同名但 schema 不同的客户端自有 function 工具被正确排除(修复误改写)。
- **[高] O(n²) 流式解码**:重写为真正的增量解码器(每分片 O(fragment),状态跨分片保持,8MiB 安全上限),全局锁改为 per-entry 锁,数百 KB 大补丁不再卡顿、并发流互不阻塞;内存占用有硬上界(不再累积原始 arguments)。
- 历史项改写改为两遍扫描,`custom_tool_call_output` 先于其 call 出现时也能正确配对。
- 工具名匹配统一大小写不敏感;`models: []` 显式空列表改为匹配空集(fail-closed);响应侧严格限定 claude→openai-response 翻译对;坏 YAML 的 reconfigure 保留旧配置而不是让宿主剔除插件。
- 新增单测:增量解码分片重放逐字节一致性、失败静默、指纹判别。

## v0.2.1 — 2026-07-26

- 请求拦截器增加协议门槛:仅处理 `openai-response` 入站协议,claude/gemini/chat-completions 直连客户端即使配置了通配符也不会被误改写。
- 响应改写增加格式对门槛:仅处理翻译对含 `openai-response` 的方向。

## v0.2.0 — 2026-07-26

- **移除借壳模式**:删除 ModelRegistrar / ModelRouter 能力及 slug / display_name / target_provider / target_model / context_length 配置。目录层改由客户端 `model_catalog_json` 本地覆盖解决,模型保持真实身份与真实上下文窗口。
- 配置简化为 `enabled` / `models`(前缀通配)/ `tools`,面板说明中文化。
- 桥接范围从 claude 系扩展为按配置匹配的任意模型;`custom_tool_call_output` 仅在配对的 call 被桥接时改写。

## v0.1.x — 2026-07-26(迭代过程,已被 v0.2 取代)

- v0.1.5 配置面板中文化;v0.1.4 支持禁用借壳注册;v0.1.3 桥接门槛放宽到全部 claude 系模型。
- v0.1.2 apply_patch 工具描述加入补丁格式硬规则(整行逐字节复制、含缩进、上下文锚定),缓解模型半行补丁问题。
- v0.1.1 流式 delta 改为增量 JSON 字符串解码,保证 `custom_tool_call_input.delta` 累加与 `.done` 逐字节一致。
- v0.1.0 首版:借壳 GPT 模板 slug 注册模型 + ModelRouter 路由到 Claude + 请求/响应双向改写,三层链路首次打通。

