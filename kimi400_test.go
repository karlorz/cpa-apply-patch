package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"reflect"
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
		if flags[k] {
			lines = append(lines, k+": true")
		} else {
			lines = append(lines, k+": false")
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
	if cfg.Kimi400Manifest || cfg.KimiReasoningInputCompat || !cfg.KimiAgentMessageContentCompat {
		t.Fatalf("diagnostics/reasoning must default off and agent compatibility on, got %+v", cfg)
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
	if !cfg.Kimi400Manifest || cfg.KimiReasoningInputCompat || !cfg.KimiAgentMessageContentCompat {
		t.Fatalf("partial overlay must preserve agent compatibility: %+v", cfg)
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

func TestKimi400AgentMessageContentCompatEdgeCases(t *testing.T) {
	yamlForFlagB := func(on bool) string {
		v := "false"
		if on {
			v = "true"
		}
		return strings.Join([]string{
			"enabled: true",
			"backend_kimi: true",
			`models: ["*"]`,
			`tools: ["apply_patch", "exec"]`,
			"repair_orphan_tool_outputs: false",
			"kimi_agent_message_content_compat: " + v,
		}, "\n") + "\n"
	}
	configureOrphanYAML(t, yamlForFlagB(true))
	t.Cleanup(func() { configureOrphanYAML(t, "enabled: true\n") })

	body := `{"model":"kimi-k3.1-pro(max)","input":[` +
		`{"type":"agent_message","id":"am_pure_lbl","author":"a1","recipient":"b1","content":[{"type":"encrypted_content","encrypted_content":"ENC_ONLY_LBL"}]},` +
		`{"type":"agent_message","id":"am_img","author":"","recipient":"","content":[` +
		`{"type":"input_image","image_url":"https://example.invalid/img1.png","detail":"high","extra":"DROP"},` +
		`{"type":"input_image","image_url":"https://example.invalid/img2.png","detail":"bogus"},` +
		`{"type":"input_image","image_url":"   "},` +
		`{"type":"output_text","text":"OUT_TXT","annotations":[]},` +
		`{"type":"input_text","text":123},` +
		`"plain_non_object",` +
		`{"type":"input_file","file_id":"file_drop"}` +
		`]},` +
		`{"type":"agent_message","id":"am_no_content","author":"x","recipient":"y"}` +
		`]}`

	out := k400EffectiveBody(t, k400KimiReq(body))
	var parsed struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if len(parsed.Input) != 3 {
		t.Fatalf("expected 3 input items, got %d", len(parsed.Input))
	}

	// 1. Pure encrypted agent_message WITH author/recipient: label part already populates parts,
	// so len(parts) != 0 and placeholder is NOT appended (label-only output).
	i0 := parsed.Input[0]
	if i0["type"] != "message" || i0["role"] != "user" {
		t.Fatalf("item 0 must be user message, got %v/%v", i0["type"], i0["role"])
	}
	c0, ok := i0["content"].([]any)
	if !ok || len(c0) != 1 {
		t.Fatalf("item 0 expected 1 label-only part (no placeholder when label present), got %#v", i0["content"])
	}
	m00, ok := c0[0].(map[string]any)
	if !ok || m00["type"] != "input_text" || m00["text"] != "From a1 to b1" {
		t.Fatalf("item 0 label part mismatch: %#v", c0[0])
	}
	if strings.Contains(string(out), "ENC_ONLY_LBL") {
		t.Fatalf("item 0 encrypted payload leaked: %s", out)
	}

	// 2. input_image filtering (detail allowlist, blank url drop, extra key drop), output_text mapping,
	// and skipping non-string input_text text, non-object parts, and unsupported part types.
	i1 := parsed.Input[1]
	c1, ok := i1["content"].([]any)
	if !ok || len(c1) != 3 {
		t.Fatalf("item 1 expected 3 filtered parts, got %#v", i1["content"])
	}
	m10, ok := c1[0].(map[string]any)
	if !ok || len(m10) != 3 || m10["type"] != "input_image" || m10["image_url"] != "https://example.invalid/img1.png" || m10["detail"] != "high" {
		t.Fatalf("item 1 part 0 input_image detail=high mismatch: %#v", c1[0])
	}
	m11, ok := c1[1].(map[string]any)
	if !ok || len(m11) != 2 || m11["type"] != "input_image" || m11["image_url"] != "https://example.invalid/img2.png" {
		t.Fatalf("item 1 part 1 input_image invalid detail must be omitted: %#v", c1[1])
	}
	m12, ok := c1[2].(map[string]any)
	if !ok || len(m12) != 2 || m12["type"] != "input_text" || m12["text"] != "OUT_TXT" {
		t.Fatalf("item 1 part 2 output_text->input_text mismatch: %#v", c1[2])
	}

	// 3. Missing content key: flag B declines and legacy agentMessageAsUser also declines -> item untouched.
	expectedMissing := map[string]any{
		"type": "agent_message", "id": "am_no_content", "author": "x", "recipient": "y",
	}
	if !reflect.DeepEqual(parsed.Input[2], expectedMissing) {
		t.Fatalf("item 2 missing content must stay unchanged, got %#v", parsed.Input[2])
	}

	// 4. Non-Kimi routes remain byte-identical between flag B off and flag B on for this exact body shape.
	nkBody := strings.Replace(body, `"model":"kimi-k3.1-pro(max)"`, `"model":"gpt-6.1-sol"`, 1)
	for _, toFormat := range []string{"openai-response", "codex"} {
		configureOrphanYAML(t, yamlForFlagB(false))
		req := pluginapi.RequestInterceptRequest{
			SourceFormat: "openai-response", ToFormat: toFormat,
			Model: "gpt-6.1-sol", RequestedModel: "gpt-6.1-sol", Body: []byte(nkBody),
		}
		offBody := k400EffectiveBody(t, req)
		configureOrphanYAML(t, yamlForFlagB(true))
		onBody := k400EffectiveBody(t, req)
		if !bytes.Equal(offBody, onBody) {
			t.Fatalf("non-Kimi ToFormat=%s changed between flag B off/on:\noff=%s\non=%s", toFormat, offBody, onBody)
		}
	}
}

func TestKimi400AgentMessageAllowlistAndLabelOnly(t *testing.T) {
	yamlForFlagB := func(on bool) string {
		v := "false"
		if on {
			v = "true"
		}
		return strings.Join([]string{
			"enabled: true",
			"backend_kimi: true",
			`models: ["*"]`,
			`tools: ["apply_patch", "exec"]`,
			"repair_orphan_tool_outputs: false",
			"kimi_reasoning_input_compat: false",
			"kimi400_manifest: false",
			"kimi_agent_message_content_compat: " + v,
		}, "\n") + "\n"
	}
	configureOrphanYAML(t, yamlForFlagB(true))
	t.Cleanup(func() { configureOrphanYAML(t, "enabled: true\n") })

	body := `{"model":"kimi-k3.1-pro(max)","input":[` +
		`{"type":"agent_message","id":"am_keepdrop","author":"  agent-a  ","recipient":" agent-b ","content":[` +
		`{"type":"encrypted_content","encrypted_content":"ENC_ALLOWLIST_DROP"},` +
		`{"type":"input_file","file_id":"file_allowlist_drop","filename":"doc_name_drop.pdf"},` +
		`{"type":"input_file","file_data":"data:application/pdf;base64,ZmlsZV9kcm9w"},` +
		`{"type":"input_audio","input_audio":{"data":"AUD_DATA_DROP","format":"wav"}},` +
		`{"type":"audio","audio_url":"https://example.invalid/a.mp3"},` +
		`{"type":"future_part_2099","payload":"FUTURE_DROP"},` +
		`{"type":"input_text","text":123},` +
		`{"type":"input_image","image_url":"   ","detail":"high"},` +
		`{"type":"input_image","image_url":42},` +
		`"non_object_string_part"` +
		`]},` +
		`{"type":"agent_message","id":"am_fnl","author":"","recipient":"  ","content":[` +
		`{"type":"input_file","file_id":"file_no_lbl_drop"},` +
		`{"type":"input_audio","input_audio":{"data":"AUD_NO_LBL"}}` +
		`]},` +
		`{"type":"agent_message","id":"am_mix","author":"","recipient":"","content":[` +
		`{"type":" input_text ","text":"  spaced text kept verbatim  ","extra":"drop_me"},` +
		`{"type":"output_text","text":""},` +
		`{"type":"input_image","image_url":" https://example.invalid/img ok.png ","detail":" low "},` +
		`{"type":"input_image","image_url":"https://example.invalid/img2.png","detail":"original","annotations":[{"type":"url_citation"}]},` +
		`{"type":"input_file","file_id":"file_mixed_drop"}` +
		`]},` +
		`{"type":"agent_message","id":"am_null_lbl","author":"n","recipient":"m","content":null},` +
		`{"type":"agent_message","id":"am_null_nolbl","author":"","recipient":"","content":null},` +
		`{"type":"agent_message","id":"am_missing_c2","author":"x","recipient":"y"}` +
		`]}`

	// Flag B ON assertions first while flag B config is active.
	out := k400EffectiveBody(t, k400KimiReq(body))
	for _, leaked := range []string{
		"ENC_ALLOWLIST_DROP", "file_allowlist_drop", "doc_name_drop.pdf", "ZmlsZV9kcm9w",
		"AUD_DATA_DROP", "FUTURE_DROP", "non_object_string_part", "file_no_lbl_drop",
		"AUD_NO_LBL", "file_mixed_drop", "drop_me",
	} {
		if strings.Contains(string(out), leaked) {
			t.Fatalf("dropped sentinel %q must not appear in flag B output: %s", leaked, out)
		}
	}

	arr := gjson.GetBytes(out, "input").Array()
	if len(arr) != 6 {
		t.Fatalf("expected 6 input items, got %d", len(arr))
	}
	partMap := func(p gjson.Result) map[string]any {
		var m map[string]any
		if err := json.Unmarshal([]byte(p.Raw), &m); err != nil {
			t.Fatalf("part is not JSON object: %v (%s)", err, p.Raw)
		}
		return m
	}
	checkUserEnvelope := func(idx int) []gjson.Result {
		it := arr[idx]
		if it.Get("type").String() != "message" || it.Get("role").String() != "user" {
			t.Fatalf("item %d must be user message: %s", idx, it.Raw)
		}
		for _, k := range []string{"id", "author", "recipient"} {
			if it.Get(k).Exists() {
				t.Fatalf("item %d must drop item-level key %q: %s", idx, k, it.Raw)
			}
		}
		c := it.Get("content").Array()
		if len(c) == 0 {
			t.Fatalf("item %d content must be non-empty after label/placeholder rule: %s", idx, it.Raw)
		}
		return c
	}
	checkSingleText := func(idx int, want string) {
		c := checkUserEnvelope(idx)
		if len(c) != 1 {
			t.Fatalf("item %d expected exactly 1 content part, got %d: %s", idx, len(c), arr[idx].Raw)
		}
		m := partMap(c[0])
		if len(m) != 2 || m["type"] != "input_text" || m["text"] != want {
			t.Fatalf("item %d single part mismatch: want text %q, got %#v", idx, want, m)
		}
	}

	// 0. Mixed non-allowlist + malformed parts WITH author/recipient -> trimmed label only, no placeholder.
	checkSingleText(0, "From agent-a to agent-b")

	// 1. input_file-only + audio-only WITHOUT label -> placeholder only.
	checkSingleText(1, "[non-text agent content omitted]")

	// 2. Allowlisted parts edge cases (type trimmed, text/image_url verbatim, detail untrimmed allowlist, extra keys dropped).
	c2 := checkUserEnvelope(2)
	if len(c2) != 4 {
		t.Fatalf("item 2 expected 4 surviving parts, got %d: %s", len(c2), arr[2].Raw)
	}
	m20 := partMap(c2[0])
	if len(m20) != 2 || m20["type"] != "input_text" || m20["text"] != "  spaced text kept verbatim  " {
		t.Fatalf("item 2 part 0 input_text mismatch: %#v", m20)
	}
	m21 := partMap(c2[1])
	if len(m21) != 2 || m21["type"] != "input_text" || m21["text"] != "" {
		t.Fatalf("item 2 part 1 output_text->input_text empty string mismatch: %#v", m21)
	}
	m22 := partMap(c2[2])
	if len(m22) != 2 || m22["type"] != "input_image" || m22["image_url"] != " https://example.invalid/img ok.png " {
		t.Fatalf("item 2 part 2 image_url verbatim / untrimmed detail omission mismatch: %#v", m22)
	}
	m23 := partMap(c2[3])
	if len(m23) != 3 || m23["type"] != "input_image" || m23["image_url"] != "https://example.invalid/img2.png" || m23["detail"] != "original" {
		t.Fatalf("item 2 part 3 input_image original detail mismatch: %#v", m23)
	}

	// 3 & 4. Explicit JSON null content exists in gjson -> label-only with label, placeholder-only without.
	checkSingleText(3, "From n to m")
	checkSingleText(4, "[non-text agent content omitted]")

	// 5. Missing content key stays untouched as original agent_message.
	var got5 map[string]any
	if err := json.Unmarshal([]byte(arr[5].Raw), &got5); err != nil {
		t.Fatalf("unmarshal item 5: %v", err)
	}
	expectedMissing := map[string]any{
		"type": "agent_message", "id": "am_missing_c2", "author": "x", "recipient": "y",
	}
	if !reflect.DeepEqual(got5, expectedMissing) {
		t.Fatalf("item 5 missing content must stay unchanged, got %#v", got5)
	}

	// Flag B OFF (legacy agentMessageAsUser) on Kimi copies raw array parts including input_file/audio/ciphertext.
	configureOrphanYAML(t, yamlForFlagB(false))
	legacyOut := k400EffectiveBody(t, k400KimiReq(body))
	legacyItems := gjson.GetBytes(legacyOut, "input").Array()
	if len(legacyItems) != 6 {
		t.Fatalf("legacy expected 6 items, got %d", len(legacyItems))
	}
	legacyC0 := legacyItems[0].Get("content").Array()
	if legacyItems[0].Get("type").String() != "message" || len(legacyC0) != 11 {
		t.Fatalf("legacy item 0 expected user message with label + 10 raw parts (11 total), got %s", legacyItems[0].Raw)
	}
	typeCounts := map[string]int{}
	for _, p := range legacyC0 {
		typeCounts[p.Get("type").String()]++
	}
	if typeCounts["input_file"] != 2 || typeCounts["input_audio"] != 1 || typeCounts["audio"] != 1 ||
		typeCounts["encrypted_content"] != 1 || typeCounts["future_part_2099"] != 1 ||
		legacyC0[len(legacyC0)-1].String() != "non_object_string_part" {
		t.Fatalf("legacy item 0 must forward non-allowlist parts verbatim, got counts %#v", typeCounts)
	}
	if !strings.Contains(string(legacyOut), "ENC_ALLOWLIST_DROP") || !strings.Contains(string(legacyOut), "file_allowlist_drop") {
		t.Fatalf("legacy output should retain raw encrypted/file parts: %s", legacyOut)
	}

	// Non-Kimi routes remain byte-identical between flag B off and flag B on for this exact body shape.
	nkBody := strings.Replace(body, `"model":"kimi-k3.1-pro(max)"`, `"model":"gpt-6.1-sol"`, 1)
	for _, toFormat := range []string{"openai-response", "codex"} {
		configureOrphanYAML(t, yamlForFlagB(false))
		req := pluginapi.RequestInterceptRequest{
			SourceFormat: "openai-response", ToFormat: toFormat,
			Model: "gpt-6.1-sol", RequestedModel: "gpt-6.1-sol", Body: []byte(nkBody),
		}
		offBody := k400EffectiveBody(t, req)
		configureOrphanYAML(t, yamlForFlagB(true))
		onBody := k400EffectiveBody(t, req)
		if !bytes.Equal(offBody, onBody) {
			t.Fatalf("non-Kimi ToFormat=%s changed between flag B off/on:\noff=%s\non=%s", toFormat, offBody, onBody)
		}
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
	k400YAMLConfig(t, map[string]bool{"kimi400_manifest": true, "repair_orphan_tool_outputs": false, "kimi_agent_message_content_compat": false})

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
	if m["version"] != "0.4.4-13" {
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

// TestKimi400AgentMessageKnownPlaintextEncryptedGap documents the CURRENT flag B
// semantic gap with known plaintext placed ONLY inside encrypted_content (upstream
// #7083 class). It pins current omission behavior; it does not assert lossless
// behavior, never decrypts, and never heuristically decodes opaque strings.
func TestKimi400AgentMessageKnownPlaintextEncryptedGap(t *testing.T) {
	const taskMarker = "TASK_PAYLOAD_MARKER_ONLY_IN_ENC_9D41C7"
	const opaqueVal = "OPAQUE_SENTINEL_UNINTERPRETED_55QZ2X"
	const headerText = "Message Type: NEW_TASK\nTask name: worker-7\nSender: lead\nPayload:"
	const visibleOutside = "VISIBLE_OUTSIDE_MARKER_55"

	yamlForFlagB := func(on bool) string {
		v := "false"
		if on {
			v = "true"
		}
		return strings.Join([]string{
			"enabled: true",
			"backend_kimi: true",
			`models: ["*"]`,
			`tools: ["apply_patch", "exec"]`,
			"repair_orphan_tool_outputs: false",
			"kimi_reasoning_input_compat: false",
			"kimi400_manifest: false",
			"kimi_agent_message_content_compat: " + v,
		}, "\n") + "\n"
	}

	tmpl := `{"model":"kimi-k3.1-pro(max)","input":[` +
		`{"type":"agent_message","id":"am_gap_mix_hdr","author":"lead","recipient":"worker-7","content":[` +
		`{"type":"input_text","text":"Message Type: NEW_TASK\nTask name: worker-7\nSender: lead\nPayload:"},` +
		`{"type":"encrypted_content","encrypted_content":"__ENC_VALUE__"}]},` +
		`{"type":"function_call","name":"synthetic_echo","call_id":"call_gap_ctrl_1","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_gap_ctrl_1","output":"TOOL_OUTPUT_CTRL_OK"},` +
		`{"type":"agent_message","id":"am_gap_lbl","author":"lead","recipient":"worker-7","content":[` +
		`{"type":"encrypted_content","encrypted_content":"__ENC_VALUE__"}]},` +
		`{"type":"agent_message","id":"am_gap_nolbl","author":"","recipient":"","content":[` +
		`{"type":"encrypted_content","encrypted_content":"__ENC_VALUE__"}]},` +
		`{"type":"agent_message","id":"am_gap_mixed","author":"lead","recipient":"worker-7","content":[` +
		`{"type":"input_text","text":"` + visibleOutside + `"},` +
		`{"type":"encrypted_content","encrypted_content":"__ENC_VALUE__"},` +
		`{"type":"output_text","text":"OUT_TEXT_KEPT"},` +
		`{"type":"input_file","file_id":"file_gap_drop"}` +
		`]}]}`

	bodyPlain := strings.ReplaceAll(tmpl, "__ENC_VALUE__", taskMarker)
	bodyOpaque := strings.ReplaceAll(tmpl, "__ENC_VALUE__", opaqueVal)
	bodyPlainEncFlag := strings.ReplaceAll(bodyPlain, `"type":"encrypted_content"`, `"type":"encrypted_content","encrypted":true`)

	// Flag B ON: known plaintext marker exists ONLY inside encrypted_content on
	// items 0, 3, 4, 5 (outside header label/input_text parts).
	configureOrphanYAML(t, yamlForFlagB(true))
	outPlain := k400EffectiveBody(t, k400KimiReq(bodyPlain))
	outOpaque := k400EffectiveBody(t, k400KimiReq(bodyOpaque))
	outEncFlag := k400EffectiveBody(t, k400KimiReq(bodyPlainEncFlag))

	if strings.Contains(string(outPlain), taskMarker) {
		t.Fatalf("flag B must currently omit encrypted_content marker; marker leaked in output: %s", outPlain)
	}
	// Same headers/shape with opaque sentinel or extra encrypted:true flag produces
	// byte-identical output: current guardrails cannot distinguish producer plaintext
	// from opaque ciphertext in encrypted_content.
	if !bytes.Equal(outPlain, outOpaque) {
		t.Fatalf("flag B output differs between plaintext-in-encrypted_content and opaque string (must be identical omission):\nplain=%s\nopaque=%s", outPlain, outOpaque)
	}
	if !bytes.Equal(outPlain, outEncFlag) {
		t.Fatalf("flag B output differs when extra part key encrypted:true is present:\nplain=%s\nencflag=%s", outPlain, outEncFlag)
	}
	if strings.Contains(string(outOpaque), opaqueVal) {
		t.Fatalf("opaque sentinel must also be omitted by flag B: %s", outOpaque)
	}

	arr := gjson.GetBytes(outPlain, "input").Array()
	if len(arr) != 6 {
		t.Fatalf("expected 6 input items, got %d", len(arr))
	}
	userTexts := func(idx int) []string {
		it := arr[idx]
		if it.Get("type").String() != "message" || it.Get("role").String() != "user" {
			t.Fatalf("item %d must be user message: %s", idx, it.Raw)
		}
		parts := it.Get("content").Array()
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if p.Get("type").String() != "input_text" {
				t.Fatalf("item %d surviving part must be input_text: %s", idx, p.Raw)
			}
			out = append(out, p.Get("text").String())
		}
		return out
	}

	// Item 0: native Message Type/Task name/Sender/Payload header and From/to label
	// survive while actual delegated payload inside encrypted_content is dropped.
	t0 := userTexts(0)
	if len(t0) != 2 || t0[0] != "From lead to worker-7" || t0[1] != headerText {
		t.Fatalf("item 0 expected label + native header only, got %#v", t0)
	}

	// Item 3: encrypted-only with label -> label-only, no placeholder.
	t3 := userTexts(3)
	if len(t3) != 1 || t3[0] != "From lead to worker-7" {
		t.Fatalf("item 3 expected label-only without placeholder, got %#v", t3)
	}

	// Item 4: encrypted-only without label -> placeholder-only.
	t4 := userTexts(4)
	if len(t4) != 1 || t4[0] != "[non-text agent content omitted]" {
		t.Fatalf("item 4 expected placeholder-only, got %#v", t4)
	}

	// Item 5: mixed parts -> label + visible text outside encrypted_content + mapped
	// output_text kept; task marker inside encrypted_content and input_file dropped.
	t5 := userTexts(5)
	if len(t5) != 3 || t5[0] != "From lead to worker-7" || t5[1] != visibleOutside || t5[2] != "OUT_TEXT_KEPT" {
		t.Fatalf("item 5 mixed surviving text mismatch: %#v", t5)
	}
	if strings.Contains(string(outPlain), "file_gap_drop") {
		t.Fatalf("input_file must be omitted by flag B: %s", outPlain)
	}

	// Tool items are outside flag B's agent_message rewrite: compare full Raw bytes
	// of each corresponding input/output item so the untouched claim is asserted.
	inArr := gjson.Get(bodyPlain, "input").Array()
	if len(inArr) != 6 {
		t.Fatalf("expected 6 source input items, got %d", len(inArr))
	}
	if arr[1].Raw != inArr[1].Raw {
		t.Fatalf("item 1 function_call Raw changed between input and output:\nin=%s\nout=%s", inArr[1].Raw, arr[1].Raw)
	}
	if arr[2].Raw != inArr[2].Raw {
		t.Fatalf("item 2 function_call_output Raw changed between input and output:\nin=%s\nout=%s", inArr[2].Raw, arr[2].Raw)
	}

	// Flag B OFF (legacy agentMessageAsUser): task-marker presence check only; this
	// does not assert full-payload or per-part JSON byte identity.
	configureOrphanYAML(t, yamlForFlagB(false))
	offOut := k400EffectiveBody(t, k400KimiReq(bodyPlain))
	if !strings.Contains(string(offOut), taskMarker) {
		t.Fatalf("flag B OFF output lacks task marker (marker-presence check only): %s", offOut)
	}

	// Non-Kimi routes remain byte-identical between flag B off and flag B on.
	nkBody := strings.Replace(bodyPlain, `"model":"kimi-k3.1-pro(max)"`, `"model":"gpt-6.1-sol"`, 1)
	for _, toFormat := range []string{"openai-response", "codex"} {
		configureOrphanYAML(t, yamlForFlagB(false))
		req := pluginapi.RequestInterceptRequest{
			SourceFormat: "openai-response", ToFormat: toFormat,
			Model: "gpt-6.1-sol", RequestedModel: "gpt-6.1-sol", Body: []byte(nkBody),
		}
		offBody := k400EffectiveBody(t, req)
		configureOrphanYAML(t, yamlForFlagB(true))
		onBody := k400EffectiveBody(t, req)
		if !bytes.Equal(offBody, onBody) {
			t.Fatalf("non-Kimi ToFormat=%s changed between flag B off/on:\noff=%s\non=%s", toFormat, offBody, onBody)
		}
	}
}
