package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

func k400YAMLConfig(t *testing.T, flags map[string]bool) {
	t.Helper()
	lines := []string{
		"enabled: true",
		"backend_claude: true",
		"backend_xai: true",
		"backend_kimi: true",
		`models: ["*"]`,
		`tools: ["apply_patch", "exec"]`,
	}
	for _, k := range []string{"repair_orphan_tool_outputs", "kimi400_manifest", "kimi_reasoning_input_compat", "kimi_agent_message_content_compat"} {
		if v, ok := flags[k]; ok {
			if v {
				lines = append(lines, k+": true")
			} else {
				lines = append(lines, k+": false")
			}
		}
	}
	configureOrphanYAML(t, strings.Join(lines, "\n")+"\n")
	t.Cleanup(func() { configureOrphanYAML(t, "enabled: true\n") })
}

func k400EffectiveBody(t *testing.T, req pluginapi.RequestInterceptRequest) []byte {
	t.Helper()
	resp := runAfterAuthRPC(t, req)
	if len(resp.Body) == 0 {
		return req.Body
	}
	return resp.Body
}

func k400KimiReq(body string) pluginapi.RequestInterceptRequest {
	return pluginapi.RequestInterceptRequest{
		SourceFormat:   "openai-response",
		ToFormat:       "openai-response",
		Model:          "kimi-k3.1-pro(max)",
		RequestedModel: "gpt-6.1-sol",
		Stream:         false,
		Body:           []byte(body),
	}
}

func TestKimi400DefaultsAndOverlay(t *testing.T) {
	configureOrphanYAML(t, "enabled: true\n")
	t.Cleanup(func() { configureOrphanYAML(t, "enabled: true\n") })
	cfg := loadedConfig()
	if cfg.Kimi400Manifest || cfg.KimiReasoningInputCompat || cfg.KimiAgentMessageContentCompat {
		t.Fatalf("k400 flags must default false, got %+v", cfg)
	}

	wantFields := map[string]bool{"kimi400_manifest": false, "kimi_reasoning_input_compat": false, "kimi_agent_message_content_compat": false}
	for _, f := range pluginRegistration().Metadata.ConfigFields {
		if _, ok := wantFields[f.Name]; ok {
			if f.Type != pluginapi.ConfigFieldTypeBoolean {
				t.Fatalf("config field %s type = %v, want boolean", f.Name, f.Type)
			}
			delete(wantFields, f.Name)
		}
	}
	if len(wantFields) != 0 {
		t.Fatalf("missing k400 config fields in registration: %v", wantFields)
	}

	configureOrphanYAML(t, "kimi400_manifest: true\n")
	cfg = loadedConfig()
	if !cfg.Kimi400Manifest || cfg.KimiReasoningInputCompat || cfg.KimiAgentMessageContentCompat {
		t.Fatalf("partial overlay must only enable manifest: %+v", cfg)
	}

	badRaw, errMarshal := json.Marshal(lifecycleRequest{ConfigYAML: []byte("kimi_reasoning_input_compat: [bad")})
	if errMarshal != nil {
		t.Fatalf("marshal bad yaml envelope: %v", errMarshal)
	}
	if err := configure(badRaw); err == nil {
		t.Fatal("expected configure error on malformed yaml")
	}
	cfgAfter := loadedConfig()
	if !cfgAfter.Kimi400Manifest || cfgAfter.KimiReasoningInputCompat {
		t.Fatalf("failed configure must preserve previous config, got %+v", cfgAfter)
	}
}

func TestKimi400NonKimiByteIdenticalWithFlagsOn(t *testing.T) {
	body := `{"model":"gpt-6.1-sol","tools":[{"type":"custom","name":"exec","description":"desc","format":{"type":"grammar","syntax":"lark","definition":"x"}}],"input":[` +
		`{"type":"agent_message","author":"a","recipient":"b","content":[{"type":"input_text","text":"hello"},{"type":"encrypted_content","encrypted_content":"ENC"}]},` +
		`{"type":"reasoning","id":"rs1","content":null,"encrypted_content":"ENC2","summary":[{"type":"summary_text","text":"sum"}]},` +
		`{"type":"function_call_output","id":"fco1","output":"orphan text"}` +
		`]}`

	k400YAMLConfig(t, map[string]bool{"repair_orphan_tool_outputs": true})
	cases := []pluginapi.RequestInterceptRequest{
		{SourceFormat: "openai-response", ToFormat: "codex", Model: "gpt-6.1-sol", RequestedModel: "gpt-6.1-sol", Body: []byte(body)},
		{SourceFormat: "openai-response", ToFormat: "openai-response", Model: "gpt-6.1-sol", RequestedModel: "gpt-6.1-sol", Body: []byte(body)},
		{SourceFormat: "openai-response", ToFormat: "claude", Model: "claude-sonnet-4-6", RequestedModel: "gpt-6.1-sol", Body: []byte(body)},
		{SourceFormat: "openai-response", ToFormat: "codex", Model: "grok-4.7", RequestedModel: "grok-4.7", Body: []byte(body)},
	}
	baseline := make([][]byte, len(cases))
	for i, c := range cases {
		baseline[i] = k400EffectiveBody(t, c)
	}

	k400YAMLConfig(t, map[string]bool{
		"repair_orphan_tool_outputs":        true,
		"kimi400_manifest":                  true,
		"kimi_reasoning_input_compat":       true,
		"kimi_agent_message_content_compat": true,
	})
	for i, c := range cases {
		got := k400EffectiveBody(t, c)
		if !bytes.Equal(got, baseline[i]) {
			t.Fatalf("case %d (%s -> %s model %s) changed when k400 flags enabled on non-Kimi route:\n got=%s\nwant=%s", i, c.SourceFormat, c.ToFormat, c.Model, got, baseline[i])
		}
	}
}

func TestKimi400ReasoningInputCompat(t *testing.T) {
	k400YAMLConfig(t, map[string]bool{"kimi_reasoning_input_compat": true})
	body := `{"model":"kimi-k3.1-pro(max)","input":[` +
		`{"type":"reasoning","id":"rs1","content":null,"encrypted_content":"ENC_FOREIGN","summary":[{"type":"summary_text","text":"SUM_KEEP"}]},` +
		`{"type":"reasoning","id":"rs2","content":[{"type":"reasoning_text","text":"CONTENT_KEEP"}],"encrypted_content":null},` +
		`{"type":"function_call_output","id":"fco_orphan","output":"KEEP_ORPHAN_UNTOUCHED_WHEN_ORPHAN_FLAG_OFF"}` +
		`]}`
	out := k400EffectiveBody(t, k400KimiReq(body))
	g := gjson.ParseBytes(out)
	items := g.Get("input").Array()
	if len(items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(items))
	}
	if items[0].Get("encrypted_content").Exists() || items[0].Get("content").Raw != "" {
		t.Fatalf("item 0 must drop encrypted_content and null content: %s", items[0].Raw)
	}
	if items[0].Get("summary.0.text").String() != "SUM_KEEP" || items[0].Get("id").String() != "rs1" {
		t.Fatalf("item 0 summary/id not preserved: %s", items[0].Raw)
	}
	if items[1].Get("encrypted_content").Exists() {
		t.Fatalf("item 1 null encrypted_content must be removed: %s", items[1].Raw)
	}
	if items[1].Get("content.0.text").String() != "CONTENT_KEEP" {
		t.Fatalf("item 1 non-null content must be preserved: %s", items[1].Raw)
	}
	if items[2].Get("type").String() != "function_call_output" || items[2].Get("output").String() != "KEEP_ORPHAN_UNTOUCHED_WHEN_ORPHAN_FLAG_OFF" {
		t.Fatalf("orphan repair flag off: item 2 must be untouched, got %s", items[2].Raw)
	}
}

func TestKimi400AgentMessageContentCompat(t *testing.T) {
	k400YAMLConfig(t, map[string]bool{"kimi_agent_message_content_compat": true})
	body := `{"model":"kimi-k3.1-pro(max)","input":[` +
		`{"type":"agent_message","author":"a1","recipient":"b1","content":[{"type":"input_text","text":"TEXT_ONE"},{"type":"encrypted_content","encrypted_content":"ENC_BLOB"}]},` +
		`{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"ENC_ONLY"}]},` +
		`{"type":"agent_message","content":"STR_TEXT"}` +
		`]}`
	out := k400EffectiveBody(t, k400KimiReq(body))
	g := gjson.ParseBytes(out)
	items := g.Get("input").Array()
	if len(items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(items))
	}
	for i, it := range items {
		if it.Get("type").String() != "message" || it.Get("role").String() != "user" {
			t.Fatalf("item %d not user message: %s", i, it.Raw)
		}
		if strings.Contains(it.Raw, "encrypted_content") || strings.Contains(it.Raw, "ENC_") {
			t.Fatalf("item %d still carries encrypted_content: %s", i, it.Raw)
		}
	}
	c0 := items[0].Get("content").Array()
	if len(c0) != 2 || !strings.Contains(c0[0].Get("text").String(), "a1") || c0[1].Get("text").String() != "TEXT_ONE" {
		t.Fatalf("item 0 parts mismatch: %s", items[0].Raw)
	}
	c1 := items[1].Get("content").Array()
	if len(c1) != 1 || c1[0].Get("type").String() != "input_text" || c1[0].Get("text").String() == "" {
		t.Fatalf("item 1 must have non-empty placeholder text part: %s", items[1].Raw)
	}
	c2 := items[2].Get("content").Array()
	if len(c2) != 1 || c2[0].Get("text").String() != "STR_TEXT" {
		t.Fatalf("item 2 string content mismatch: %s", items[2].Raw)
	}
}

func TestKimi400AllFlagsPreserveOrphanBridgeAndPassthrough(t *testing.T) {
	k400YAMLConfig(t, map[string]bool{
		"repair_orphan_tool_outputs":        true,
		"kimi400_manifest":                  false,
		"kimi_reasoning_input_compat":       true,
		"kimi_agent_message_content_compat": true,
	})
	body := `{"model":"kimi-k3.1-pro(max)","input":[` +
		`{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions","description":"ns","tools":[` +
		`{"type":"custom","name":"exec","description":"exec desc","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}},` +
		`{"type":"custom","name":"apply_patch","description":"patch desc","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}},` +
		`{"type":"function","name":"wait","description":"w","parameters":{"type":"object","properties":{}}}` +
		`]}]},` +
		`{"type":"custom_tool_call","id":"ctc_1","call_id":"call_exec_1","name":"exec","input":"RAW_EXEC_INPUT","status":"completed"},` +
		`{"type":"custom_tool_call_output","id":"ctco_1","call_id":"call_exec_1","output":"EXEC_OUT"},` +
		`{"type":"function_call_output","id":"fco_orphan","name":"codex_app","output":"ORPHAN_TEXT_KEEP"},` +
		`{"type":"reasoning","id":"rs_1","encrypted_content":"ENC_R","content":null,"summary":[{"type":"summary_text","text":"SUM_R"}]},` +
		`{"type":"agent_message","author":"x","recipient":"y","content":[{"type":"input_text","text":"AGENT_TXT"},{"type":"encrypted_content","encrypted_content":"ENC_AM"}]}` +
		`]}`

	orig := []byte(body)
	out := k400EffectiveBody(t, k400KimiReq(body))
	if !json.Valid(out) {
		t.Fatal("output not valid JSON")
	}

	// 1. Custom tools in nested namespace bridged to {"input": string} functions.
	nsTools := gjson.GetBytes(out, "input.0.tools.0.tools")
	if nsTools.Get("0.type").String() != "function" || nsTools.Get("0.name").String() != "exec" || nsTools.Get("0.parameters.required.0").String() != "input" {
		t.Fatalf("exec custom tool not bridged: %s", nsTools.Get("0").Raw)
	}
	if nsTools.Get("1.type").String() != "function" || nsTools.Get("1.name").String() != "apply_patch" {
		t.Fatalf("apply_patch custom tool not bridged: %s", nsTools.Get("1").Raw)
	}
	if nsTools.Get("2.name").String() != "wait" || nsTools.Get("2.parameters.type").String() != "object" {
		t.Fatalf("ordinary function tool altered: %s", nsTools.Get("2").Raw)
	}

	// 2. custom_tool_call/output bridged and paired.
	items := gjson.GetBytes(out, "input").Array()
	foundBridgedFC := false
	foundBridgedFCO := false
	foundOrphanMsg := false
	foundAgentMsg := false
	for _, it := range items {
		switch it.Get("type").String() {
		case "function_call":
			if it.Get("call_id").String() == "call_exec_1" {
				foundBridgedFC = true
				if it.Get("name").String() != "exec" || !strings.Contains(it.Get("arguments").String(), "RAW_EXEC_INPUT") || it.Get("input").Exists() {
					t.Fatalf("bridged function_call malformed: %s", it.Raw)
				}
			}
		case "function_call_output":
			if it.Get("call_id").String() == "call_exec_1" {
				foundBridgedFCO = true
			}
			if it.Get("call_id").String() == "" {
				t.Fatalf("missing call_id output still present after orphan repair: %s", it.Raw)
			}
		case "message":
			allTxt := ""
			for _, p := range it.Get("content").Array() {
				allTxt += p.Get("text").String() + "\n"
			}
			if strings.Contains(allTxt, "Tool output from codex_app:") && strings.Contains(allTxt, "ORPHAN_TEXT_KEEP") {
				foundOrphanMsg = true
			}
			if strings.Contains(allTxt, "AGENT_TXT") {
				foundAgentMsg = true
			}
		}
	}
	if !foundBridgedFC || !foundBridgedFCO || !foundOrphanMsg || !foundAgentMsg {
		t.Fatalf("expected bridged call/output, orphan repair msg, and agent text; got %v %v %v %v", foundBridgedFC, foundBridgedFCO, foundOrphanMsg, foundAgentMsg)
	}
	if strings.Contains(string(out), "ENC_R") || strings.Contains(string(out), "ENC_AM") {
		t.Fatalf("encrypted_content leaked into Kimi body: flags output has ENC markers")
	}

	// 3. Passthrough response restore still maps function_call exec back to custom_tool_call exec.
	upstreamResp := `{"id":"resp_1","object":"response","status":"completed","output":[` +
		`{"type":"function_call","id":"fc_1","call_id":"call_new_1","name":"exec","arguments":"{\"input\":\"*** Begin Patch\\n*** End Patch\"}","status":"completed"}` +
		`]}`
	iraw, err := json.Marshal(interceptRPC{
		SourceFormat:    "openai-response",
		Model:           "kimi-k3.1-pro(max)",
		OriginalRequest: orig,
		RequestBody:     out,
		Body:            []byte(upstreamResp),
	})
	if err != nil {
		t.Fatalf("marshal interceptRPC: %v", err)
	}
	respRaw, err := interceptResponseAfter(iraw)
	if err != nil {
		t.Fatalf("interceptResponseAfter err: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(respRaw, &env); err != nil || !env.OK {
		t.Fatalf("interceptResponseAfter envelope failed: %s", respRaw)
	}
	var ir pluginapi.ResponseInterceptResponse
	if err := json.Unmarshal(env.Result, &ir); err != nil {
		t.Fatalf("decode ResponseInterceptResponse: %v", err)
	}
	restored := ir.Body
	if len(restored) == 0 {
		restored = []byte(upstreamResp)
	}
	r0 := gjson.GetBytes(restored, "output.0")
	if r0.Get("type").String() != "custom_tool_call" || r0.Get("name").String() != "exec" || !strings.Contains(r0.Get("input").String(), "*** Begin Patch") {
		t.Fatalf("passthrough restore failed with k400 flags on: %s", r0.Raw)
	}
}

func TestKimi400ManifestPrivacyAndCounts(t *testing.T) {
	k400YAMLConfig(t, map[string]bool{"kimi400_manifest": true, "repair_orphan_tool_outputs": false})

	sentinels := []string{
		"SENTINEL_PROMPT_TEXT_77aa",
		"SENTINEL_DESCRIPTION_99bb",
		"SENTINEL_TOOL_INPUT_cc33",
		"SENTINEL_TOOL_OUTPUT_ee44",
		"call_SECRET_SENTINEL_ID_12345",
		"TOOL_NAME_SECRET_dd55",
	}
	body := `{"model":"kimi-k3.1-pro(max)","include":["reasoning.encrypted_content"],"max_output_tokens":512,"keySENTINELKEY":"valueSENTINEL","bad key SENTINELBAD":"v","input":[` +
		`{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions","description":"SENTINEL_DESCRIPTION_99bb","tools":[{"type":"custom","name":"exec","description":"SENTINEL_DESCRIPTION_99bb"}]}]},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"SENTINEL_PROMPT_TEXT_77aa"}]},` +
		`{"type":"custom_tool_call","call_id":"call_SECRET_SENTINEL_ID_12345","name":"TOOL_NAME_SECRET_dd55","input":"SENTINEL_TOOL_INPUT_cc33","status":"completed"},` +
		`{"type":"custom_tool_call_output","call_id":"call_SECRET_SENTINEL_ID_12345","output":"SENTINEL_TOOL_OUTPUT_ee44"},` +
		`{"type":"agent_message","author":"a","recipient":"b","content":[{"type":"input_text","text":"SENTINEL_PROMPT_TEXT_77aa"},{"type":"encrypted_content","encrypted_content":"ENC_PAYLOAD"}]},` +
		`{"type":"reasoning","content":null,"encrypted_content":"ENC_PAYLOAD","summary":[{"type":"summary_text","text":"SENTINEL_PROMPT_TEXT_77aa"}]}` +
		`]}`

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	origStderr := os.Stderr
	os.Stderr = w
	resp := runAfterAuthRPC(t, k400KimiReq(body))
	_ = w.Close()
	os.Stderr = origStderr
	captured, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatalf("read stderr pipe: %v", err)
	}
	_ = resp

	capturedStr := string(captured)
	for _, s := range append(sentinels, "valueSENTINEL", "ENC_PAYLOAD", "SENTINELBAD") {
		if strings.Contains(capturedStr, s) {
			t.Fatalf("manifest leaked sentinel %q in stderr: %s", s, capturedStr)
		}
	}
	const marker = "[cpa-apply-patch] kimi400_manifest "
	idx := strings.Index(capturedStr, marker)
	if idx < 0 || strings.Count(capturedStr, marker) != 1 {
		t.Fatalf("expected exactly one manifest line, got stderr: %s", capturedStr)
	}
	line := capturedStr[idx+len(marker):]
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("manifest line is not JSON: %v; line=%s", err, line)
	}
	if m["version"] != "0.4.4-kimi.7" {
		t.Fatalf("manifest version mismatch: %v", m["version"])
	}
	if m["include_has_reasoning_encrypted_content"] != true {
		t.Fatalf("manifest include flag mismatch: %v", m["include_has_reasoning_encrypted_content"])
	}
	cpc, ok := m["content_part_counts"].(map[string]any)
	encCnt, _ := cpc["message/encrypted_content"].(float64)
	if !ok || encCnt != 1 {
		t.Fatalf("manifest must report post-plugin message/encrypted_content count=1 (agent_message flattened verbatim when flag B off), got %v", m["content_part_counts"])
	}
	tfb, _ := m["top_field_bytes"].(map[string]any)
	if sz, _ := tfb["keySENTINELKEY"].(float64); sz != float64(len(`"valueSENTINEL"`)) {
		t.Fatalf("top_field_bytes must report field size for schema-shaped key: %v", m["top_field_bytes"])
	}
	if ocnt, _ := m["top_other_key_count"].(float64); ocnt < 1 {
		t.Fatalf("top_other_key_count must count non-schema-shaped keys: %v", m["top_other_key_count"])
	}
	pair, ok := m["pairing"].(map[string]any)
	if !ok {
		t.Fatalf("missing pairing object: %v", m)
	}
	if s, _ := pair["seq_sha256_16"].(string); len(s) != 16 {
		t.Fatalf("pairing hash length mismatch: %v", pair)
	}
	if ac, _ := m["agent_message_pre_count"].(float64); ac != 1 {
		t.Fatalf("agent_message_pre_count mismatch: %v", m["agent_message_pre_count"])
	}

	// Non-Kimi route must emit zero manifest lines even when flag is on.
	r2, w2, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe2: %v", err)
	}
	os.Stderr = w2
	_ = runAfterAuthRPC(t, pluginapi.RequestInterceptRequest{
		SourceFormat:   "openai-response",
		ToFormat:       "codex",
		Model:          "gpt-6.1-sol",
		RequestedModel: "gpt-6.1-sol",
		Body:           []byte(`{"model":"gpt-6.1-sol","input":"hi"}`),
	})
	_ = w2.Close()
	os.Stderr = origStderr
	captured2, _ := io.ReadAll(r2)
	_ = r2.Close()
	if len(captured2) != 0 {
		t.Fatalf("non-Kimi route must emit no manifest, got: %s", captured2)
	}
}
