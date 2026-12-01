package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestIsXAIModel(t *testing.T) {
	yes := []string{"grok-4.5", "Grok-4.3", "grok-composer-2.5-fast"}
	no := []string{"", "claude-opus-5", "gpt-5.6-sol", "codex-auto-review"}
	for _, m := range yes {
		if !isXAIModel(m) {
			t.Fatalf("expected xai model: %s", m)
		}
	}
	for _, m := range no {
		if isXAIModel(m) {
			t.Fatalf("did not expect xai model: %s", m)
		}
	}
}

func TestRequestBackendEnabled(t *testing.T) {
	cfg := defaultPluginConfig()
	if !requestBackendEnabled(cfg, "claude", "claude-opus-5", "claude-opus-5", []byte(`{"model":"claude-opus-5"}`)) {
		t.Fatal("claude backend should enable claude ToFormat")
	}
	if !requestBackendEnabled(cfg, "codex", "grok-4.5", "grok-4.5", []byte(`{"model":"grok-4.5"}`)) {
		t.Fatal("xai backend should enable grok on codex ToFormat")
	}
	if requestBackendEnabled(cfg, "codex", "gpt-5.6-sol", "gpt-5.6-sol", []byte(`{"model":"gpt-5.6-sol"}`)) {
		t.Fatal("gpt on codex ToFormat must not be bridged")
	}
	if !requestBackendEnabled(cfg, "openai-response", "kimi-k3.1-pro", "kimi-k3.1-pro", []byte(`{"model":"kimi-k3.1-pro"}`)) {
		t.Fatal("kimi backend should enable kimi on openai-response ToFormat")
	}
	if !requestBackendEnabled(cfg, "kimi", "gpt-6.1-sol", "kimi-k3.1-pro", []byte(`{"model":"gpt-6.1-sol"}`)) {
		t.Fatal("kimi ToFormat should enable backend_kimi")
	}
	if requestBackendEnabled(cfg, "openai-response", "gpt-6.1-sol", "gpt-6.1-sol", []byte(`{"model":"gpt-6.1-sol"}`)) {
		t.Fatal("gpt on openai-response ToFormat must not be bridged")
	}
	cfg.BackendXAI = false
	if requestBackendEnabled(cfg, "codex", "grok-4.5", "grok-4.5", []byte(`{"model":"grok-4.5"}`)) {
		t.Fatal("disabled xai backend must not bridge")
	}
	cfg.BackendKimi = false
	if requestBackendEnabled(cfg, "openai-response", "kimi-k3.1-pro", "kimi-k3.1-pro", []byte(`{"model":"kimi-k3.1-pro"}`)) {
		t.Fatal("disabled kimi backend must not bridge")
	}
}

func TestIsKimiModel(t *testing.T) {
	yes := []string{"kimi-k3.1-pro", "Kimi-k3-256k", "kimi-k2.8"}
	no := []string{"", "gpt-6.1-sol", "claude-opus-5", "grok-4.5"}
	for _, m := range yes {
		if !isKimiModel(m) {
			t.Fatalf("expected kimi model: %s", m)
		}
	}
	for _, m := range no {
		if isKimiModel(m) {
			t.Fatalf("did not expect kimi model: %s", m)
		}
	}
}

func TestConfigureKeepsBackendDefaults(t *testing.T) {
	yamlText := "tools:\n  - apply_patch\n"
	payload, _ := json.Marshal(map[string]string{
		"config_yaml": base64.StdEncoding.EncodeToString([]byte(yamlText)),
	})
	// pluginabi uses []byte which json encodes as base64; construct via struct
	raw, _ := json.Marshal(struct {
		ConfigYAML []byte `json:"config_yaml"`
	}{ConfigYAML: []byte(yamlText)})
	_ = payload
	if err := configure(raw); err != nil {
		t.Fatal(err)
	}
	cfg := loadedConfig()
	if !cfg.BackendClaude || !cfg.BackendXAI || !cfg.BackendKimi || !cfg.Enabled {
		t.Fatalf("defaults lost: %+v", cfg)
	}
	if len(cfg.Tools) != 1 || cfg.Tools[0] != "apply_patch" {
		t.Fatalf("tools=%v", cfg.Tools)
	}
}

func TestCustomToolNamesNestedExec(t *testing.T) {
	cfg := defaultPluginConfig()
	cfg.Tools = []string{"apply_patch", "exec"}
	orig := []byte(`{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"functions","tools":[{"type":"function","name":"exec","description":"Run JS","strict":false,"parameters":{"type":"object","properties":{"input":{"type":"string"}},"required":["input"],"additionalProperties":false}}]}]}`)
	names := customToolNames(cfg, orig)
	ns, ok := lookupBridgedTool(names, "exec")
	if !ok || ns != "functions" {
		t.Fatalf("nested exec not collected: %#v", names)
	}
	if _, ok := lookupBridgedTool(names, "functions__exec"); !ok {
		t.Fatal("functions__exec should resolve to exec")
	}
	if _, ok := lookupBridgedTool(names, "functions.exec"); !ok {
		t.Fatal("functions.exec should resolve to exec")
	}
}

func TestPluginRegistrationAdvertisesPassthroughIntercept(t *testing.T) {
	raw, err := json.Marshal(pluginRegistration())
	if err != nil {
		t.Fatal(err)
	}
	if gjson.GetBytes(raw, "capabilities.response_interceptor").Bool() != true {
		t.Fatalf("response_interceptor missing: %s", raw)
	}
	if gjson.GetBytes(raw, "capabilities.response_stream_interceptor").Bool() != true {
		t.Fatalf("response_stream_interceptor missing: %s", raw)
	}
}

func TestRewriteAgentMessagesKimi(t *testing.T) {
	cfg := defaultPluginConfig()
	in := []byte(`{"model":"kimi-k3.1-pro","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"do work"}]},{"type":"agent_message","author":"/root/scout","recipient":"/root","content":[{"type":"input_text","text":"Message Type: FINAL_ANSWER\nPayload: verified"}]}]}`)
	out, changed := rewriteRequestBody(cfg, in)
	if !changed {
		t.Fatal("expected agent_message rewrite")
	}
	if got := gjson.GetBytes(out, "input.1.type").String(); got != "message" {
		t.Fatalf("input.1.type=%q want message: %s", got, out)
	}
	if got := gjson.GetBytes(out, "input.1.role").String(); got != "user" {
		t.Fatalf("input.1.role=%q want user", got)
	}
	if gjson.GetBytes(out, "input.1.author").Exists() {
		t.Fatal("author must be dropped")
	}
	if got := gjson.GetBytes(out, "input.1.content.0.text").String(); !strings.Contains(got, "/root/scout") {
		t.Fatalf("missing author prefix: %s", out)
	}
	if got := gjson.GetBytes(out, "input.1.content.1.text").String(); !strings.Contains(got, "verified") {
		t.Fatalf("missing original text: %s", out)
	}
}

func TestRewriteAgentMessagesStringContent(t *testing.T) {
	in := []byte(`{"input":[{"type":"agent_message","content":"hello from child"}]}`)
	out, changed := rewriteAgentMessages(in)
	if !changed {
		t.Fatal("string content should flatten")
	}
	if got := gjson.GetBytes(out, "input.0.type").String(); got != "message" {
		t.Fatalf("type=%q", got)
	}
	if got := gjson.GetBytes(out, "input.0.content.0.text").String(); got != "hello from child" {
		t.Fatalf("content.0.text=%q", got)
	}
}

func TestRewriteNamespaceCustomExec(t *testing.T) {
	cfg := defaultPluginConfig()
	cfg.Tools = []string{"apply_patch", "exec"}
	in := []byte(`{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec","description":"Run a command"},{"type":"custom","name":"apply_patch"}]}]}`)
	out, changed := rewriteRequestBody(cfg, in)
	if !changed {
		t.Fatal("expected namespace custom tools to be rewritten")
	}
	if gjson.GetBytes(out, "tools.0.tools.0.type").String() != "function" || gjson.GetBytes(out, "tools.0.tools.0.name").String() != "exec" {
		t.Fatalf("exec not rewritten: %s", out)
	}
	if gjson.GetBytes(out, "tools.0.tools.1.type").String() != "function" || gjson.GetBytes(out, "tools.0.tools.1.name").String() != "apply_patch" {
		t.Fatalf("apply_patch not rewritten: %s", out)
	}
	in2 := []byte(`{"additional_tools":[{"type":"custom","name":"exec"}]}`)
	out2, changed2 := rewriteRequestBody(cfg, in2)
	if !changed2 || gjson.GetBytes(out2, "additional_tools.0.type").String() != "function" {
		t.Fatalf("additional_tools exec not rewritten: %s", out2)
	}
}
