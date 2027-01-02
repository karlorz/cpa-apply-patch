// cpa-apply-patch bridges the Codex client's freeform apply_patch tool onto
// upstreams behind CLIProxyAPI that would otherwise drop or mishandle it.
//
// Backend toggles (management panel checkboxes):
//   - backend_claude: bridge when ToFormat=claude
//   - backend_xai:    bridge when ToFormat=codex and model is Grok/xAI
//     (xAI executor hard-deletes type=custom name=apply_patch)
//   - backend_kimi:   bridge when ToFormat=openai-response and model is kimi*
//     (Kimi Responses passthrough forwards custom exec and 400s)
//
// True OpenAI/codex GPT paths stay untouched.
//
// Request side converts custom tools to {"input": string} function tools before
// the upstream translator/executor runs. Response side restores custom_tool_call
// events. Non-GPT clients still need model_catalog_json freeform declarations.
package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);
*/
import "C"

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/zhangziming1124/cpa-apply-patch/patchenv"
	"gopkg.in/yaml.v3"
)

const (
	pluginName    = "cpa-apply-patch"
	pluginVersion = "0.4.4-13"
)

type pluginConfig struct {
	Enabled                 bool     `yaml:"enabled"`
	BackendClaude           bool     `yaml:"backend_claude"`
	BackendXAI              bool     `yaml:"backend_xai"`
	BackendKimi             bool     `yaml:"backend_kimi"`
	Models                  []string `yaml:"models"`
	Tools                   []string `yaml:"tools"`
	RepairOrphanToolOutputs bool     `yaml:"repair_orphan_tool_outputs"`
	// DebugStreamTiming logs per-chunk normalize latency to stderr when true.
	DebugStreamTiming             bool `yaml:"debug_stream_timing"`
	Kimi400Manifest               bool `yaml:"kimi400_manifest"`
	KimiReasoningInputCompat      bool `yaml:"kimi_reasoning_input_compat"`
	KimiToolSearchInlineTools     bool `yaml:"kimi_tool_search_inline_tools"`
	KimiFunctionDescVariantDedup  bool `yaml:"kimi_function_desc_variant_dedup"`
	KimiAgentMessageContentCompat bool `yaml:"kimi_agent_message_content_compat"`
	KimiAgentMessageRejectLossy   bool `yaml:"kimi_agent_message_reject_lossy"`
}

func defaultPluginConfig() pluginConfig {
	return pluginConfig{
		Enabled:                       true,
		BackendClaude:                 true,
		BackendXAI:                    true,
		BackendKimi:                   true,
		Models:                        []string{"*"},
		Tools:                         []string{"apply_patch", "exec"},
		RepairOrphanToolOutputs:       true,
		DebugStreamTiming:             false,
		Kimi400Manifest:               false,
		KimiReasoningInputCompat:      false,
		KimiToolSearchInlineTools:     false,
		KimiFunctionDescVariantDedup:  false,
		KimiAgentMessageContentCompat: true,
	}
}

// configOverlay lets absent boolean keys keep defaults instead of yaml false.
type configOverlay struct {
	Enabled                       *bool    `yaml:"enabled"`
	BackendClaude                 *bool    `yaml:"backend_claude"`
	BackendXAI                    *bool    `yaml:"backend_xai"`
	BackendKimi                   *bool    `yaml:"backend_kimi"`
	Models                        []string `yaml:"models"`
	Tools                         []string `yaml:"tools"`
	RepairOrphanToolOutputs       *bool    `yaml:"repair_orphan_tool_outputs"`
	DebugStreamTiming             *bool    `yaml:"debug_stream_timing"`
	Kimi400Manifest               *bool    `yaml:"kimi400_manifest"`
	KimiReasoningInputCompat      *bool    `yaml:"kimi_reasoning_input_compat"`
	KimiToolSearchInlineTools     *bool    `yaml:"kimi_tool_search_inline_tools"`
	KimiFunctionDescVariantDedup  *bool    `yaml:"kimi_function_desc_variant_dedup"`
	KimiAgentMessageContentCompat *bool    `yaml:"kimi_agent_message_content_compat"`
	KimiAgentMessageRejectLossy   *bool    `yaml:"kimi_agent_message_reject_lossy"`
}

var currentConfig atomic.Value

// Distinct from malformed legacy config: never silently accept unsupported strict mode.
var errKimiTerminationSchema = fmt.Errorf("kimi_agent_message_reject_lossy requires host termination schema version >= 2")

func loadedConfig() pluginConfig {
	if cfg, ok := currentConfig.Load().(pluginConfig); ok {
		return cfg
	}
	return defaultPluginConfig()
}

// ---- envelope / RPC plumbing -------------------------------------------------

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type lifecycleRequest struct {
	ConfigYAML    []byte `json:"config_yaml"`
	SchemaVersion uint32 `json:"schema_version,omitempty"`
}

type registration struct {
	SchemaVersion uint32                 `json:"schema_version"`
	Metadata      registrationMetadata   `json:"metadata"`
	Capabilities  registrationCapability `json:"capabilities"`
}

// The pinned v7 SDK predates config defaults; retain its wire names for newer hosts.
type registrationMetadata struct {
	Name             string
	Version          string
	Author           string
	GitHubRepository string
	Logo             string
	ConfigFields     []registrationConfigField
}

type registrationConfigField struct {
	Name        string
	Type        pluginapi.ConfigFieldType
	Default     any
	EnumValues  []string
	Description string
}

type registrationCapability struct {
	RequestInterceptor      bool `json:"request_interceptor"`
	ResponseAfterTranslator bool `json:"response_after_translator"`
	ResponseInterceptor     bool `json:"response_interceptor"`
	StreamChunkInterceptor  bool `json:"response_stream_interceptor"`
}

type rpcRequestInterceptRequest struct {
	pluginapi.RequestInterceptRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if plugin == nil {
		return 1
	}
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response != nil {
		response.ptr = nil
		response.len = 0
	}
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	var requestBytes []byte
	if request != nil && requestLen > 0 {
		requestBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, errHandle := handleMethod(C.GoString(method), requestBytes)
	if errHandle != nil {
		writeResponse(response, errorEnvelope("plugin_error", errHandle.Error()))
		return 1
	}
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, _ C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		// A malformed config must not eject the plugin from the host: keep the
		// previous (or default) config and register successfully anyway.
		if err := configure(request); err == errKimiTerminationSchema {
			return nil, err
		}
		return okEnvelope(pluginRegistration())
	case pluginabi.MethodPluginShutdown:
		return okEnvelope(struct{}{})
	case pluginabi.MethodRequestInterceptBefore:
		// Before auth the upstream format is unknown; all rewriting happens
		// in the after-auth hook where ToFormat is populated.
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	case pluginabi.MethodRequestInterceptAfter:
		return interceptRequestAfterAuth(request)
	case pluginabi.MethodResponseNormalizeAfter:
		return normalizeResponseAfter(request)
	case pluginabi.MethodResponseInterceptAfter:
		return interceptResponseAfter(request)
	case pluginabi.MethodResponseInterceptStreamChunk:
		return interceptStreamChunk(request)
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

func configure(raw []byte) error {
	var req lifecycleRequest
	if len(raw) > 0 {
		if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
			return errUnmarshal
		}
	}
	cfg := defaultPluginConfig()
	if len(req.ConfigYAML) > 0 {
		var overlay configOverlay
		if errDecode := yaml.Unmarshal(req.ConfigYAML, &overlay); errDecode != nil {
			return errDecode
		}
		if overlay.Enabled != nil {
			cfg.Enabled = *overlay.Enabled
		}
		if overlay.BackendClaude != nil {
			cfg.BackendClaude = *overlay.BackendClaude
		}
		if overlay.BackendXAI != nil {
			cfg.BackendXAI = *overlay.BackendXAI
		}
		if overlay.BackendKimi != nil {
			cfg.BackendKimi = *overlay.BackendKimi
		}
		if overlay.RepairOrphanToolOutputs != nil {
			cfg.RepairOrphanToolOutputs = *overlay.RepairOrphanToolOutputs
		}
		if overlay.DebugStreamTiming != nil {
			cfg.DebugStreamTiming = *overlay.DebugStreamTiming
		}
		if overlay.Kimi400Manifest != nil {
			cfg.Kimi400Manifest = *overlay.Kimi400Manifest
		}
		if overlay.KimiReasoningInputCompat != nil {
			cfg.KimiReasoningInputCompat = *overlay.KimiReasoningInputCompat
		}
		if overlay.KimiToolSearchInlineTools != nil {
			cfg.KimiToolSearchInlineTools = *overlay.KimiToolSearchInlineTools
		}
		if overlay.KimiFunctionDescVariantDedup != nil {
			cfg.KimiFunctionDescVariantDedup = *overlay.KimiFunctionDescVariantDedup
		}
		if overlay.KimiAgentMessageContentCompat != nil {
			cfg.KimiAgentMessageContentCompat = *overlay.KimiAgentMessageContentCompat
		}
		if overlay.KimiAgentMessageRejectLossy != nil {
			cfg.KimiAgentMessageRejectLossy = *overlay.KimiAgentMessageRejectLossy
		}
		if cfg.KimiAgentMessageRejectLossy && req.SchemaVersion < kimiTerminationSchemaVersion {
			return errKimiTerminationSchema
		}
		// Explicit empty models/tools lists match nothing (fail-closed).
		// Absent keys keep defaults from defaultPluginConfig.
		if overlay.Models != nil {
			cfg.Models = overlay.Models
		}
		if overlay.Tools != nil {
			cfg.Tools = overlay.Tools
		}
	}
	cfg.Models = normalizePatterns(cfg.Models)
	cfg.Tools = normalizePatterns(cfg.Tools)
	currentConfig.Store(cfg)
	return nil
}

func normalizePatterns(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// matchesAny reports whether value matches one of the configured patterns.
// A pattern may end with "*" to match by prefix; "*" alone matches everything.
func matchesAny(patterns []string, value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return false
	}
	for _, p := range patterns {
		if p == "*" {
			return true
		}
		if strings.HasSuffix(p, "*") {
			if strings.HasPrefix(value, strings.TrimSuffix(p, "*")) {
				return true
			}
			continue
		}
		if p == value {
			return true
		}
	}
	return false
}

func pluginRegistration() registration {
	defaults := defaultPluginConfig()
	schemaVersion := pluginabi.SchemaVersion
	if loadedConfig().KimiAgentMessageRejectLossy {
		schemaVersion = kimiTerminationSchemaVersion
	}
	return registration{
		SchemaVersion: schemaVersion,
		Metadata: registrationMetadata{
			Name:             pluginName,
			Version:          pluginVersion,
			Author:           "karlorz",
			GitHubRepository: "https://github.com/karlorz/cpa-apply-patch",
			ConfigFields: []registrationConfigField{
				{Name: "enabled", Type: pluginapi.ConfigFieldTypeBoolean, Default: defaults.Enabled, Description: "总开关。关闭后停止全部改写，客户端将退回命令行改文件（插件仍保持加载）。"},
				{Name: "backend_claude", Type: pluginapi.ConfigFieldTypeBoolean, Default: defaults.BackendClaude, Description: "后端服务：Claude。开启后，上游格式为 claude 时桥接 apply_patch（CPA 会丢弃 freeform custom 工具）。默认开启。"},
				{Name: "backend_xai", Type: pluginapi.ConfigFieldTypeBoolean, Default: defaults.BackendXAI, Description: "后端服务：xAI / Grok。开启后，对 grok* 模型在进入 xAI 执行器前桥接 apply_patch（CPA 会硬删除 type=custom name=apply_patch）。默认开启。不影响 GPT/OpenAI codex 原生路径。"},
				{Name: "backend_kimi", Type: pluginapi.ConfigFieldTypeBoolean, Default: defaults.BackendKimi, Description: "后端服务：Kimi Responses。开启后，上游格式为 openai-response 且模型为 kimi* 时桥接 custom 工具（Kimi 只接受 custom apply_patch，会 400 custom exec）。不影响 GPT/OpenAI codex 原生路径。"},
				{Name: "models", Type: pluginapi.ConfigFieldTypeArray, Default: defaults.Models, Description: "模型名过滤（可与后端勾选叠加）。支持前缀通配，如 grok*、claude*；* 表示不额外限制模型名。默认 [\"*\"]。非 GPT 模型还须在客户端 model_catalog_json 补 apply_patch_tool_type: freeform。"},
				{Name: "tools", Type: pluginapi.ConfigFieldTypeArray, Default: defaults.Tools, Description: "桥接哪些 Codex freeform(custom) 工具。默认 [\"apply_patch\", \"exec\"]；填 * 表示客户端声明的所有 custom 工具都桥接。"},
				{Name: "repair_orphan_tool_outputs", Type: pluginapi.ConfigFieldTypeBoolean, Default: defaults.RepairOrphanToolOutputs, Description: "仅在 Kimi 请求路径生效：把缺失 call_id 的 function_call_output 改写为带工具名标签的 user 消息并保留原输出内容；带 call_id 的配对输出、非 Kimi 路径不变。默认开启；显式 false 可关闭。"},
				{Name: "debug_stream_timing", Type: pluginapi.ConfigFieldTypeBoolean, Default: defaults.DebugStreamTiming, Description: "调试：把 response.normalize_after 每片耗时汇总打到 CPA stderr（avg/max）。默认关闭。"},
				{Name: "kimi400_manifest", Type: pluginapi.ConfigFieldTypeBoolean, Default: defaults.Kimi400Manifest, Description: "调试：仅在 Kimi 路径输出无内容/无描述的脱敏字段路径、类型、大小与配对哈希清单到 stderr（不含提示词、工具参数/输出、原始 call_id）。默认关闭。"},
				{Name: "kimi_reasoning_input_compat", Type: pluginapi.ConfigFieldTypeBoolean, Default: defaults.KimiReasoningInputCompat, Description: "仅在 Kimi 请求路径生效：移除 reasoning 输入项上非 Kimi 输入 schema 的 encrypted_content 字段及显式 null content（保留 summary 与非空 content 原文）。默认关闭。"},
				{Name: "kimi_agent_message_content_compat", Type: pluginapi.ConfigFieldTypeBoolean, Default: defaults.KimiAgentMessageContentCompat, Description: "仅在 Kimi 请求路径生效：将 agent_message 展平为 user 消息，保留合法 input_text、output_text（转为 input_text）及 input_image。省略全部 encrypted_content 和其他不支持或无效部件，可能丢失明文委派任务及文件等上下文；属于有损兼容，不是安全的完整上下文迁移。默认开启；显式 false 可关闭。"},
				{Name: "kimi_agent_message_reject_lossy", Type: pluginapi.ConfigFieldTypeBoolean, Default: defaults.KimiAgentMessageRejectLossy, Description: "实验开关（默认关闭）：仅在 Kimi 路径拒绝未验证 encrypted_content 及任何不能安全展平的 agent_message 内容；合法文字/图片继续展平。要求宿主 RPC schema >=2 及实机离线验证；拒绝不代表全局禁用网关重试。"},
			},
		},
		Capabilities: registrationCapability{
			RequestInterceptor:      true,
			ResponseAfterTranslator: true,
			ResponseInterceptor:     true,
			StreamChunkInterceptor:  true,
		},
	}
}

// ---- request direction: custom tool → {"input": string} function ------------

func interceptRequestAfterAuth(raw []byte) ([]byte, error) {
	var req rpcRequestInterceptRequest
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	cfg := loadedConfig()
	if !cfg.Enabled {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	// Codex freeform tools only arrive on the OpenAI Responses protocol.
	if !strings.EqualFold(strings.TrimSpace(req.SourceFormat), "openai-response") {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	if !requestBackendEnabled(cfg, req.ToFormat, req.RequestedModel, req.Model, req.Body) {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	if !modelEnabled(cfg, req.RequestedModel, req.Model, req.Body) {
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	k400Scope := kimi400RequestScope(cfg, req.ToFormat, req.RequestedModel, req.Model, req.Body)
	inBody := req.Body
	changed := false
	strictAgentMessage := k400Scope && cfg.KimiAgentMessageRejectLossy
	hasAgentMessage := false
	if strictAgentMessage {
		var reason agentGuardReason
		hasAgentMessage, reason = checkKimiAgentMessageSafety(inBody)
		if reason != "" {
			return kimiAgentTermination(reason)
		}
	}
	var origToolEvidence map[string][]byte
	var toolDedupStats ktdToolDedupStats
	if k400Scope && cfg.KimiFunctionDescVariantDedup {
		if dvBody, dvChanged := collapseFunctionDescOnlyDuplicates(inBody); dvChanged {
			inBody = dvBody
			changed = true
		}
	}
	if k400Scope {
		var preflightTerm *kimiTerminationResponse
		origToolEvidence, toolDedupStats, preflightTerm = preflightKimiToolDeclarations(inBody)
		if preflightTerm != nil {
			if cfg.Kimi400Manifest {
				safeEmitKimi400Manifest(req.RequestInterceptRequest, req.Body, inBody, toolDedupStats)
			}
			return okEnvelope(*preflightTerm)
		}
	}
	if k400Scope && (cfg.KimiAgentMessageContentCompat || strictAgentMessage) {
		if b, ok := rewriteKimiAgentMessagesCompat(inBody); ok {
			inBody = b
			changed = true
		} else if strictAgentMessage && hasAgentMessage {
			return kimiAgentTermination(guardRewriteFailed)
		}
	}
	newBody, rewrote := rewriteRequestBody(cfg, inBody)
	if rewrote {
		changed = true
	}
	if orphanRepairBackendEnabled(cfg, req.ToFormat, req.RequestedModel, req.Model, inBody) {
		repairedBody, repaired := repairKimiOrphanToolOutputs(newBody)
		if repaired {
			newBody = repairedBody
			changed = true
		}
	}
	if k400Scope && cfg.KimiReasoningInputCompat {
		if b, ok := normalizeKimiReasoningInputs(newBody); ok {
			newBody = b
			changed = true
		}
	}
	if k400Scope {
		dedupedBody, dedupChanged, dedupTerm, dedupStats := dedupKimiToolDeclarations(newBody, origToolEvidence)
		toolDedupStats.Ran = toolDedupStats.Ran || dedupStats.Ran
		toolDedupStats.Changed = dedupStats.Changed
		toolDedupStats.Kept = dedupStats.Kept
		toolDedupStats.Dropped = dedupStats.Dropped
		toolDedupStats.Conflict = dedupStats.Conflict
		toolDedupStats.BudgetExceeded = toolDedupStats.BudgetExceeded || dedupStats.BudgetExceeded
		if dedupTerm != nil {
			if cfg.Kimi400Manifest {
				safeEmitKimi400Manifest(req.RequestInterceptRequest, req.Body, newBody, toolDedupStats)
			}
			return okEnvelope(*dedupTerm)
		}
		if dedupChanged {
			newBody = dedupedBody
			changed = true
		}
	}
	if k400Scope && cfg.KimiToolSearchInlineTools {
		if tsBody, tsChanged := normalizeKimiToolSearchContainersForKimi(newBody); tsChanged {
			newBody = tsBody
			changed = true
		}
	}
	if k400Scope && cfg.Kimi400Manifest {
		safeEmitKimi400Manifest(req.RequestInterceptRequest, req.Body, newBody, toolDedupStats)
	}
	if !changed {
		if k400Scope && cfg.Kimi400Manifest {
			return okEnvelope(pluginapi.RequestInterceptResponse{Body: newBody})
		}
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	}
	return okEnvelope(pluginapi.RequestInterceptResponse{Body: newBody})
}

// interceptRPC is the subset of CPA response interceptor envelopes needed to
// restore function_call → custom_tool_call on the passthrough hop. Kimi
// Responses keeps FromFormat=ToFormat=openai-response, so ResponseAfterTranslator
// never runs; response.intercept_after / intercept_stream_chunk still do.
type interceptRPC struct {
	SourceFormat    string `json:"SourceFormat"`
	Model           string `json:"Model"`
	RequestedModel  string `json:"RequestedModel"`
	OriginalRequest []byte `json:"OriginalRequest"`
	RequestBody     []byte `json:"RequestBody"`
	Body            []byte `json:"Body"`
	ChunkIndex      int    `json:"ChunkIndex"`
}

func interceptResponseAfter(raw []byte) ([]byte, error) {
	var req interceptRPC
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	newBody, changed := restorePassthroughBody(loadedConfig(), req.SourceFormat, req.OriginalRequest, req.RequestBody, req.Body)
	if !changed {
		return okEnvelope(pluginapi.ResponseInterceptResponse{})
	}
	return okEnvelope(pluginapi.ResponseInterceptResponse{Body: newBody})
}

func interceptStreamChunk(raw []byte) ([]byte, error) {
	var req interceptRPC
	if errUnmarshal := json.Unmarshal(raw, &req); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	if req.ChunkIndex < 0 {
		return okEnvelope(pluginapi.StreamChunkInterceptResponse{})
	}
	newBody, changed := restorePassthroughBody(loadedConfig(), req.SourceFormat, req.OriginalRequest, req.RequestBody, req.Body)
	if !changed {
		return okEnvelope(pluginapi.StreamChunkInterceptResponse{})
	}
	return okEnvelope(pluginapi.StreamChunkInterceptResponse{Body: newBody})
}

func restorePassthroughBody(cfg pluginConfig, sourceFormat string, orig, requestBody, body []byte) ([]byte, bool) {
	if !cfg.Enabled || !cfg.BackendKimi || len(body) == 0 {
		return nil, false
	}
	sf := strings.ToLower(strings.TrimSpace(sourceFormat))
	if sf != "" && sf != "openai-response" && sf != "kimi" {
		return nil, false
	}
	names := customToolNames(cfg, orig)
	if len(names) == 0 {
		names = customToolNames(cfg, requestBody)
	}
	if len(names) == 0 {
		return nil, false
	}
	if isSSEChunk(body) {
		return rewriteSSEChunk(body, names)
	}
	return rewriteNonStreamBody(body, names)
}

// modelEnabled reports whether this request's model is configured for Codex
// native-tool bridging. The client-requested name, the resolved execution
// model, and the body's own model field are all considered, since different
// paths populate different subsets of them.
func modelEnabled(cfg pluginConfig, requestedModel, execModel string, body []byte) bool {
	return matchesAny(cfg.Models, requestedModel) ||
		matchesAny(cfg.Models, execModel) ||
		matchesAny(cfg.Models, gjson.GetBytes(body, "model").String())
}

// requestBackendEnabled reports whether the selected upstream format/backend
// is checked on for this request.
func requestBackendEnabled(cfg pluginConfig, toFormat, requestedModel, execModel string, body []byte) bool {
	toFormat = strings.ToLower(strings.TrimSpace(toFormat))
	switch toFormat {
	case "claude":
		return cfg.BackendClaude
	case "codex":
		// xAI reuses the codex wire format. Only bridge Grok/xAI models so
		// true OpenAI/codex GPT paths keep native freeform apply_patch.
		return cfg.BackendXAI && (isXAIModel(requestedModel) || isXAIModel(execModel) || isXAIModel(gjson.GetBytes(body, "model").String()))
	case "openai-response":
		// Kimi Responses passthrough keeps ToFormat=openai-response. GPT Codex
		// native also uses this format, so require a kimi* model id.
		return cfg.BackendKimi && (isKimiModel(requestedModel) || isKimiModel(execModel) || isKimiModel(gjson.GetBytes(body, "model").String()))
	case "kimi":
		return cfg.BackendKimi
	default:
		return false
	}
}

// responseBackendEnabled reports whether response rewriting should run for the
// translator pair that produced this chunk.
func responseBackendEnabled(cfg pluginConfig, fromFormat, modelA, modelB string) bool {
	fromFormat = strings.ToLower(strings.TrimSpace(fromFormat))
	switch fromFormat {
	case "claude":
		return cfg.BackendClaude
	case "codex", "openai-response", "kimi":
		if cfg.BackendXAI && (isXAIModel(modelA) || isXAIModel(modelB)) {
			return true
		}
		// Host Model can stay gpt-6.1-sol after New API maps to kimi-k3.1-pro.
		// Empty names later means no rewrite, so GPT native custom_tool_call is left alone.
		return cfg.BackendKimi
	default:
		return false
	}
}

// isXAIModel identifies Grok/xAI model ids without relying on auth metadata.
func isXAIModel(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return false
	}
	return strings.HasPrefix(model, "grok") || strings.Contains(model, "grok-")
}

func isKimiModel(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if model == "" {
		return false
	}
	return strings.HasPrefix(model, "kimi") || strings.Contains(model, "kimi-")
}

func rewriteRequestBody(cfg pluginConfig, body []byte) ([]byte, bool) {
	changed := false
	body, ok := rewriteToolArray(cfg, body, "tools")
	changed = changed || ok
	body, ok = rewriteToolArray(cfg, body, "additional_tools")
	changed = changed || ok
	body, ok = rewriteAgentMessages(body)
	changed = changed || ok
	if input := gjson.GetBytes(body, "input"); input.Exists() && input.IsArray() {
		for i, item := range input.Array() {
			switch item.Get("type").String() {
			case "additional_tools", "namespace", "tool_search_output":
				body, ok = rewriteToolArray(cfg, body, fmt.Sprintf("input.%d.tools", i))
				changed = changed || ok
				body, ok = rewriteToolArray(cfg, body, fmt.Sprintf("input.%d.children", i))
				changed = changed || ok
			}
		}
	}
	if input := gjson.GetBytes(body, "input"); input.Exists() && input.IsArray() {
		// Outputs carry no tool name, so collect the bridged call ids first
		// (order-independent) and rewrite only their matching outputs.
		bridged := map[string]struct{}{}
		for _, item := range input.Array() {
			if item.Get("type").String() == "custom_tool_call" && matchesAny(cfg.Tools, item.Get("name").String()) {
				bridged[item.Get("call_id").String()] = struct{}{}
			}
		}
		for i, item := range input.Array() {
			switch item.Get("type").String() {
			case "custom_tool_call":
				if !matchesAny(cfg.Tools, item.Get("name").String()) {
					continue
				}
				callID := item.Get("call_id").String()
				rawInput := item.Get("input").String()
				if strings.EqualFold(item.Get("name").String(), "apply_patch") {
					rawInput = patchenv.Normalize(rawInput)
				}
				wrapped, _ := json.Marshal(map[string]string{"input": rawInput})
				fc := map[string]any{
					"type":      "function_call",
					"id":        "fc_" + callID,
					"call_id":   callID,
					"name":      item.Get("name").String(),
					"arguments": string(wrapped),
				}
				if st := item.Get("status"); st.Exists() {
					fc["status"] = st.String()
				}
				raw, _ := json.Marshal(fc)
				if next, errSet := sjson.SetRawBytes(body, fmt.Sprintf("input.%d", i), raw); errSet == nil {
					body = next
					changed = true
				}
			case "custom_tool_call_output":
				callID := item.Get("call_id").String()
				if _, ok := bridged[callID]; !ok {
					continue
				}
				fco := []byte(`{"type":"function_call_output","call_id":""}`)
				fco, _ = sjson.SetBytes(fco, "call_id", callID)
				if out := item.Get("output"); out.Exists() {
					fco, _ = sjson.SetRawBytes(fco, "output", []byte(out.Raw))
				} else {
					fco, _ = sjson.SetBytes(fco, "output", "")
				}
				if st := item.Get("status"); st.Exists() {
					fco, _ = sjson.SetBytes(fco, "status", st.String())
				}
				if next, errSet := sjson.SetRawBytes(body, fmt.Sprintf("input.%d", i), fco); errSet == nil {
					body = next
					changed = true
				}
			}
		}
	}
	return body, changed
}

// orphanRepairBackendEnabled scopes orphan repair strictly to the selected Kimi
// backend/model, independent of backend_claude / backend_xai custom-tool gates.
func orphanRepairBackendEnabled(cfg pluginConfig, toFormat, requestedModel, execModel string, body []byte) bool {
	if !cfg.RepairOrphanToolOutputs || !cfg.BackendKimi {
		return false
	}
	toFormat = strings.ToLower(strings.TrimSpace(toFormat))
	if toFormat != "openai-response" && toFormat != "kimi" {
		return false
	}
	return isKimiModel(requestedModel) || isKimiModel(execModel) || isKimiModel(gjson.GetBytes(body, "model").String())
}

// repairKimiOrphanToolOutputs rewrites function_call_output items whose call ID
// is empty into Kimi-compatible user messages. Item id is intentionally never
// treated as a call ID: Responses output item IDs (e.g. fco_... / ctco_...) are
// not tool call IDs. Runs only after rewriteRequestBody inside the Kimi-scoped
// after-auth gate.
func repairKimiOrphanToolOutputs(body []byte) ([]byte, bool) {
	if len(body) == 0 || !json.Valid(body) {
		return body, false
	}
	input := gjson.GetBytes(body, "input")
	if !input.Exists() || !input.IsArray() {
		return body, false
	}
	next := body
	changed := false
	for i, item := range input.Array() {
		if strings.TrimSpace(item.Get("type").String()) != "function_call_output" {
			continue
		}
		if orphanOutputCallID(item) != "" {
			continue
		}
		name := strings.TrimSpace(item.Get("name").String())
		if name == "" {
			name = "tool"
		}
		output := item.Get("output")
		outputText := ""
		switch {
		case !output.Exists() || output.Type == gjson.Null:
			outputText = "(empty)"
		case output.Type == gjson.String:
			if strings.TrimSpace(output.String()) == "" {
				outputText = "(empty)"
			} else {
				outputText = output.String()
			}
		default:
			if strings.TrimSpace(output.Raw) != "" {
				outputText = output.Raw
			} else if s := output.String(); strings.TrimSpace(s) != "" {
				outputText = s
			} else {
				outputText = "(empty)"
			}
		}
		msg := map[string]any{
			"type": "message",
			"role": "user",
			"content": []map[string]string{{
				"type": "input_text",
				"text": "Tool output from " + name + ":\n" + outputText,
			}},
		}
		raw, errMarshal := json.Marshal(msg)
		if errMarshal != nil {
			return body, false
		}
		replaced, errSet := sjson.SetRawBytes(next, fmt.Sprintf("input.%d", i), raw)
		if errSet != nil {
			return body, false
		}
		next = replaced
		changed = true
	}
	return next, changed
}

func orphanOutputCallID(item gjson.Result) string {
	for _, key := range []string{"call_id", "tool_call_id", "callId"} {
		if v := strings.TrimSpace(item.Get(key).String()); v != "" {
			return v
		}
	}
	return ""
}

// rewriteAgentMessages flattens Codex MultiAgentV2 agent_message items into
// portable message/user input. Kimi Responses passthrough 400s
// `item type "agent_message" is not supported` (CPA #4801, Magpie #4108).
func rewriteAgentMessages(body []byte) ([]byte, bool) {
	input := gjson.GetBytes(body, "input")
	if !input.Exists() || !input.IsArray() {
		return body, false
	}
	changed := false
	for i, item := range input.Array() {
		if item.Get("type").String() != "agent_message" {
			continue
		}
		raw, ok := agentMessageAsUser(item)
		if !ok {
			continue
		}
		next, errSet := sjson.SetRawBytes(body, fmt.Sprintf("input.%d", i), raw)
		if errSet != nil {
			continue
		}
		body = next
		changed = true
	}
	return body, changed
}

func agentMessageAsUser(item gjson.Result) ([]byte, bool) {
	content := item.Get("content")
	if !content.Exists() {
		return nil, false
	}
	author := strings.TrimSpace(item.Get("author").String())
	recipient := strings.TrimSpace(item.Get("recipient").String())
	parts := make([]json.RawMessage, 0, 4)
	if author != "" || recipient != "" {
		label := strings.TrimSpace("From " + author + " to " + recipient)
		prefix, errMarshal := json.Marshal(map[string]string{"type": "input_text", "text": label})
		if errMarshal != nil {
			return nil, false
		}
		parts = append(parts, prefix)
	}
	if content.IsArray() {
		for _, p := range content.Array() {
			parts = append(parts, json.RawMessage(p.Raw))
		}
	} else if content.Type == gjson.String {
		textPart, errMarshal := json.Marshal(map[string]string{"type": "input_text", "text": content.String()})
		if errMarshal != nil {
			return nil, false
		}
		parts = append(parts, textPart)
	} else {
		return nil, false
	}
	contentRaw, errMarshal := json.Marshal(parts)
	if errMarshal != nil {
		return nil, false
	}
	msg := []byte(`{"type":"message","role":"user"}`)
	msg, errSet := sjson.SetRawBytes(msg, "content", contentRaw)
	if errSet != nil {
		return nil, false
	}
	return msg, true
}

func rewriteToolArray(cfg pluginConfig, body []byte, path string) ([]byte, bool) {
	arr := gjson.GetBytes(body, path)
	if !arr.Exists() || !arr.IsArray() {
		return body, false
	}
	changed := false
	for i, tool := range arr.Array() {
		itemPath := fmt.Sprintf("%s.%d", path, i)
		switch tool.Get("type").String() {
		case "namespace":
			next, ok := rewriteToolArray(cfg, body, itemPath+".tools")
			body, changed = next, changed || ok
			next, ok = rewriteToolArray(cfg, body, itemPath+".children")
			body, changed = next, changed || ok
		case "custom":
			name := strings.TrimSpace(tool.Get("name").String())
			if name == "" || !matchesAny(cfg.Tools, name) {
				continue
			}
			raw, errMarshal := json.Marshal(customToolAsFunctionForTool(name, tool.Get("description").String(), tool.Get("format")))
			if errMarshal != nil {
				continue
			}
			if next, errSet := sjson.SetRawBytes(body, itemPath, raw); errSet == nil {
				body = next
				changed = true
			}
		}
	}
	return body, changed
}

func customToolAsFunction(name, description string) map[string]any {
	desc := strings.TrimSpace(description)
	if name == "apply_patch" {
		if desc == "" {
			desc = "Create, update, or delete files."
		}
		desc += "\nProvide the complete patch envelope as the `input` string argument for the freeform apply_patch tool." +
			"\nEnvelope lines must match EXACTLY (no trailing stars, no extra spaces, no quotes):" +
			"\n  First line: *** Begin Patch" +
			"\n  Last line:  *** End Patch" +
			"\nWRONG (client rejects): *** Begin Patch ***   or   *** End Patch ***" +
			"\nRIGHT: *** Begin Patch   and   *** End Patch" +
			"\nPatch format rules (violations make the patch fail to apply):" +
			"\n- Every context line and every \"-\" removal line MUST reproduce one ENTIRE line of the target file, byte-exact from first character to last, including all leading indentation. Never quote a fragment of a line." +
			"\n- To change part of a line, remove the whole original line with \"-\" and add the whole modified line with \"+\"." +
			"\n- Include up to 3 complete unchanged lines of context around each change so the hunk anchors uniquely."
	} else if desc == "" {
		desc = "Provide the complete raw tool payload as the `input` string argument."
	} else {
		desc += "\nProvide the complete raw tool payload as the `input` string argument."
	}
	return map[string]any{
		"type":        "function",
		"name":        name,
		"description": desc,
		"strict":      false,
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"input": map[string]any{
					"type":        "string",
					"description": "The complete raw tool input payload as plain text.",
				},
			},
			"required":             []string{"input"},
			"additionalProperties": false,
		},
	}
}

// collapseFunctionDescOnlyDuplicates runs BEFORE ktd preflight when explicitly enabled.
// It removes ONLY lower-priority duplicate type:"function" leaves when every field
// except description is canonically identical to an already-seen declaration of the
// same emitted name. Higher-priority original leaf (and its description) wins; all
// tool call/output history and call_ids are untouched. Any parameters/type/custom
// difference leaves the leaves intact for ktd strict preflight conflict (400).
func collapseFunctionDescOnlyDuplicates(body []byte) ([]byte, bool) {
	if len(body) == 0 || !json.Valid(body) {
		return body, false
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return body, false
	}
	type cand struct {
		path        string
		idx         int
		emittedName string
		typeName    string
		schemaKey   string
		pri         int
		direct      bool
		order       int
	}
	cands := make([]cand, 0)
	encounter := 0
	var visit func(arr gjson.Result, path string, nsName string, pri int)
	visit = func(arr gjson.Result, path string, nsName string, pri int) {
		if !arr.IsArray() {
			return
		}
		for i, el := range arr.Array() {
			if !el.IsObject() {
				continue
			}
			tn := strings.TrimSpace(el.Get("type").String())
			itemPath := fmt.Sprintf("%s.%d", path, i)
			if tn == "namespace" {
				ns := strings.TrimSpace(el.Get("name").String())
				if el.Get("tools").Exists() && el.Get("tools").Type != gjson.Null {
					visit(el.Get("tools"), itemPath+".tools", ns, pri)
				} else if el.Get("children").Exists() && el.Get("children").Type != gjson.Null {
					visit(el.Get("children"), itemPath+".children", ns, pri)
				}
				continue
			}
			if tn != "" && tn != "function" && tn != "custom" {
				continue
			}
			local := strings.TrimSpace(el.Get("name").String())
			if local == "" {
				local = strings.TrimSpace(el.Get("function.name").String())
			}
			if local == "" {
				continue
			}
			ord := encounter
			encounter++
			em := local
			if nsName != "" {
				em = ktdQualifyNamespaceToolName(nsName, local)
			}
			sk := "<non-function>"
			if tn == "function" {
				dec := json.NewDecoder(strings.NewReader(el.Raw))
				dec.UseNumber()
				var m map[string]any
				if errD := dec.Decode(&m); errD == nil {
					delete(m, "description")
					if kb, errM := json.Marshal(m); errM == nil {
						sum := sha256.Sum256(kb)
						sk = fmt.Sprintf("%x", sum[:])
					}
				}
			}
			cands = append(cands, cand{path: path, idx: i, emittedName: em, typeName: tn, schemaKey: sk, pri: pri, direct: nsName == "", order: ord})
		}
	}
	visit(root.Get("tools"), "tools", "", 0)
	type src struct {
		path string
		arr  gjson.Result
		ns   string
		pri  int
	}
	addSrc := make([]src, 0)
	searchSrc := make([]src, 0)
	nsSrc := make([]src, 0)
	inp := root.Get("input")
	if inp.IsArray() {
		for i, item := range inp.Array() {
			if !item.IsObject() {
				continue
			}
			it := item.Get("type")
			if it.Type != gjson.String {
				continue
			}
			switch it.String() {
			case "additional_tools":
				addSrc = append(addSrc, src{path: fmt.Sprintf("input.%d.tools", i), arr: item.Get("tools"), pri: 1})
			case "tool_search_output":
				ex := strings.TrimSpace(item.Get("execution").String())
				if ex == "" || ex == "client" {
					searchSrc = append(searchSrc, src{path: fmt.Sprintf("input.%d.tools", i), arr: item.Get("tools"), pri: 2})
				}
			case "namespace":
				ns := strings.TrimSpace(item.Get("name").String())
				if ns == "" {
					continue
				}
				if item.Get("tools").Exists() && item.Get("tools").Type != gjson.Null {
					nsSrc = append(nsSrc, src{path: fmt.Sprintf("input.%d.tools", i), arr: item.Get("tools"), ns: ns, pri: 3})
				} else if item.Get("children").Exists() && item.Get("children").Type != gjson.Null {
					nsSrc = append(nsSrc, src{path: fmt.Sprintf("input.%d.children", i), arr: item.Get("children"), ns: ns, pri: 3})
				}
			}
		}
	}
	for _, s := range addSrc {
		visit(s.arr, s.path, "", s.pri)
	}
	visit(root.Get("additional_tools"), "additional_tools", "", 1)
	for _, s := range searchSrc {
		visit(s.arr, s.path, "", s.pri)
	}
	for _, s := range nsSrc {
		visit(s.arr, s.path, s.ns, s.pri)
	}
	// Note: encounter counter for namespace sources ran in loop above after other sources;
	// sort by (pri, direct, order) so root pri0 wins over pri1 etc., stable within ties.
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].pri != cands[j].pri {
			return cands[i].pri < cands[j].pri
		}
		if cands[i].direct != cands[j].direct {
			return cands[i].direct
		}
		return cands[i].order < cands[j].order
	})
	type seenEntry struct {
		schemaKeys map[string]bool
	}
	seen := make(map[string]seenEntry)
	delByPath := make(map[string][]int)
	for _, c := range cands {
		prev, ok := seen[c.emittedName]
		if ok && c.typeName == "function" && c.schemaKey != "<non-function>" {
			if prev.schemaKeys[c.schemaKey] && len(prev.schemaKeys) == 1 {
				delByPath[c.path] = append(delByPath[c.path], c.idx)
				continue
			}
		}
		se := prev
		if se.schemaKeys == nil {
			se.schemaKeys = map[string]bool{}
		}
		se.schemaKeys[c.schemaKey] = true
		seen[c.emittedName] = se
	}
	if len(delByPath) == 0 {
		return body, false
	}
	work := body
	for pth, idxs := range delByPath {
		sort.Sort(sort.Reverse(sort.IntSlice(idxs)))
		for _, ix := range idxs {
			next, err := sjson.DeleteBytes(work, fmt.Sprintf("%s.%d", pth, ix))
			if err != nil {
				return body, false
			}
			work = next
		}
	}
	return work, true
}

// normalizeKimiToolSearchContainersForKimi runs AFTER ktd dedup/conflict checks succeed so
// Item223 source priorities and strict conflict guards are untouched. Kimi native /responses
// rejects client-only tool_search_call/tool_search_output input item types (verified upstream
// HTTP 400). Non-empty deduped tool_search_output.tools become additional_tools; wrappers with
// zero remaining tools and client search call records carry no tool declarations and are omitted.
func normalizeKimiAdditionalToolsItem(item gjson.Result) string {
	tools := item.Get("tools")
	if !tools.IsArray() {
		return ""
	}
	kept := make([]string, 0, len(tools.Array()))
	for _, t := range tools.Array() {
		if !t.IsObject() {
			continue
		}
		if t.Get("type").String() == "namespace" {
			ca := t.Get("tools")
			if !ca.IsArray() || len(ca.Array()) == 0 {
				// Empty namespace wrapper after dedup declares zero tools; Kimi rejects it.
				continue
			}
			nb := []byte(t.Raw)
			if r := t.Get("role"); r.Type == gjson.String && strings.TrimSpace(r.String()) != "" {
				_ = r
			}
			if d := t.Get("description"); d.Type != gjson.String || strings.TrimSpace(d.String()) == "" {
				nsName := strings.TrimSpace(t.Get("name").String())
				nb, _ = sjson.SetBytes(nb, "description", "Tools namespace "+nsName)
			}
			kept = append(kept, string(nb))
		} else {
			kept = append(kept, t.Raw)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	role := "developer"
	if r := item.Get("role"); r.Type == gjson.String && strings.TrimSpace(r.String()) != "" {
		role = r.String()
	}
	nb := []byte(item.Raw)
	nb, err := sjson.SetRawBytes(nb, "tools", []byte("["+strings.Join(kept, ",")+"]"))
	if err != nil {
		return ""
	}
	nb, err = sjson.SetBytes(nb, "role", role)
	if err != nil {
		return string(nb)
	}
	return string(nb)
}

func normalizeKimiToolSearchContainersForKimi(body []byte) ([]byte, bool) {
	input := gjson.GetBytes(body, "input")
	if !input.Exists() || !input.IsArray() {
		return body, false
	}
	arr := input.Array()
	out := make([]string, 0, len(arr))
	changed := false
	for _, item := range arr {
		switch item.Get("type").String() {
		case "additional_tools":
			nb := normalizeKimiAdditionalToolsItem(item)
			if nb == "" {
				changed = true
			} else if nb == item.Raw {
				out = append(out, item.Raw)
			} else {
				out = append(out, nb)
				changed = true
			}
		case "tool_search_output":
			t := item.Get("tools")
			if t.IsArray() && len(t.Array()) > 0 {
				pseudo := []byte(`{"type":"additional_tools"}`)
				pseudo, _ = sjson.SetRawBytes(pseudo, "tools", []byte(t.Raw))
				if r := item.Get("role"); r.Type == gjson.String && strings.TrimSpace(r.String()) != "" {
					pseudo, _ = sjson.SetBytes(pseudo, "role", r.String())
				}
				nb := normalizeKimiAdditionalToolsItem(gjson.ParseBytes(pseudo))
				if nb != "" {
					out = append(out, nb)
				}
			}
			changed = true
		case "tool_search_call":
			changed = true
		default:
			out = append(out, item.Raw)
		}
	}
	if !changed {
		return body, false
	}
	next, err := sjson.SetRawBytes(body, "input", []byte("["+strings.Join(out, ",")+"]"))
	if err != nil {
		return body, false
	}
	return next, true
}

// ---- response direction: function_call → custom_tool_call --------------------

// callTracker remembers which translated function_call item ids belong to
// custom tools so arguments.delta/done events (which carry no tool name) can be
// rewritten. Claude tool_use ids are globally unique, so a process-wide map is
// safe across concurrent streams.
type callTracker struct {
	mu      sync.Mutex // guards the map only; per-entry work uses entry.mu
	entries map[string]*trackEntry
}

// trackEntry incrementally decodes the {"input": "..."} wrapper that the
// interceptor's function schema imposes. Each arguments fragment is consumed
// exactly once (O(fragment) per delta), the undecoded tail carried across
// fragments is at most a few bytes, and total consumption is capped, so both
// CPU and memory are bounded regardless of patch size.
type trackEntry struct {
	mu       sync.Mutex
	callID   string
	toolName string
	seen     time.Time

	phase    int    // decodeSearchKey → decodeSeekQuote → decodeInValue → decodeDone/decodeFailed
	keyBuf   []byte // rolling tail while searching for the "input" key
	pend     []byte // undecoded tail of the value (incomplete escape sequence)
	consumed int64  // total fragment bytes fed, for the safety cap
}

const (
	decodeSearchKey = iota
	decodeSeekQuote
	decodeInValue
	decodeDone
	decodeFailed
)

const (
	inputKeyToken   = `"input"`
	decodeByteCap   = 8 << 20 // stop emitting deltas past 8 MiB of arguments
	trackerTTL      = 30 * time.Minute
	trackerGCTarget = 64
)

var tracker = &callTracker{entries: map[string]*trackEntry{}}

func customToolAsFunctionForTool(name, description string, format gjson.Result) map[string]any {
	out := customToolAsFunction(name, description)
	if !format.IsObject() || !strings.EqualFold(strings.TrimSpace(format.Get("type").String()), "grammar") {
		return out
	}
	syntax := strings.TrimSpace(format.Get("syntax").String())
	definition := format.Get("definition").String()
	if definition == "" {
		if nested := format.Get("grammar"); nested.IsObject() {
			if syntax == "" {
				syntax = strings.TrimSpace(nested.Get("syntax").String())
			}
			definition = nested.Get("definition").String()
		}
	}
	if strings.TrimSpace(definition) == "" {
		return out
	}
	header := "Input grammar:"
	if syntax != "" {
		header = "Input grammar (" + syntax + "):"
	}
	guidance := "Call this tool with a JSON object whose input field matches the following grammar.\n\n" + header + "\n" + definition
	desc, _ := out["description"].(string)
	out["description"] = strings.TrimRight(desc, " \t\r\n") + "\n\n" + guidance
	return out
}

func (t *callTracker) put(itemID, callID string) {
	t.putTool(itemID, callID, "")
}

func (t *callTracker) toolName(itemID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.entries[itemID]; ok {
		return e.toolName
	}
	return ""
}

func (t *callTracker) putTool(itemID, callID, toolName string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) >= trackerGCTarget {
		cutoff := time.Now().Add(-trackerTTL)
		for k, v := range t.entries {
			if v.seen.Before(cutoff) {
				delete(t.entries, k)
			}
		}
	}
	t.entries[itemID] = &trackEntry{callID: callID, toolName: toolName, seen: time.Now()}
}

func (t *callTracker) lookup(itemID string) (*trackEntry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.entries[itemID]
	return entry, ok
}

func (t *callTracker) get(itemID string) (string, bool) {
	entry, ok := t.lookup(itemID)
	if !ok {
		return "", false
	}
	return entry.callID, true
}

// appendDelta feeds one raw arguments fragment and returns the newly decoded
// portion of the unwrapped input string, so streamed deltas concatenate to
// exactly the value later carried by custom_tool_call_input.done.
func (t *callTracker) appendDelta(itemID, fragment string) (callID, newPart string, ok bool) {
	entry, found := t.lookup(itemID)
	if !found {
		return "", "", false
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	entry.seen = time.Now()
	entry.consumed += int64(len(fragment))
	if entry.consumed > decodeByteCap {
		entry.phase = decodeFailed
	}
	if entry.phase == decodeDone || entry.phase == decodeFailed {
		return entry.callID, "", true
	}
	return entry.callID, entry.consume(fragment), true
}

// consume advances the incremental decoder over one fragment and returns the
// decoded value bytes it yields. Malformed content flips the entry to
// decodeFailed: deltas go quiet and the done event stays authoritative.
func (e *trackEntry) consume(fragment string) string {
	var out strings.Builder
	data := fragment

	if e.phase == decodeSearchKey {
		e.keyBuf = append(e.keyBuf, data...)
		idx := strings.Index(string(e.keyBuf), inputKeyToken)
		if idx < 0 {
			if keep := len(inputKeyToken) - 1; len(e.keyBuf) > keep {
				e.keyBuf = e.keyBuf[len(e.keyBuf)-keep:]
			}
			return ""
		}
		data = string(e.keyBuf[idx+len(inputKeyToken):])
		e.keyBuf = nil
		e.phase = decodeSeekQuote
	}

	if e.phase == decodeSeekQuote {
		i := 0
		for i < len(data) && (data[i] == ' ' || data[i] == '\t' || data[i] == '\n' || data[i] == '\r' || data[i] == ':') {
			i++
		}
		if i >= len(data) {
			return ""
		}
		if data[i] != '"' {
			e.phase = decodeFailed
			return ""
		}
		data = data[i+1:]
		e.phase = decodeInValue
	}

	s := string(e.pend) + data
	e.pend = nil
	i := 0
	for i < len(s) {
		c := s[i]
		if c == '"' {
			e.phase = decodeDone
			break
		}
		if c != '\\' {
			// Copy a run of plain bytes in one go.
			j := i
			for j < len(s) && s[j] != '"' && s[j] != '\\' {
				j++
			}
			out.WriteString(s[i:j])
			i = j
			continue
		}
		if i+1 >= len(s) {
			e.pend = []byte(s[i:])
			break
		}
		switch s[i+1] {
		case '"', '\\', '/':
			out.WriteByte(s[i+1])
			i += 2
		case 'b':
			out.WriteByte('\b')
			i += 2
		case 'f':
			out.WriteByte('\f')
			i += 2
		case 'n':
			out.WriteByte('\n')
			i += 2
		case 'r':
			out.WriteByte('\r')
			i += 2
		case 't':
			out.WriteByte('\t')
			i += 2
		case 'u':
			if i+6 > len(s) {
				e.pend = []byte(s[i:])
				i = len(s)
				break
			}
			code, errParse := strconv.ParseUint(s[i+2:i+6], 16, 32)
			if errParse != nil {
				e.phase = decodeFailed
				return out.String()
			}
			if code >= 0xD800 && code <= 0xDBFF {
				// High surrogate: need the paired \uXXXX low surrogate.
				if i+12 > len(s) {
					e.pend = []byte(s[i:])
					i = len(s)
					break
				}
				if s[i+6] != '\\' || s[i+7] != 'u' {
					e.phase = decodeFailed
					return out.String()
				}
				low, errLow := strconv.ParseUint(s[i+8:i+12], 16, 32)
				if errLow != nil {
					e.phase = decodeFailed
					return out.String()
				}
				out.WriteRune(utf16.DecodeRune(rune(code), rune(low)))
				i += 12
			} else {
				out.WriteRune(rune(code))
				i += 6
			}
		default:
			e.phase = decodeFailed
			return out.String()
		}
	}
	return out.String()
}

func (t *callTracker) drop(itemID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, itemID)
}

func normalizeResponseAfter(raw []byte) ([]byte, error) {
	cfg := loadedConfig()
	if !cfg.Enabled {
		return okEnvelope(pluginapi.PayloadResponse{})
	}
	start := time.Now()
	// Hot path must NOT json.Unmarshal the whole envelope: OriginalRequest is
	// often 1MB+ base64 and sits before Body. Peek small head fields + Body
	// from the end (Body is last in host marshal order).
	fromFormat, toFormat, model, body, errPeek := peekResponseNormFields(raw)
	if errPeek != nil {
		return nil, errPeek
	}
	defer func() { noteStreamTiming(cfg, time.Since(start)) }()
	if len(body) == 0 {
		return okEnvelope(pluginapi.PayloadResponse{})
	}
	if !strings.EqualFold(toFormat, "openai-response") && !strings.EqualFold(toFormat, "kimi") {
		return okEnvelope(pluginapi.PayloadResponse{})
	}
	if !responseBackendEnabled(cfg, fromFormat, model, model) {
		return okEnvelope(pluginapi.PayloadResponse{})
	}
	// models:["*"] matches any non-empty model; host Model is enough for the
	// common path. If Model is empty we only continue when a rewriteable event
	// forces OriginalRequest load below.
	if model != "" && !matchesAny(cfg.Models, model) {
		return okEnvelope(pluginapi.PayloadResponse{})
	}

	var newBody []byte
	var changed bool
	if isSSEChunk(body) {
		event := sseEventType(body)
		if !sseEventMaybeApplyPatch(event) {
			return okEnvelope(pluginapi.PayloadResponse{})
		}
		// arguments.delta/done only need the in-memory tracker, not tool names
		// or OriginalRequest. This is the dominant stream volume after a patch
		// tool call starts, and also skips all non-tracked noise cheaply.
		if event == "response.function_call_arguments.delta" || event == "response.function_call_arguments.done" {
			newBody, changed = rewriteSSEChunk(body, nil)
		} else {
			// output_item.* / completed: only load OriginalRequest when the chunk
			// actually mentions a function_call we might bridge.
			if event != "response.completed" && !sseChunkHasFunctionCall(body) {
				return okEnvelope(pluginapi.PayloadResponse{})
			}
			if event == "response.completed" && !bytesContainsFunctionCall(body) {
				return okEnvelope(pluginapi.PayloadResponse{})
			}
			orig, errOrig := extractOriginalRequest(raw)
			if errOrig != nil {
				return nil, errOrig
			}
			origModel := gjson.GetBytes(orig, "model").String()
			if model == "" && !matchesAny(cfg.Models, origModel) {
				return okEnvelope(pluginapi.PayloadResponse{})
			}
			names := customToolNames(cfg, orig)
			if len(names) == 0 {
				return okEnvelope(pluginapi.PayloadResponse{})
			}
			newBody, changed = rewriteSSEChunk(body, names)
		}
	} else {
		if !bytesContainsFunctionCall(body) {
			return okEnvelope(pluginapi.PayloadResponse{})
		}
		orig, errOrig := extractOriginalRequest(raw)
		if errOrig != nil {
			return nil, errOrig
		}
		origModel := gjson.GetBytes(orig, "model").String()
		if !matchesAny(cfg.Models, model) && !matchesAny(cfg.Models, origModel) {
			return okEnvelope(pluginapi.PayloadResponse{})
		}
		names := customToolNames(cfg, orig)
		if len(names) == 0 {
			return okEnvelope(pluginapi.PayloadResponse{})
		}
		newBody, changed = rewriteNonStreamBody(body, names)
	}
	if !changed {
		return okEnvelope(pluginapi.PayloadResponse{})
	}
	return okEnvelope(pluginapi.PayloadResponse{Body: newBody})
}

// peekResponseNormFields reads FromFormat/ToFormat/Model/Body without decoding
// OriginalRequest. Body is located from the end (host marshals it last).
func peekResponseNormFields(raw []byte) (fromFormat, toFormat, model string, body []byte, err error) {
	fromFormat, _ = jsonStringField(raw, "FromFormat")
	toFormat, _ = jsonStringField(raw, "ToFormat")
	model, _ = jsonStringField(raw, "Model")
	body, err = jsonBytesFieldLast(raw, "Body")
	return fromFormat, toFormat, model, body, err
}

// jsonStringField finds `"Key":"..."` near the start of the object (small fields).
func jsonStringField(raw []byte, key string) (string, bool) {
	needle := []byte(`"` + key + `":"`)
	i := bytes.Index(raw, needle)
	if i < 0 {
		needle = []byte(`"` + key + `": "`)
		i = bytes.Index(raw, needle)
		if i < 0 {
			return "", false
		}
	}
	start := i + len(needle)
	end, ok := jsonStringEnd(raw, start)
	if !ok {
		return "", false
	}
	s, errUnquote := strconv.Unquote(`"` + string(raw[start:end]) + `"`)
	if errUnquote != nil {
		// field values for formats/models are plain ASCII without escapes
		return string(raw[start:end]), true
	}
	return s, true
}

// jsonBytesFieldLast finds the last `"Key":"<base64>"` (Body is last field).
func jsonBytesFieldLast(raw []byte, key string) ([]byte, error) {
	needle := []byte(`"` + key + `":"`)
	i := bytes.LastIndex(raw, needle)
	if i < 0 {
		needle = []byte(`"` + key + `": "`)
		i = bytes.LastIndex(raw, needle)
		if i < 0 {
			return nil, nil
		}
	}
	start := i + len(needle)
	end, ok := jsonStringEnd(raw, start)
	if !ok {
		return nil, fmt.Errorf("truncated JSON string for %s", key)
	}
	// encoding/json encodes []byte as standard base64
	out := make([]byte, base64.StdEncoding.DecodedLen(end-start))
	n, errDecode := base64.StdEncoding.Decode(out, raw[start:end])
	if errDecode != nil {
		return nil, errDecode
	}
	return out[:n], nil
}

func jsonStringEnd(raw []byte, start int) (int, bool) {
	for i := start; i < len(raw); i++ {
		c := raw[i]
		if c == '\\' {
			i++
			continue
		}
		if c == '"' {
			return i, true
		}
	}
	return 0, false
}

// extractOriginalRequest base64-decodes only OriginalRequest when a rewrite may
// need tool declarations. Text deltas never call this.
func extractOriginalRequest(raw []byte) ([]byte, error) {
	// First occurrence; sits before the huge value so Index stops early on the key.
	out, err := jsonBytesFieldFirst(raw, "OriginalRequest")
	if err != nil {
		return nil, err
	}
	return out, nil
}

func jsonBytesFieldFirst(raw []byte, key string) ([]byte, error) {
	needle := []byte(`"` + key + `":"`)
	i := bytes.Index(raw, needle)
	if i < 0 {
		needle = []byte(`"` + key + `": "`)
		i = bytes.Index(raw, needle)
		if i < 0 {
			return nil, nil
		}
	}
	start := i + len(needle)
	end, ok := jsonStringEnd(raw, start)
	if !ok {
		return nil, fmt.Errorf("truncated JSON string for %s", key)
	}
	out := make([]byte, base64.StdEncoding.DecodedLen(end-start))
	n, errDecode := base64.StdEncoding.Decode(out, raw[start:end])
	if errDecode != nil {
		return nil, errDecode
	}
	return out[:n], nil
}

// streamTimingAgg is updated only when debug_stream_timing is enabled.
var streamTimingAgg struct {
	mu      sync.Mutex
	count   int64
	sumNs   int64
	maxNs   int64
	lastLog time.Time
}

func noteStreamTiming(cfg pluginConfig, d time.Duration) {
	if !cfg.DebugStreamTiming {
		return
	}
	ns := d.Nanoseconds()
	streamTimingAgg.mu.Lock()
	defer streamTimingAgg.mu.Unlock()
	streamTimingAgg.count++
	streamTimingAgg.sumNs += ns
	if ns > streamTimingAgg.maxNs {
		streamTimingAgg.maxNs = ns
	}
	now := time.Now()
	if streamTimingAgg.count < 200 && now.Sub(streamTimingAgg.lastLog) < 2*time.Second {
		return
	}
	avg := streamTimingAgg.sumNs / streamTimingAgg.count
	fmt.Fprintf(os.Stderr, "[cpa-apply-patch] stream_timing n=%d avg_us=%d max_us=%d\n",
		streamTimingAgg.count, avg/1000, streamTimingAgg.maxNs/1000)
	streamTimingAgg.count = 0
	streamTimingAgg.sumNs = 0
	streamTimingAgg.maxNs = 0
	streamTimingAgg.lastLog = now
}

// sseEventType returns the Responses API event name for an SSE chunk, or "".
func sseEventType(chunk []byte) string {
	s := string(chunk)
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if strings.HasPrefix(trimmed, "event:") {
		if dataIdx := strings.Index(s, "\ndata: "); dataIdx >= 0 {
			return strings.TrimSpace(s[len("event: "):dataIdx])
		}
		// bare event line — no payload this frame
		line := trimmed
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
		}
		return strings.TrimSpace(strings.TrimPrefix(line, "event:"))
	}
	if strings.HasPrefix(trimmed, "data:") {
		data := strings.TrimSpace(trimmed[len("data:"):])
		return gjson.Get(data, "type").String()
	}
	return ""
}

func sseEventMaybeApplyPatch(event string) bool {
	switch event {
	case "response.output_item.added",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.output_item.done",
		"response.completed":
		return true
	default:
		return false
	}
}

func sseChunkHasFunctionCall(chunk []byte) bool {
	// item.type is present on output_item.added/done frames we care about.
	return strings.Contains(string(chunk), `"type":"function_call"`) ||
		strings.Contains(string(chunk), `"type": "function_call"`)
}

func bytesContainsFunctionCall(body []byte) bool {
	return strings.Contains(string(body), `"type":"function_call"`) ||
		strings.Contains(string(body), `"type": "function_call"`)
}

// customToolNames collects (lowercased) the tool names that were bridged for
// this request. CPA overwrites OriginalRequest with the interceptor's output,
// so a bridged tool appears either as its original type=custom declaration
// (paths without interception) or as the interceptor's function form, which is
// recognized by its exact {"input": string} schema fingerprint. A client's own
// same-name function tool with a different schema matches neither and its
// responses are left alone.
func customToolNames(cfg pluginConfig, originalRequest []byte) map[string]string {
	names := map[string]string{}
	collectBridgedToolNames(cfg, gjson.GetBytes(originalRequest, "tools"), "", names)
	collectBridgedToolNames(cfg, gjson.GetBytes(originalRequest, "additional_tools"), "", names)
	if input := gjson.GetBytes(originalRequest, "input"); input.Exists() && input.IsArray() {
		for _, item := range input.Array() {
			switch item.Get("type").String() {
			case "additional_tools", "namespace", "tool_search_output":
				ns := strings.TrimSpace(item.Get("name").String())
				collectBridgedToolNames(cfg, item.Get("tools"), ns, names)
				collectBridgedToolNames(cfg, item.Get("children"), ns, names)
			}
		}
	}
	return names
}

func collectBridgedToolNames(cfg pluginConfig, tools gjson.Result, namespace string, names map[string]string) {
	if !tools.Exists() || !tools.IsArray() {
		return
	}
	for _, tool := range tools.Array() {
		switch tool.Get("type").String() {
		case "namespace":
			ns := strings.TrimSpace(tool.Get("name").String())
			if ns == "" {
				ns = namespace
			}
			collectBridgedToolNames(cfg, tool.Get("tools"), ns, names)
			collectBridgedToolNames(cfg, tool.Get("children"), ns, names)
		case "custom", "function":
			name := strings.TrimSpace(tool.Get("name").String())
			if name == "" || !matchesAny(cfg.Tools, name) {
				continue
			}
			if tool.Get("type").String() == "function" && !isBridgedFunctionSchema(tool) {
				continue
			}
			key := strings.ToLower(name)
			names[key] = namespace
			if ns := strings.ToLower(strings.TrimSpace(namespace)); ns != "" {
				names[ns+"__"+key] = namespace
				names[ns+"."+key] = namespace
			}
		}
	}
}

func lookupBridgedTool(names map[string]string, name string) (namespace string, ok bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return "", false
	}
	if ns, found := names[key]; found {
		return ns, true
	}
	if i := strings.LastIndex(key, "__"); i >= 0 {
		if ns, found := names[key[i+2:]]; found {
			return ns, true
		}
	}
	if i := strings.LastIndex(key, "."); i >= 0 {
		local := key[i+1:]
		if ns, found := names[local]; found {
			prefix := key[:i]
			if ns == "" || strings.EqualFold(strings.TrimSpace(ns), prefix) {
				return ns, true
			}
		}
	}
	return "", false
}

// isBridgedFunctionSchema reports whether a function tool declaration carries
// the exact parameter schema produced by customToolAsFunction.
func isBridgedFunctionSchema(tool gjson.Result) bool {
	params := tool.Get("parameters")
	if params.Get("type").String() != "object" {
		return false
	}
	if params.Get("additionalProperties").Exists() && params.Get("additionalProperties").Bool() {
		return false
	}
	req := params.Get("required")
	if !req.IsArray() || len(req.Array()) != 1 || req.Array()[0].String() != "input" {
		return false
	}
	props := params.Get("properties")
	if !props.IsObject() {
		return false
	}
	count := 0
	ok := true
	props.ForEach(func(key, value gjson.Result) bool {
		count++
		if key.String() != "input" || value.Get("type").String() != "string" {
			ok = false
		}
		return true
	})
	return ok && count == 1
}

func isSSEChunk(body []byte) bool {
	trimmed := strings.TrimLeft(string(body), " \t\r\n")
	// xAI (and some other executors) emit "event:" and "data:" as separate
	// stream chunks. Treat both as SSE so the response rewriter can act.
	return strings.HasPrefix(trimmed, "event:") || strings.HasPrefix(trimmed, "data:")
}

func rewriteSSEChunk(chunk []byte, names map[string]string) ([]byte, bool) {
	s := string(chunk)
	trimmed := strings.TrimLeft(s, " \t\r\n")
	// Bare event lines carry no payload; the following data line has the JSON.
	if strings.HasPrefix(trimmed, "event:") && !strings.Contains(s, "\ndata:") {
		return nil, false
	}

	event := ""
	data := ""
	suffix := ""
	if strings.HasPrefix(trimmed, "event:") {
		dataIdx := strings.Index(s, "\ndata: ")
		if dataIdx < 0 {
			return nil, false
		}
		event = strings.TrimSpace(s[len("event: "):dataIdx])
		data = s[dataIdx+len("\ndata: "):]
	} else if strings.HasPrefix(trimmed, "data:") {
		// Standalone data line (xAI stream path).
		rest := strings.TrimSpace(trimmed[len("data:"):])
		data = rest
		event = gjson.Get(data, "type").String()
	} else {
		return nil, false
	}

	for strings.HasSuffix(data, "\n") {
		data = data[:len(data)-1]
		suffix += "\n"
	}
	if event == "" {
		event = gjson.Get(data, "type").String()
	}

	switch event {
	case "response.output_item.added":
		item := gjson.Get(data, "item")
		if item.Get("type").String() != "function_call" {
			return nil, false
		}
		name := item.Get("name").String()
		ns, ok := lookupBridgedTool(names, name)
		if !ok {
			return nil, false
		}
		if i := strings.LastIndex(name, "__"); i >= 0 {
			name = name[i+2:]
		}
		callID := item.Get("call_id").String()
		tracker.putTool(item.Get("id").String(), callID, name)
		newItem := map[string]any{
			"id":      "ctc_" + callID,
			"type":    "custom_tool_call",
			"status":  "in_progress",
			"input":   "",
			"call_id": callID,
			"name":    name,
		}
		if ns != "" {
			newItem["namespace"] = ns
		}
		rawItem, _ := json.Marshal(newItem)
		newData, errSet := sjson.SetRaw(data, "item", string(rawItem))
		if errSet != nil {
			return nil, false
		}
		return assembleSSEData(event, newData, suffix, chunk), true

	case "response.function_call_arguments.delta":
		itemID := gjson.Get(data, "item_id").String()
		callID, newPart, ok := tracker.appendDelta(itemID, gjson.Get(data, "delta").String())
		if !ok {
			return nil, false
		}
		// Best-effort stream fix for the common Grok mistake so delta concat
		// stays close to the normalized done value. Spans that split mid-marker
		// are still corrected on .done / output_item.done.
		if strings.EqualFold(tracker.toolName(itemID), "apply_patch") {
			newPart = patchenv.NormalizeFragments(newPart)
		}
		payload := map[string]any{
			"type":            "response.custom_tool_call_input.delta",
			"sequence_number": gjson.Get(data, "sequence_number").Int(),
			"item_id":         "ctc_" + callID,
			"output_index":    gjson.Get(data, "output_index").Int(),
			"delta":           newPart,
		}
		rawPayload, _ := json.Marshal(payload)
		return assembleSSEData("response.custom_tool_call_input.delta", string(rawPayload), suffix, chunk), true

	case "response.function_call_arguments.done":
		itemID := gjson.Get(data, "item_id").String()
		callID, ok := tracker.get(itemID)
		if !ok {
			return nil, false
		}
		payload := map[string]any{
			"type":            "response.custom_tool_call_input.done",
			"sequence_number": gjson.Get(data, "sequence_number").Int(),
			"item_id":         "ctc_" + callID,
			"output_index":    gjson.Get(data, "output_index").Int(),
			"input":           unwrapCustomToolInputForTool(gjson.Get(data, "arguments").String(), tracker.toolName(itemID)),
		}
		rawPayload, _ := json.Marshal(payload)
		return assembleSSEData("response.custom_tool_call_input.done", string(rawPayload), suffix, chunk), true

	case "response.output_item.done":
		item := gjson.Get(data, "item")
		if item.Get("type").String() != "function_call" {
			return nil, false
		}
		name := item.Get("name").String()
		ns, ok := lookupBridgedTool(names, name)
		if !ok {
			return nil, false
		}
		if i := strings.LastIndex(name, "__"); i >= 0 {
			name = name[i+2:]
		}
		callID := item.Get("call_id").String()
		tracker.drop(item.Get("id").String())
		newItem := map[string]any{
			"id":      "ctc_" + callID,
			"type":    "custom_tool_call",
			"status":  "completed",
			"input":   unwrapCustomToolInputForTool(item.Get("arguments").String(), name),
			"call_id": callID,
			"name":    name,
		}
		if ns != "" {
			newItem["namespace"] = ns
		}
		rawItem, _ := json.Marshal(newItem)
		newData, errSet := sjson.SetRaw(data, "item", string(rawItem))
		if errSet != nil {
			return nil, false
		}
		return assembleSSEData(event, newData, suffix, chunk), true

	case "response.completed":
		newData, changed := rewriteOutputArray(data, "response.output", names)
		if !changed {
			return nil, false
		}
		return assembleSSEData(event, newData, suffix, chunk), true
	}
	return nil, false
}

// assembleSSEData rebuilds an SSE chunk. Standalone data lines (xAI) stay as
// data-only frames; combined event+data inputs keep both lines.
func assembleSSEData(event, data, suffix string, original []byte) []byte {
	trimmed := strings.TrimLeft(string(original), " \t\r\n")
	if strings.HasPrefix(trimmed, "data:") {
		return []byte("data: " + data + suffix)
	}
	return []byte("event: " + event + "\ndata: " + data + suffix)
}

func assembleSSE(event, data, suffix string) []byte {
	return []byte("event: " + event + "\ndata: " + data + suffix)
}

func rewriteNonStreamBody(body []byte, names map[string]string) ([]byte, bool) {
	s := string(body)
	if gjson.Get(s, "output").IsArray() {
		return toBytesChanged(rewriteOutputArray(s, "output", names))
	}
	if gjson.Get(s, "response.output").IsArray() {
		return toBytesChanged(rewriteOutputArray(s, "response.output", names))
	}
	return nil, false
}

func toBytesChanged(s string, changed bool) ([]byte, bool) {
	if !changed {
		return nil, false
	}
	return []byte(s), true
}

func rewriteOutputArray(doc, path string, names map[string]string) (string, bool) {
	output := gjson.Get(doc, path)
	if !output.IsArray() {
		return doc, false
	}
	changed := false
	for i, item := range output.Array() {
		if item.Get("type").String() != "function_call" {
			continue
		}
		name := item.Get("name").String()
		ns, ok := lookupBridgedTool(names, name)
		if !ok {
			continue
		}
		if i := strings.LastIndex(name, "__"); i >= 0 {
			name = name[i+2:]
		}
		callID := item.Get("call_id").String()
		status := item.Get("status").String()
		if status == "" {
			status = "completed"
		}
		newItem := map[string]any{
			"id":      "ctc_" + callID,
			"type":    "custom_tool_call",
			"status":  status,
			"input":   unwrapCustomToolInputForTool(item.Get("arguments").String(), name),
			"call_id": callID,
			"name":    name,
		}
		if ns != "" {
			newItem["namespace"] = ns
		}
		rawItem, _ := json.Marshal(newItem)
		next, errSet := sjson.SetRaw(doc, fmt.Sprintf("%s.%d", path, i), string(rawItem))
		if errSet != nil {
			continue
		}
		doc = next
		changed = true
	}
	return doc, changed
}

// unwrapCustomToolInput mirrors CPA's helper of the same name: the function
// arguments are {"input": "<raw payload>"}; unwrap to the raw string.
// apply_patch envelopes are normalized so Codex client verification accepts
// common model mistakes (trailing "***" on Begin/End lines).
func unwrapCustomToolInputForTool(arguments, localName string) string {
	raw := unwrapRawCustomToolInput(arguments)
	if strings.EqualFold(localName, "apply_patch") {
		return patchenv.Normalize(raw)
	}
	return raw
}

func unwrapCustomToolInput(arguments string) string {
	return patchenv.Normalize(unwrapRawCustomToolInput(arguments))
}

func unwrapRawCustomToolInput(arguments string) string {
	raw := arguments
	if v := gjson.Get(arguments, "input"); v.Exists() {
		if v.Type == gjson.String {
			raw = v.String()
		} else {
			raw = v.Raw
		}
	}
	return raw
}

// ---- envelope helpers --------------------------------------------------------

func okEnvelope(v any) ([]byte, error) {
	raw, errMarshal := json.Marshal(v)
	if errMarshal != nil {
		return nil, errMarshal
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
