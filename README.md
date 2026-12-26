# cpa-apply-patch

> **karlorz fork** of [zhangziming1124/cpa-apply-patch](https://github.com/zhangziming1124/cpa-apply-patch) `v0.4.4`. Tagged baseline `v0.4.4-kimi.5`. Adds a Kimi/DeepSeek Responses bridge for Codex `apply_patch` **and** `exec`, restores `custom_tool_call` on openai-response passthrough, and flattens MultiAgentV2 `agent_message` items. Upstream README below is unchanged except for the Kimi config keys, directory listing, and the Kimi generic-400 section. Current development branch `prodops/kimi-generic400-v0.4.4-kimi.7` adds default-off `kimi.6` (`repair_orphan_tool_outputs`) and `kimi.7` (`kimi400_manifest`, `kimi_reasoning_input_compat`, `kimi_agent_message_content_compat`) flags; `kimi.6` and `kimi.7` are development versions without tags/releases, and `registry.json` is unchanged.
>
> Plugin Store source: `https://raw.githubusercontent.com/karlorz/cpa-apply-patch/refs/heads/kimi/registry.json`

> A [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (CPA) plugin that bridges the Codex client's native `apply_patch` tool to non-GPT backends (Claude, Grok, DeepSeek, Qwen, Kimi, …), restoring in-app diff review cards and one-click undo for every model behind your proxy.

一个 CLIProxyAPI(下称 CPA)动态插件:让 Codex 客户端(CLI / 桌面端)在使用 **非 GPT 模型** 时也能用上原生 `apply_patch` 工具——文件改动走结构化补丁而不是 shell 命令,桌面端恢复「已编辑 N 个文件 / 查看更改 / 撤销 / 审核」差异卡片。

## 解决什么痛点

Codex 客户端通过 CPA 调 Claude 等第三方模型时,**apply_patch 工具会凭空消失**:模型只能用 shell 命令改文件,桌面端没有差异审核卡、没有一键撤销。这不是配置问题,而是 CPA 上游在**三层**刻意拦截(行号基于 v7.2.101,commit `42a00a2a`):

| 层 | 位置 | 行为 |
|---|---|---|
| ① 模型目录 | `internal/client/codex/models/models.go:254` | `/v1/models?client_version` 下发目录时,凡是不在 GPT 模板列表里的模型,一律 `delete(entry, "apply_patch_tool_type")`,客户端因此不启用 apply_patch(有单测把该行为固化为预期) |
| ② 请求翻译 | `internal/translator/claude/openai/responses/claude_openai-responses_request.go:632-648` | OpenAI Responses → Claude 方向,`type=custom, name=apply_patch` 的工具定义被**点名丢弃**;`custom_tool_call(_output)` 历史项无对应分支,静默丢失 |
| ③ 响应翻译 | `internal/translator/claude/openai/responses/claude_openai-responses_response.go` | Claude → OpenAI Responses 方向,所有 `tool_use` 一律译成 `function_call`,永远不产生桌面端渲染差异卡所需的 `custom_tool_call` 事件 |

本插件不改 CPA 源码、不换官方二进制,用 CPA 自带的插件系统(C ABI 动态库,官方发行版原生支持)把三层逐一打通:

- **② 请求方向** — `RequestInterceptor.BeforeAuth` 在翻译前把 freeform custom 工具改写成 `{"input": string}` 标准函数工具,`custom_tool_call(_output)` 历史改写成 `function_call(_output)`。丢弃逻辑只认 custom 类型,函数形态畅通无阻,原生翻译器无损转成 Claude 工具与 tool_use/tool_result。
- **③ 响应方向** — `ResponseAfterTranslator` 把翻译产物里这些工具的 `function_call` 事件族改写回 `custom_tool_call` 事件族(`output_item.added` / `custom_tool_call_input.delta` / `.done` / `output_item.done` / `response.completed`),流式 delta 经增量 JSON 字符串解码,**保证 delta 累加与 done 值逐字节一致**,符合官方 Responses API 语义。
- **① 目录层在客户端解决** — CPA 的目录响应链没有插件挂点,但 Codex 客户端支持 `model_catalog_json` 本地目录覆盖:用 [`scripts/generate-model-catalog.ps1`](scripts/generate-model-catalog.ps1) 从你的 CPA 拉取全量目录、给文本模型补上 `apply_patch_tool_type: "freeform"`,模型保持**真实身份与真实上下文窗口**(不借用 GPT 档案)。

GPT 系模型走 CPA 原生路径,插件对它们**结构性零干预**:请求改写挂在 AfterAuth 钩子上并只对 `ToFormat=claude` 的请求生效,响应改写只对 claude→openai-response 翻译对生效——codex/xai 等原生支持 custom 工具的上游无论配置怎么写都不会被触碰(OpenAI 兼容上游只缺目录字段,由客户端目录一并补齐)。

## 安装

### 服务端(CPA ≥ 7.1.3,建议最新)

1. 从 [Releases](../../releases) 下载或按下文自行构建 `cpa-apply-patch-v<版本>.so`,放入:

   ```text
   <CPA 目录>/plugins/linux/arm64/cpa-apply-patch-v0.4.4-kimi.5.so
   # upstream stock builds also ship linux/amd64
   ```

2. `config.yaml` 启用插件(支持热加载,通常无需重启):

   ```yaml
   plugins:
     enabled: true
     configs:
       cpa-apply-patch:
         enabled: true
         backend_kimi: true
         models: ["*"]            # 为哪些模型桥接;支持前缀通配 claude*、grok*、kimi*
         tools: ["apply_patch", "exec"]   # 桥接哪些 freeform 工具;* = 全部 custom 工具
         repair_orphan_tool_outputs: false  # 可选：仅 Kimi 路径把无 call_id 的 function_call_output 改为 user 消息（默认关闭）
         kimi400_manifest: false              # 可选：仅 Kimi 路径输出脱敏结构清单到 stderr（默认关闭）
         kimi_reasoning_input_compat: false   # 可选：旗标 A，移除 Kimi reasoning encrypted_content 与 null content（默认关闭）
         kimi_agent_message_content_compat: false # 可选：旗标 B，Kimi 路径 agent_message 仅保留合法文字/图片 part（默认关闭，省略密文 part）
   ```

   完整示例见 [`configs/cpa-config.example.yaml`](configs/cpa-config.example.yaml)。

### 客户端(Codex CLI / 桌面端)

能力上**只需要**给非 GPT 文本模型补 `apply_patch_tool_type: "freeform"`。之所以写成整份 `model_catalog.json`,是因为 Codex 的覆盖入口是完整目录文件,且 CPA 在线 `/v1/models` 会删掉该字段——本地文件是**从 CPA live 目录生成的快照**,不是永久离线百科,权威源仍是 CPA。

1. 从 CPA **重新拉取**并生成/刷新本地目录(在装有 Codex 的机器上执行):

   ```powershell
   .\scripts\generate-model-catalog.ps1 -CpaBaseUrl "http://<你的CPA>:8317" -ApiKey "<CPA_API_KEY>"
   ```

   脚本会:请求 CPA live catalog → 给缺少 freeform 的文本模型补上 → 覆盖写入 `~/.codex/model_catalog.json`(旧文件自动 `.bak`)。

2. `~/.codex/config.toml` 增加:

   ```toml
   model_catalog_json = "C:\\Users\\<你>\\.codex\\model_catalog.json"
   ```

3. **何时刷新**(务必做,否则模型增删/上下文字段会过期):

   - CPA 上模型列表、上下文窗口或展示信息有变时重跑脚本
   - 建议:换机初始化时跑一次;之后按需或定时(如每周)重跑同一命令覆盖
   - 不要手改 catalog 当长期真相源;改完 CPA 后应再生成

4. 重启 Codex,选任意 Claude/Grok 等模型,让它改一个文件——rollout 里应出现 `custom_tool_call name=apply_patch`,桌面端出现差异卡片。

> 差异卡片的「撤销 / 审核」依赖工作区是 **git 仓库**;非 git 目录卡片不渲染,与本插件无关。

## 构建

插件是 cgo 动态库,Windows 上交叉编译到 linux/amd64 需要 [Zig](https://ziglang.org/) 作为 C 交叉编译器:

```powershell
.\scripts\build.ps1 -Version 0.2.1        # 产物在 dist/
```

Linux/macOS 直接 `make build VERSION=0.2.1`。

## Kimi generic 400 and encrypted_content risks

This section documents the `0.4.4-kimi.7` development candidate (`cpa-apply-patch` `.so` artifact sha256 `e212444b784a4e499a3e57871ea9c3786855140dd1862302bda3c7aa722f1484`, source commit `531935b14598af3bdfe1a890ad4532e762a5b2ea`, CI run `51839138167`) and its risk boundaries. Production Go code in this documentation update is unchanged from `531935b`.

### 1. Default-off scope and pipeline position

All three `kimi.7` flags default to `false` in `defaultPluginConfig` and use `*bool` fields in `configOverlay` so an absent YAML key keeps `false`. Flag A (`kimi_reasoning_input_compat`) and flag B (`kimi_agent_message_content_compat`) run only when all of these hold:

- `enabled: true` and `backend_kimi: true`, `SourceFormat` equal to `openai-response` (case-insensitive), `requestBackendEnabled` true, and `modelEnabled` (`models` filter) true.
- `ToFormat` (trimmed, lowercased) is `openai-response` or `kimi`. On Codex Responses passthrough to Kimi, `KimiExecutor.RequestToFormat` returns `openai-response` (`kimi_executor.go:61-69`).
- `isKimiModel` (lowercased string starts with `kimi` or contains `kimi-`) is true on at least one of `RequestedModel`, executor `Model`, or `body.model`.

Pipeline order inside `interceptRequestAfterAuth` (`main.go:366-421`) on that Kimi scope:

1. Flag B (`kimi_agent_message_content_compat`, if true): `rewriteKimiAgentMessagesCompat` pre-flattens `agent_message` items to `type:"message", role:"user"`.
2. `rewriteRequestBody` (existing plugin bridge logic on enabled backends/models): bridges configured `custom` tools (`apply_patch`, `exec`) and `custom_tool_call` / matching `custom_tool_call_output`, and runs legacy `rewriteAgentMessages` on any `agent_message` items still present (pre-flattened items are now `type:"message"`, so legacy `agentMessageAsUser` skips them).
3. `repair_orphan_tool_outputs` (independent existing flag, if true): rewrites only `function_call_output` items with blank `call_id`/`tool_call_id`/`callId` into user text messages.
4. Flag A (`kimi_reasoning_input_compat`, if true): deletes top-level `encrypted_content` and explicit `null` `content` from `type:"reasoning"` items (preserving `summary` and non-null `content`).
5. `kimi400_manifest` (if true): emits one redacted structural JSON line to stderr (no prompt text, descriptions, tool args/output values, tool names, raw `call_id`, headers, or auth metadata).

Host layering note (CPA `v8.1.37-0`, commit `3e39a77c9fd2a018febe9c37abcf090ad4735dad`): on `SourceFormat=openai-response`, `KimiExecutor` runs `executeResponses` / `executeResponsesStream` directly on `req.Payload` (`kimi_executor.go:267-268`, `595-630`, `736-761`). Host `NormalizeKimiResponsesInputDoc` (`helps/kimi_responses.go:71-191`) only reorders matching tool outputs next to tool calls and never edits `agent_message` or content parts. `TranslateRequestWithCodexMultiAgentV2` is only called on the non-Responses translation branch (`ExecuteStream` chat-completions path), not on this passthrough hop. `KimiExecutor` sets upstream `model` via `normalizeKimiUpstreamModel(thinking.ParseSuffix(req.Model).ModelName)` (so `kimi-k3.1-pro(max)` → base `kimi-k3.1-pro` → upstream `k3.1-pro`, with `(max)` parsed into thinking effort by `ApplyRequestThinkingDocContext`). `KimiExecutor` itself does not insert a `max_output_tokens` value into the body; whether `max_output_tokens` is present upstream depends on the incoming (post-plugin) payload.

### 2. What flag B converts vs removes (compared with original `agentMessageAsUser`)

Origin and provenance: legacy `agentMessageAsUser` (`main.go:750-789`) is unchanged between `c502c78` (`0.4.4-kimi.6`) and `531935b` (`0.4.4-kimi.7`). It was introduced in fork commit `68004389521e81a766448899b20715a5e5ca1789` (author `karl`, commit message body: `flatten MultiAgentV2 agent_message items so parent continuation after spawn_agent does not 400`; CHANGELOG also cites CPA #4801 and Magpie #4108). That maintainer commit message is the documented motivation for flattening `agent_message` at all.

| Case | Original `agentMessageAsUser` (flag B off / non-Kimi) | Flag B `kimiAgentMessageToUser` (`kimi400.go:37-83`) |
|---|---|---|
| Output envelope | `{"type":"message","role":"user","content":[...]}`; item-level `id`, `author`, `recipient` keys are not carried as fields on the message object | Same output envelope (`type:"message"`, `role:"user"`); item-level `id`, `author`, `recipient` likewise not carried as fields |
| `From ... to ...` label | If trimmed `author` or `recipient` non-empty, prepends `input_text` with `strings.TrimSpace("From " + author + " to " + recipient)` | Identical label construction and position (first part when present) |
| Array `content` items | Appends every element verbatim as `json.RawMessage(p.Raw)` with **no object or type filter**: `type:"encrypted_content"` parts, extra keys, and non-text parts are all copied unchanged | Skips non-object elements; rebuilds clean part maps for only allowed types below; all other parts and extra keys omitted |
| `input_text` part | Forwarded verbatim (all keys kept) | Kept only if `text` is a JSON string; emitted as `{"type":"input_text","text":txt}` with `text` verbatim (empty string `""` is also kept); extra keys dropped |
| `output_text` part | Forwarded verbatim (as `output_text`) | If `text` is a JSON string, mapped to `{"type":"input_text","text":txt}` |
| `input_image` part | Forwarded verbatim | If `image_url` is a non-blank string, emits `{"type":"input_image","image_url":u}` and includes `detail` only when `detail` is `auto`, `low`, `high`, or `original` (other `detail` values omitted); all other keys dropped |
| Other part types / elements | Forwarded verbatim (`type:"encrypted_content"`, `input_file`, unknown types, non-object array entries, wrong field types) | Omitted (`type:"encrypted_content"` ciphertext parts are never forwarded by flag B) |
| String `content` | Single `input_text` part with string verbatim | Same: single `input_text` part with string verbatim |
| Absent `content` key (`!content.Exists()`) | Returns `false`, leaves item unchanged as original `agent_message` | Also returns `false`; item then falls through to `rewriteRequestBody` → legacy `agentMessageAsUser`, which also returns `false` → original `agent_message` item without `content` still reaches upstream unchanged (fail-through) |
| Non-array, non-string `content` where `content.Exists()` is true (e.g. explicit `null`, number, bool) | `agentMessageAsUser` hits its final `else` and returns `false` (item left unflattened) | `kimiAgentMessageToUser` has no final `else` after `if content.IsArray() ... else if content.Type == gjson.String`, so it falls through to label/placeholder assembly and emits a user message with label-only (if label exists) or placeholder-only parts |

Note on native Codex `agent_message` part enum in installed Codex CLI `0.177.3`: binary serde type strings contain `ResponseItem::AgentMessage` (5 struct elements per descriptor; JSON keys observed on wire were `author`, `content`, `id`, `recipient`, `type`) and a dedicated `AgentMessageInputContent` enum with variants `InputText` and `EncryptedContent` (`struct variant AgentMessageInputContent::InputText`, `...EncryptedContent`). No `AgentMessageInputContent::InputImage` variant string was found in that binary, so flag B's `input_image` support is a defensive superset.

Text, image, tool-history, and reasoning preservation summary under flag B on Kimi:

- **Preserved**: all readable `input_text` strings verbatim (including empty strings), `output_text` strings mapped to `input_text`, valid non-blank `input_image` URLs (with allowlisted `detail`), the `From/To` label, and ordinary `message` items.
- **Removed**: non-text `agent_message` parts — concretely `type:"encrypted_content"` parts (and any unsupported part types). Item-level `author`/`recipient` fields are represented only via the label string, same as legacy flattening.
- **Tool history**: `function_call` and `function_call_output` items are untouched by flag B. Bridged `custom_tool_call`/`custom_tool_call_output` handling and `repair_orphan_tool_outputs` behave exactly as with flag B off. **Residual unhandled shape**: Codex `0.177.3` also has `FunctionCallOutputContentItem::EncryptedContent` in binary type strings, and flag B does **not** filter `output` parts inside `function_call_output` or `custom_tool_call_output` (`custom_tool_call_output` bridging copies `output` raw). Tool outputs carrying encrypted content parts are outside flag B's scope and untested live.
- **Reasoning items**: flag B never touches `type:"reasoning"` items. Because flag A is `false` in the accepted configuration, `reasoning.encrypted_content` and `content:null` are sent upstream unchanged on Kimi.

### 3. Exact placeholder rule and label-only edge case

The placeholder string is literally:

```text
[non-text agent content omitted]
```

`kimiAgentMessageToUser` appends `{"type":"input_text","text":"[non-text agent content omitted]"}` **only if `len(parts) == 0`** after both label prepending and part filtering:

- Pure-encrypted `agent_message` with **no** `author` and no `recipient` (and zero valid text/image parts): `parts` is empty, so output content is the single placeholder part (covered by `TestKimi400AgentMessageContentCompat`).
- Pure-encrypted `agent_message` **with** a non-blank `author` or `recipient`: the `From...to` label part is already in `parts` (`len(parts) == 1`), so **the placeholder is NOT added**. Output content is just the label text (e.g. `From a1 to b1`) with **no marker indicating omitted content** (pinned by `TestKimi400AgentMessageContentCompatEdgeCases`).
- An `input_text` part with `text: ""` or string `content: ""` also counts as a part, so it suppresses the placeholder even though text is empty.

### 4. Distinguishing encrypted agent content from `reasoning.encrypted_content`; upstream practices and motive boundaries

- **`reasoning` top-level `encrypted_content`**: documented in official OpenAI OpenAPI (`ReasoningItem.encrypted_content`, Context7 `/openai/openai-openapi`) and official guides (`https://developers.openai.com/api/docs/guides/reasoning?api-mode=responses`, deployment checklist). Maintainer documentation states it is populated by default for reasoning items (especially in stateless `store: false` or Zero Data Retention mode) and instructs the client to keep the reasoning item verbatim and replay it in subsequent input so the model can continue the workflow. Its documented purpose is **stateless / ZDR reasoning continuity**. Flag A would strip it; flag A is OFF (`false` literal) in the accepted configuration, so reasoning `encrypted_content` is preserved for Kimi and was accepted by Kimi with HTTP 200 in both live Call 4 and the real Codex CLI turn below (in the CLI turn the reasoning ciphertext was also a synthetic nonsecret string).
- **`agent_message` content part `type:"encrypted_content"`**: a **content part** inside `agent_message.content`, distinct in both Codex's binary types (`AgentMessageInputContent::EncryptedContent` vs `ReasoningItem` top-level field) and schema location. In the public OpenAPI spec returned by Context7 (`/openai/openai-openapi`), `agent_message` did not appear among the top-level named members of `InputItem` or among the 28 named members of `OutputItem` (the nested `Item` union's inner members were not expanded in that response, so no stronger public-spec exclusion claim is made). In Codex CLI `0.177.3`, it is a concrete `ResponseItem` variant.
- **Upstream motivation boundary (no unstated motive claims)**: we found maintainer documentation for reasoning `encrypted_content` (stateless/ZDR continuity) and a maintainer commit message for legacy `agentMessageAsUser` flattening (avoid `spawn_agent` parent-continuation 400). We did **not** retrieve a maintainer statement explaining why `agent_message` specifically carries `encrypted_content` parts or asserting any intent to prevent cross-provider routing; we make no such motive claim.
- **Direct behavioral evidence instead**:
  - On OpenAI's Codex backend (`ch18`, `gpt-6.1-sol` via `codex` OAuth WebSocket stream), our single real CLI turn sent an `agent_message` carrying a nonsecret fake `encrypted_content` part. OpenAI returned **HTTP 400** naming the `agent_message` item ID: `The encrypted content for item am_syn_66fdf233 could not be verified. Reason: encrypted content hydration failed: Encrypted content could not be decrypted or parsed.` This proves OpenAI's server treats `agent_message` ciphertext as **provider-encrypted state it attempts to decrypt/hydrate and verify**, and rejects un-decryptable/foreign ciphertext.
  - On Moonshot Kimi (`ch71`, `kimi-k3.1-pro(max)` → upstream `k3.1-pro`), legacy flattening placed `type:"encrypted_content"` parts into user `message.content`, which Kimi rejected with generic HTTP 400 `{"message":"Invalid request Error","type":"invalid_request_error"}` (L1 and Call 2). Removing only those `agent_message` encrypted parts via flag B produced HTTP 200 `completed` (Call 4 and real CLI turn), while leaving reasoning `encrypted_content` intact. This matches Kimi's user-message content part schema accepting documented text/image parts.

### 5. Context continuity, semantic loss risk, and OpenAI → Kimi → OpenAI switching

**Flag B is lossy for opaque `agent_message` payloads — never describe it as lossless.** Non-text `encrypted_content` parts are encrypted to OpenAI's keys. prodops and the plugin treat them as opaque data and never decrypt or attempt to defeat encryption. We cannot know how much meaning OpenAI's server would recover by hydrating that ciphertext beyond the visible `input_text`. Any semantic information that exists **only inside that ciphertext** is **invisible to us and omitted from what Kimi receives**; omitted `agent_message` context **can therefore include invisible semantic context loss**. What is guaranteed preserved on converted items is readable text, valid images, and the `From/To` label — plus tool history outside `agent_message` items as noted above.

- **Same-provider OpenAI (`gpt-6.1-sol`, non-Kimi route)**: flag B has **zero effect**. `requestBackendEnabled` returns false for `ToFormat=openai-response` with non-`kimi*` models and for `ToFormat=codex` non-xAI models, and `kimi400RequestScope` also requires a Kimi model, so plugin AfterAuth body rewriting is bypassed. `agent_message` items and their `encrypted_content` parts reach OpenAI unchanged (also proven by the non-Kimi byte-parity unit tests and live Part A where OpenAI's error referenced the original `agent_message` item `am_syn_66fdf233`). With valid OpenAI-issued ciphertext OpenAI can hydrate it; with foreign/corrupt ciphertext OpenAI returns 400. Flag B neither helps nor hurts same-provider OpenAI.
- **OpenAI → Kimi switch (fallback on ch71 or direct Kimi)**: on Kimi-scoped requests only, flag B omits `agent_message` ciphertext and supplies label + readable text/image parts. Kimi still receives ordinary user/assistant messages, tool calls and outputs (outside encrypted tool-output parts noted above), and reasoning items with `encrypted_content` (A off). Visible text context continuity was verified in our single real CLI turn (model on Kimi returned the exact earlier user-turn marker `VISCTX_FEF936F361`). If a needed fact existed **only** inside omitted `agent_message` ciphertext, Kimi cannot use it; failure of such a case is unverified and possible by construction.
- **Kimi → OpenAI switch-back**: flag B rewrites only per-request body bytes inside CPA memory and never modifies Codex's local rollout/session JSONL. On later OpenAI turns, Codex rebuilds `input` from its local rollout, so the original pre-Kimi `agent_message` items still carry their original `encrypted_content` parts, and flag B is off on OpenAI → those original ciphertext parts are sent back to OpenAI. Important limitations (**switch-back was not run live** — only one CLI invocation was authorized):
  - **Asymmetric context visibility**: OpenAI on switch-back may decrypt/hydrate earlier `agent_message` ciphertext that Kimi could not see while answering intermediate turns. OpenAI later sees strictly more of that earlier item than Kimi did.
  - **Label-only invisibility**: for pure-encrypted `agent_message` with `author`/`recipient`, Kimi saw only `From...to` text while OpenAI on switch-back may see the decrypted payload.
  - **New items created during Kimi-served turns**: Kimi-generated assistant messages/reasoning/items do not have OpenAI-issued ciphertext for new turns. Whether OpenAI accepts replay of items generated while on Kimi on switch-back is **unverified**.
  - **Server-side ciphertext validity/retention** on OpenAI for older items is an upstream property we did not test.

### 6. Rollback procedures (operator reference; requires owner approval to execute)

Backups currently preserved on `cloud01` (base `/data/coolify/services/f3aneoys9kgh0udf6myuqc7k`):

- Original `config.yaml` backup: `config.yaml.bak-pre-kimi.7-20261225T200040Z`, sha256 `c4ee00980d05060e0e0b3bcfcd356b901f7753eaac81eff415cb6da56fbe6562`.
- Original `kimi.6` plugin `.so` backup (parked with non-`.so` suffix so the plugin directory loader ignores it): `plugins/linux/arm64/cpa-apply-patch-v0.4.4-kimi.6.so.bak-pre-kimi.7-20261225T200040Z`, sha256 `5a6d06c8a3c699d8e2f4f31f8ea3024dac166b751ce77c69c2e6623b4372a719`.

Rollback options:

1. **Flag-only rollback to legacy flatten (config hot reload, no binary swap)**: set `plugins.configs.cpa-apply-patch.kimi_agent_message_content_compat: false` (or remove the key, since default is `false`) via native Management UI Save. This restores exact pre-flag-B `agentMessageAsUser` behavior on Kimi — which **also restores the generic HTTP 400** on Kimi requests containing `agent_message` `encrypted_content` parts. Leave `kimi_reasoning_input_compat: false` and `kimi400_manifest: false` for the minimal A-off/B-off baseline.
2. **Full binary rollback to `kimi.6`**: restore `config.yaml` from the original backup above (or remove only the three `kimi.7` keys from `plugins.configs.cpa-apply-patch`), and restore the active plugin `.so` from the `kimi.6` backup to the active `cpa-apply-patch-v0.4.4-kimi.6.so` filename via the native Management UI plugin load flow (hot-load supported, no container restart required — offline fake-wire Stage 8 verified in-process rollback byte-identical final wire and `fused=false`). After either rollback, verify `ListPlugins` metadata version/sha256/`fused=false`/`effective_enabled=true`, `request-retry: 0`, PID `2336074` health and `RestartCount=0`, and retained backup hashes.

### 7. Literal test coverage and live acceptance evidence (exact scope)

All Go unit tests and fake-wire runs execute on **GitHub Actions `ubuntu-24.04-arm`** (no local Mac `go test`/`go vet`/Docker execution). Workflow `ci.yml` triggers on every branch push (`push` with no path filter) and runs `unit` (gofmt check, `go test -v -count=1 ./...`, `go vet ./...`, `make build VERSION=0.4.4-kimi.7`, ELF/C-ABI checks) and `fake-wire` (orphan harness + generic-400 harness on real CPA `v8.1.37-0` `pluginhost` + `KimiExecutor`, commit `3e39a77c9fd2a018febe9c37abcf090ad4735dad`).

**Unit tests (`kimi400_test.go`)**:
- `TestKimi400DefaultsAndOverlay`: default-false for all 3 new flags, YAML overlay semantics, failed malformed YAML configure preserving previous config.
- `TestKimi400NonKimiByteIdenticalWithFlagsOn`: non-Kimi requests (`ToFormat=codex` `gpt-6.1-sol`, `ToFormat=openai-response` `gpt-6.1-sol`, `ToFormat=claude` `claude-sonnet-4-6` with `gpt-6.1-sol` body model, `ToFormat=codex` `grok-4.7`) produce byte-identical effective bodies with all new flags on vs off (`repair_orphan_tool_outputs` held equal).
- `TestKimi400ReasoningInputCompat`: flag A removal of string/null `encrypted_content` and `null` `content` on `reasoning` items, preserving `summary`, non-null `content`, `id`, and orphan outputs when orphan flag off.
- `TestKimi400AgentMessageContentCompat`: flag B on `agent_message` with text+encrypted part (label + text preserved, `encrypted_content` absent), pure-encrypted `content` array **without** author/recipient (non-empty placeholder part), and string `content` (`STR_TEXT` verbatim).
- `TestKimi400AgentMessageContentCompatEdgeCases` (**added in this docs/test update — scoped, test-only, zero production code change**): (a) pure-encrypted `agent_message` **with** `author`/`recipient` yields label-only `From a1 to b1` with 1 part and no placeholder; (b) `input_image` `detail:"high"` kept with only 3 keys (`extra` dropped), invalid `detail:"bogus"` omitted (2 keys), blank `image_url` dropped, `output_text`→`input_text` mapped, non-string `input_text`/`text`, non-object part, and `input_file` omitted (exact 3 parts); (c) `agent_message` missing `content` key left deep-equal unchanged as `agent_message`; (d) byte-identical non-Kimi parity between flag B off and on on this edge body for both `ToFormat=openai-response` and `ToFormat=codex`.
- `TestKimi400AllFlagsPreserveOrphanBridgeAndPassthrough`: with flags on and `repair_orphan_tool_outputs:true`, custom `exec`/`apply_patch` nested in `additional_tools` namespace bridge to functions, ordinary `function` tool `wait` unchanged, `custom_tool_call`/`output` paired bridge preserved, blank-`call_id` orphan becomes `Tool output from ...` user message, `agent_message` text kept and `ENC_R`/`ENC_AM` absent when A+B on, and response passthrough `function_call exec` restored to `custom_tool_call`.
- `TestKimi400ManifestPrivacyAndCounts`: manifest emits structural tags/hashes/counts without sentinel prompt text, descriptions, tool input/output values, raw call IDs, tool names, or arbitrary non-allowlisted top-level keys.

**Fake-wire CI stages (`ci/fakewire/kimi_generic400_fakewire_test.go.txt`, strict-contract synthetic upstream server)** — important contract-vs-live distinction:
The fake upstream server in that harness enforces **both** reasoning `encrypted_content`/null `content` rules **and** `agent_message` `encrypted_content` part rules simultaneously. That was an offline contract assumption written before live L1. Live Moonshot later proved only the `agent_message` `encrypted_content` part class caused the observed generic 400 on this fixture, and tolerates reasoning `encrypted_content`/null `content`. Read fake-wire status codes as tests of **wire rewrite correctness against that synthetic strict model**, not as live Moonshot behavior:
- Stage 1: `kimi.6` baseline on fixture F1 → HTTP 400 generic `Invalid request Error` on strict server; clean paired control fixture → HTTP 200 with `KIMI400_FIXTURE_OK`.
- Stage 2: hot-swap `kimi.7` with all new flags absent → wire byte-identical to `kimi.6`, HTTP 400.
- Stage 3: manifest-only → 1 redacted manifest line, wire unchanged.
- Stage 4 (flag A only): reasoning `encrypted_content` and null `content` removed (`0`) on wire, `agent_message` `encrypted_content` part still `1` → synthetic strict server returns HTTP **400** (and flag A alone also got HTTP **400** on live Moonshot in Call 2).
- Stage 5 (flag B only): `agent_message` `encrypted_content` part removed (`0`) on wire and agent text 1/2 preserved, while reasoning fields remain → synthetic strict server returns HTTP **400** because its contract also rejects reasoning fields. On **live Moonshot**, flag B alone with A OFF returned HTTP **200 `completed`** (Call 4 and real CLI turn below).
- Stage 6 (flags A+B + manifest): HTTP 200 `completed` with marker on both non-stream and stream on strict server; upstream model `k3.1-pro`.
- Stage 7: non-Kimi routes emit 0 manifests and match default-off byte-for-byte.
- Stage 8: rollback to `kimi.6` byte-identical final wire and `fused=false`.

**Live direct-lane 4-call truth table (closed overnight grant `msg_3cd0649fda23`, 4/4 live and 4/4 upstream budget used and closed)**
All four used exact L1 fixture sha256 `3b16d984617098e28e5489e64466e3ef5e0a4b06b847db3ef84610deefddd9fd` (11,827 bytes; `model="kimi-k3.1-pro(max)"`, `max_output_tokens=512`, `stream=false`, `store=false`), direct loopback `POST http://127.0.0.1:8317/v1/responses` into container PID `2336074` (0 restarts), 1 client attempt each, 0 client retries, CPA `routing.retry.request-retry=0`, `.so` `e212444b...` (`0.4.4-kimi.7`, `fused=false`). Independently verified by coordinator (`51bdaeb9`) and Chief (`2A83F4E6`).

| Call | Literal flags pre-call (`kimi_reasoning_input_compat` A, `kimi_agent_message_content_compat` B, `kimi400_manifest`) | HTTP / `model` / `status` | `incomplete_details.reason` / marker `KIMI400_L1_OK` / text len | `usage` (`in/out/total` or null) | `config.yaml` sha256 (pre==post) | Elapsed |
|---|---|---|---|---|---|---|
| L1 (1/4) | A `<absent>`(false), B `<absent>`(false), manifest `true` (repair orphan `true`) | `400` / `null` / `null` (`Invalid request Error`) | n/a (error body only `message,type`) / `false` / `0` | null values on error body | `823d3e9c60c8e2b47f0a81c223c81dbdd617d2486c38e724599d49dd10b48269` | 501.3 ms |
| Call 2 (2/4) | A `true` literal, B absent/false (drawer off), manifest `false` literal | `400` / `null` / `null` (`Invalid request Error`) | `null` / `false` / `0` | `null/null/null` | `3d58df8dfd2fa950ef656259672fe47eeba0faade94b33406def828bf3955cef` | 368.0 ms |
| Call 3 (3/4) | A `true`, B `true`, manifest `false` | `200` / `"k3.1-pro"` / `"completed"` | `null` / `true` / `13` | `1147 / 48 / 1195` | `b0222a2e3bf41dae72b1558a64eb27b4d5d040509899f45e8eae2a0f8d584246` | 2248.6 ms |
| Call 4 (4/4) | **A `false` literal, B `true` literal, manifest `false` literal** | **`200` / `"k3.1-pro"` / `"completed"`** | **`null` / `true` / `13`** | **`1147 / 60 / 1207`** | **`7af65fa0c86e8200f5137e7aab1d2f0f2c8b37820a81173a12cc90f4590e3c0b`** | 2770.0 ms |

Conclusion on that exact fixture: flag B is necessary and sufficient among `{A, B}`; flag A is unnecessary and OFF, so reasoning ciphertext is not stripped. Final retained production state after Call 4 is **A `false`, B `true`, manifest `false`**, `repair_orphan_tool_outputs: true`, `request-retry: 0`.

**Real local Codex CLI `0.177.3` single-invocation end-to-end turn (new owner handoff `msg_059b9a5bdc0e`, 2026-12-26T03:16:01Z)**:
- **Client setup and limits**: native Codex `0.177.3` (`/opt/homebrew/lib/node_modules/@openai/codex/.../bin/codex`), exactly **1** `codex exec resume` invocation guarded by an atomic `O_CREAT|O_EXCL` runlock; fresh private temp `CODEX_HOME`/`HOME`/`TMPDIR` (`0700`); bearer delivered only via child env `PRODOPS_GW_BEARER` (`env_key` in config, `requires_openai_auth=false`), verified absent from stdout, stderr, argv, and all created temp files (`bearer_in_stdout_detected=false`, `bearer_in_stderr_detected=false`, `gateway_key_written_to_temp_files=false`); user `~/.codex/config.toml` and `auth.json` mtime/sha unchanged; temp dir deleted (`temp_root_removed=true`); leftover processes in owned PGID = 0. Config had `request_max_retries=0`, `stream_max_retries=0`, `supports_websockets=false` (client-to-NewAPI HTTP SSE), `model_reasoning_effort="low"`, `model_verbosity="low"`, `approval_policy="never"`, `sandbox_mode="read-only"`, 0 MCP servers, and 14 `--disable` flags (`shell_tool`, `unified_exec`, `unified_exec_tty`, `view_image`, `computer_use`, `browser_use`, `browser_use_external`, `sleep_tool`, `plugins`, `hooks`, `code_mode`, `multi_agent_v2`, `apps`, `tool_search`) with `--strict-config --json --skip-git-repo-check --ignore-rules` and hard wall bound 180 s (process-group SIGKILL on timeout).
- **`max_output_tokens=512` cap disclosure**: **not enforceable by Codex CLI `0.177.3`**. Offline `--strict-config` checks rejected both `model_max_output_tokens` and `max_output_tokens` config keys (`unknown configuration field`), and a `model_catalog_json` override setting `max_output_tokens=512` left wire `max_output_tokens` absent (`<absent>` on loopback capture). Under the handoff's "output cap 512 if enforceable" clause it was omitted and disclosed; `max_output_tokens` is therefore absent on client and upstream bodies. Observed final output was 122 tokens (well below 512 in this run) but that is an **observed** count, not an enforced cap.
- **Synthetic rollout and offline wire precheck**: fresh session UUID (`session_meta` `0.177.3`, `model_provider=custom`), containing (1) prior user `message` with visible context marker `VISCTX_FEF936F361`; (2) `reasoning` item with fake nonsecret `encrypted_content` (`content:null`, `summary:[]`); (3) paired `function_call` (`name="synthetic_echo"`) and `function_call_output` sharing non-empty `call_id`; (4) one `agent_message` (`id="am_syn_66fdf233"`, `author="syn-worker"`, `recipient="main"`) with `input_text` readable marker `AGENTTXT_F2B80B22` and an independent `type:"encrypted_content"` fake nonsecret part (294 chars); (5) assistant acknowledgment message. Offline precheck against a local `127.0.0.1` HTTP stub (0 external network calls) proved real CLI resume sends `stream:true`, `store:false`, top-level `tools:[]` (count 0), `include:["reasoning.encrypted_content"]`, `reasoning:{"effort":"low","context":"all_turns"}`, no `max_output_tokens`, paired `call_id` intact, and that exact `agent_message` with both `input_text` and `encrypted_content` parts on wire `input`. Live follow-up prompt asked only for the visible context marker and nothing else without tools. Durable synthetic rollout JSON saved at `tasks/item202-ch71-codex-synthetic-rollout.json` (sha256 `bd70b221bc0b469e607a577331041f5fc9a9e5f48b1b09d8e3bf96d0342733e7`).
- **Exact request and attempt metadata** (one inbound gateway request, New API `request_id` `202612260316018850896488268d9d6k5gbfeHk`; CLI `thread_id` `66fdf233-4506-4fdf-b16c-2d5625828b1e`):
  - **Client invocation**: count `1`, `exit_code=0`, `timed_out=false`, `wall_clock_ms=8393.3` (≤ 180 s), `stdout_bytes=1038`, `stderr_bytes=0`, `turn.completed=1`, `turn.failed=0`.
  - **Gateway upstream attempts**: **2** total gateway/CPA upstream attempts (≤ 4 maximum; New API `RetryTimes=3` bounds loop `retry=0..3` and CPA `request-retry=0`), `use_channel` sequence `["18","71"]` (from New API log `other.admin_info.use_channel` metadata), PG `logs` rows `id=884945` and `id=884946` under the single `request_id` (`request_id_ambiguity_flag=false`; zero other concurrent `codex`-group rows matched).
  - **Attempt 1 — ch18 (`cliapi-openai`, priority 9, model `gpt-6.1-sol` unmapped)**: channel `18`, client-facing `model_name="gpt-6.1-sol"` (PG row `id=884945`, `type=5` error row, `created_at=1798254962`, `use_time_s=0`, `prompt_tokens=0`, `completion_tokens=0`, `quota=0`, `is_stream=true`, `group="codex"`). Auth family at CPA: **`codex` OAuth** (`conductor_execution.go:4491` metadata tags `OAuth`+`codex` for `gpt-6.1-sol`; `codex_websockets_stream.go:27` Codex WebSocket stream path to upstream). HTTP status observed by New API from ch18: **400** (`channel error (channel #18, status code: 400)`). Exact upstream error message (sanitized of request ID only): `status_code=400, The encrypted content for item am_syn_66fdf233 could not be verified. Reason: encrypted content hydration failed: Encrypted content could not be decrypted or parsed.` It rejected our `agent_message` fake encrypted part by item ID. JSON error `type`/`code` keys were not present as separate fields in New API's logged string (`"json_types":[]`, `"json_codes":[]`); PG `type=5` is New API's log row type for error logs, not a JSON error type. `request-retry=0` at CPA (0 client retries and 0 CPA retries; the ch18→ch71 failover happened **inside New API** on the same gateway `request_id`).
  - **Attempt 2 — ch71 (`cliapi-openai_fallback2kimi`, priority 8, `model_mapping` `gpt-6.1-sol` → `kimi-k3.1-pro(max)`)**: channel `71` reached by natural New API internal failover on status 400 (400 is in `AutomaticRetryStatusCodes` `300-407`; no quota forcing, no channel/route/auth changes). PG row `id=884946` (`type=2` consume row, `model_name="gpt-6.1-sol"` client-facing, `created_at=1798254969`, `use_time_s=8`, `prompt_tokens=7612`, `completion_tokens=122`, `quota=29460`, `is_stream=true`). CPA `model`/`k3.1-pro` strings and `KimiExecutor` source give upstream model **`k3.1-pro`** (client `--json` `turn.completed` does not report `response.model`, so client-observed response model field is recorded as not reported by CLI JSON events). Auth family at CPA: **`kimi` OAuth** (`conductor_execution.go:4491` `OAuth`+`kimi` for `kimi-k3.1-pro`, sole enabled `type:kimi` auth; `apply.go:526`/`596` Kimi lines). HTTP status from ch71 to New API: **200** (PG consume row + New API Gin response line on same `request_id` with pipe status `200`); gateway HTTP status to Codex CLI: **200**. New API internal billing metadata logged `quota=29460` and `预扣费后补扣费：＄0.058920` (`funding=wallet` in the earlier pre-check log line) — reported literally as gateway accounting records (token row 12 has `unlimited_quota=true`).
  - **`usage`** (CLI `turn.completed`, literal dict): `{"input_tokens":7612,"cached_input_tokens":0,"cache_write_input_tokens":0,"output_tokens":122,"reasoning_output_tokens":100}` (`total_tokens` key is not emitted by Codex CLI `turn.completed`; `input_tokens` and `output_tokens` match PG `prompt_tokens=7612` and `completion_tokens=122` exactly).
  - **`error` at terminal**: `null` (no terminal error: exit 0, `turn.failed=0`, `turn_failed_error_messages=[]`, `nonfatal_error_item_texts=[]`, `stderr_bytes=0`). The only error in the transaction was internal attempt-1 ch18 HTTP 400 quoted above.
- **Independent four-way classification**:
  - **Streaming**: **yes / true** — live PG `is_stream=true` on both rows and New API log `"is_stream":true` plus `stream ended: reason=eof`; client `stream:true` proven on identical offline loopback config (live request body itself is not logged). Kimi path used `KimiExecutor.executeResponsesStream` (upstream `stream:true`) and response streaming back through plugin passthrough interceptors (`interceptStreamChunk`).
  - **ch71**: **reached = true** (attempt 2 on channel 71, `use_channel=["18","71"]`, PG `channel_id=71` row `id=884946`). ch18 also used on attempt 1; ch72 (`kr01`) touched = **false** (`0` rows / `0` attempts, as predicted by weight math).
  - **Actual Kimi**: **reached = true** — ch71 consume row with `prompt_tokens=7612` and `completion_tokens=122` exactly matching CLI `turn.completed` usage, plus CPA `kimi` OAuth selection metadata for `kimi-k3.1-pro` and `k3.1-pro` model strings in the window and 200 response. Byte-level upstream Moonshot body hash is unknown because CPA request-body logging is disabled (not enabled per privacy scope).
  - **Terminal marker and completion**: `status` completed at CLI turn level (`turn.completed=1`, `turn.failed=0`, exit 0; upstream Responses `status` string itself is not separately emitted by `codex exec --json` `turn.completed` and is labeled not reported in client JSON events). `nonempty_assistant_text=true`, final `last_agent_message="VISCTX_FEF936F361"` (`assistant_text_char_len=17`), `contains_visible_context_marker=true`, `exact_visible_context_marker_after_strip=true`. Codex CLI emitted 2 `agent_message` completion events (`agent_messages_texts=["VISCTX_FEF936F361","VISCTX_FEF936F361"]`), both exact matches, plus 1 `reasoning` item (`item_completed_type_counts={"reasoning":1,"agent_message":2}`). **Tool executions = 0** (`tool_execution_item_count=0`). Readable `agent_message` marker `AGENTTXT_F2B80B22` was **not** echoed (`contains_agent_readable_marker_echo=false`) — expected because the prompt explicitly asked for **only** the visible context marker and nothing else; this is format compliance, and does not measure whether Kimi read the `agent_message` text (which offline wire tests and unit tests prove was delivered to Kimi in `input` after flag B conversion).
- **Preservation and receipt SHA**: container PID `2336074`, `RestartCount=0`, `healthy`, `StartedAt` unchanged; `config.yaml` sha256 `7af65fa0c86e8200f5137e7aab1d2f0f2c8b37820a81173a12cc90f4590e3c0b` unchanged; B `true`, A `false`, manifest `false`, `repair_orphan_tool_outputs=true`, `request-retry=0` unchanged; `kimi.7` `.so` sha `e212444b...` unchanged; channels 18/71/72 `status=1` unchanged (`auto_ban=0`); `kimi400_manifest` lines emitted in appended CPA log = **0**. Run receipt `tasks/item202-ch71-codex-cli-acceptance-receipt.json` sha256 `c7c30f823fb83198b43fb239678b52fdbe4a7d67ec7cda669a8e48e98feb275f`.

**Explicit unverified boundaries (no overclaims)**:
- **Original Project Lead thread remains UNVERIFIED**: no Project Lead thread was read, resumed, or replayed; we tested a fresh nonsecret synthetic rollout only. No claim is made that the original Project Lead failure is fixed.
- Verified only for one synthetic MultiAgentV2 `agent_message` + reasoning + tool-pair rollout shape via New API `gpt-6.1-sol` natural ch18→ch71 failover on Codex `0.177.3`. Other Kimi request shapes, larger rollout fixtures, `function_call_output` encrypted parts, and multi-turn OpenAI→Kimi→OpenAI switch-back on real sessions remain unverified. Item #201 WebSocket race and Staff/Orca stages are separate tracks and are not declared fixed by this work. Selected `gpt-6.1-sol` is served by Codex OAuth on ch18 when healthy and by Kimi only after gateway failover/model substitution — we never claim a `gpt-6.1-sol` response served on ch71 came from OpenAI, nor that a ch18 response came from Kimi.

## 已知限制

- **补丁行级精度依赖模型**:工具描述里内置了格式硬规则(上下文行整行逐字节复制、含缩进),但这属于提示级约束。注意 apply_patch 执行器对缩进不符的补丁会**模糊匹配并按补丁字面缩进静默落盘**(不报错),Python/YAML 等缩进敏感文件需留意。
- **信封行尾部星号(v0.4.2 已兜底)**:Grok 等模型常输出 `*** Begin Patch ***` / `*** End Patch ***`,Codex 要求首行恰好是 `*** Begin Patch`。插件在响应改写时归一化信封行,避免 verification failed 后退回 shell 写盘。
- **不支持 code mode**:`tool_mode: code_mode_only`(GPT-5.6 系的 JS 工具调用形态)在非 GPT 模型上会被客户端 harness 拒绝,请勿在本地目录里给非 GPT 模型设置该字段。
- CPA 升级若变更插件 ABI(当前 v1),需按新 SDK 重新编译。
- 开启 `kimi_agent_message_content_compat`（旗标 B）在 Kimi 路径省略 `agent_message` 的非文字 `encrypted_content` 密文 part：这属于有损转换，可能丢失只存在于密文中的语义上下文（非无损）；纯密文带 `From/To` 标签时输出仅含标签而无占位提示。详见上文「Kimi generic 400 and encrypted_content risks」。

## 目录结构

```text
main.go                              核心橋接/攔截與配置(interceptRequestAfterAuth、legacy agentMessageAsUser、custom 工具橋接)
kimi400.go                           Kimi generic 400 診斷清單與 scoped 開關（旗標 A/B、manifest，預設全 false）
kimi400_test.go                      kimi.7 scoped 開關與邊界單元測試
scripts/build.ps1                    Windows 交叉编译脚本(zig)
scripts/generate-model-catalog.ps1   客户端本地目录生成器
configs/cpa-config.example.yaml      服务端配置示例
dist/                                构建产物(不入库)
```

## License

[MIT](LICENSE)
