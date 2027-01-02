package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func kr01RunAfterAuth(t *testing.T, body, reqModel, execModel string) (bool, int, []byte, map[string]any) {
	t.Helper()
	reqMap := map[string]any{
		"SourceFormat":   "openai-response",
		"ToFormat":       "openai-response",
		"Model":          execModel,
		"RequestedModel": reqModel,
		"Body":           []byte(body),
	}
	raw, err := json.Marshal(reqMap)
	if err != nil {
		t.Fatal(err)
	}
	out, err := interceptRequestAfterAuth(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	if err := json.Unmarshal(out, &env); err != nil || !env.OK {
		t.Fatalf("bad envelope: %s", string(out))
	}
	var m map[string]any
	_ = json.Unmarshal(env.Result, &m)
	term, _ := m["Terminate"].(bool)
	stF, _ := m["StatusCode"].(float64)
	b64s, _ := m["Body"].(string)
	bb, _ := base64.StdEncoding.DecodeString(b64s)
	return term, int(stF), bb, m
}

func TestKr01SelfConflictFixedAndToolSearchBridged(t *testing.T) {
	execLeaf := `{"type":"custom","name":"exec","description":"Run JS code","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}}`
	apLeaf := `{"type":"custom","name":"apply_patch","description":"Apply patch"}`
	currentConfig.Store(defaultPluginConfig())

	// Previously failed on v12: identical custom exec in root tools and tool_search_output.tools
	body := `{"model":"auto/kimi-k3.2-flash","tools":[` + execLeaf + `,` + apLeaf + `],"input":[{"type":"tool_search_output","execution":"client","call_id":"ts1","tools":[` + execLeaf + `]},{"role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	term, st, bb, _ := kr01RunAfterAuth(t, body, "auto/kimi-k3.2-flash", "kimi-k3.2-flash")
	if term || st != 0 {
		t.Fatalf("expected no termination on valid tool_search+root bridge, got term=%v st=%d", term, st)
	}
	if len(bb) == 0 {
		t.Fatal("expected rewritten body")
	}
	// Wire root tools must have function exec and apply_patch, no custom exec
	if gjson.GetBytes(bb, "tools.0.type").String() != "function" || gjson.GetBytes(bb, "tools.0.name").String() != "exec" {
		t.Fatalf("root exec not bridged to function: %s", bb)
	}
	if gjson.GetBytes(bb, "tools.1.type").String() != "function" || gjson.GetBytes(bb, "tools.1.name").String() != "apply_patch" {
		t.Fatalf("root apply_patch not bridged to function: %s", bb)
	}
	// Grammar guidance preserved on exec description
	if !strings.Contains(gjson.GetBytes(bb, "tools.0.description").String(), "start: /.+/") {
		t.Fatalf("exec grammar definition lost in bridged description: %s", gjson.GetBytes(bb, "tools.0.description").String())
	}
	// Default flag off: wrapper preserved per Item223 frozen contract, inner duplicate deduped and bridged (no custom exec leak)
	if gjson.GetBytes(bb, "input.0.type").String() != "tool_search_output" || gjson.GetBytes(bb, "input.0.call_id").String() != "ts1" || len(gjson.GetBytes(bb, "input.0.tools").Array()) != 0 || len(gjson.GetBytes(bb, "tools").Array()) != 2 {
		t.Fatalf("default Item223 tool_search_output wrapper/dedup contract changed: %s", bb)
	}
	// Opt-in inline tools flag: empty duplicate wrapper omitted, tool_search_call omitted, non-empty output becomes additional_tools
	inlineCfg := defaultPluginConfig()
	inlineCfg.KimiToolSearchInlineTools = true
	currentConfig.Store(inlineCfg)
	termIn, _, bbIn, _ := kr01RunAfterAuth(t, body, "auto/kimi-k3.2-flash", "kimi-k3.2-flash")
	if termIn || strings.Contains(string(bbIn), "tool_search_") || len(gjson.GetBytes(bbIn, "tools").Array()) != 2 {
		t.Fatalf("inline flag did not omit empty duplicate wrapper cleanly: term=%v bb=%s", termIn, bbIn)
	}
	currentConfig.Store(defaultPluginConfig())

	// exec only in tool_search_output becomes bridged function inside additional_tools (Kimi-supported inline tools item)
	bodyOnlyTS := `{"model":"auto/kimi-k3.2-flash","input":[{"type":"tool_search_call","call_id":"ts1","execution":"client"},{"type":"tool_search_output","execution":"client","call_id":"ts1","tools":[` + execLeaf + `]}]}`
	inlineCfg2 := defaultPluginConfig()
	inlineCfg2.KimiToolSearchInlineTools = true
	currentConfig.Store(inlineCfg2)
	term2, _, bb2, _ := kr01RunAfterAuth(t, bodyOnlyTS, "auto/kimi-k3.2-flash", "kimi-k3.2-flash")
	currentConfig.Store(defaultPluginConfig())
	if term2 || len(bb2) == 0 || gjson.GetBytes(bb2, "input.0.type").String() != "additional_tools" || gjson.GetBytes(bb2, "input.0.tools.0.type").String() != "function" || strings.Contains(string(bb2), "tool_search_") {
		t.Fatalf("tool_search_output-only custom exec was not bridged to additional_tools: term=%v bb=%s", term2, string(bb2))
	}
}

func TestKr01ValidExecParallelAndRoundTrip(t *testing.T) {
	currentConfig.Store(defaultPluginConfig())
	execRaw := "const msg = \"Patch *** test\";\nconsole.log(\"🎉\", msg);"
	apRaw := "*** Begin Patch\n*** End Patch"
	reqBody := map[string]any{
		"model": "auto/kimi-k3.2-flash",
		"tools": []any{
			map[string]any{"type": "custom", "name": "exec", "description": "exec tool"},
			map[string]any{"type": "custom", "name": "apply_patch", "description": "patch tool"},
			map[string]any{"type": "function", "name": "get_weather", "description": "weather", "parameters": map[string]any{"type": "object"}},
		},
		"input": []any{
			map[string]any{"role": "developer", "content": []any{map[string]any{"type": "input_text", "text": "dev keep"}}},
			map[string]any{"type": "custom_tool_call", "call_id": "call_E1", "name": "exec", "input": execRaw},
			map[string]any{"type": "custom_tool_call", "call_id": "call_P1", "name": "apply_patch", "input": apRaw},
			map[string]any{"type": "custom_tool_call_output", "call_id": "call_P1", "output": "patch ok"},
			map[string]any{"type": "custom_tool_call_output", "call_id": "call_E1", "output": "console: Patch *** test"},
		},
	}
	rb, _ := json.Marshal(reqBody)
	term, _, bb, _ := kr01RunAfterAuth(t, string(rb), "auto/kimi-k3.2-flash", "kimi-k3.2-flash")
	if term || len(bb) == 0 {
		t.Fatalf("unexpected terminate or empty body: term=%v", term)
	}
	// All input items preserved, call_id pairing intact
	if len(gjson.GetBytes(bb, "input").Array()) != 5 {
		t.Fatalf("input item count changed: %s", bb)
	}
	fc0 := gjson.GetBytes(bb, "input.1")
	if fc0.Get("type").String() != "function_call" || fc0.Get("name").String() != "exec" || fc0.Get("call_id").String() != "call_E1" {
		t.Fatalf("exec custom_tool_call not converted to function_call with same call_id: %s", fc0.Raw)
	}
	if got := gjson.Get(fc0.Get("arguments").String(), "input").String(); got != execRaw {
		t.Fatalf("exec freeform arguments wrapper lost exact text: got %q want %q", got, execRaw)
	}
	if gjson.GetBytes(bb, "input.2.name").String() != "apply_patch" || gjson.GetBytes(bb, "input.2.call_id").String() != "call_P1" {
		t.Fatalf("apply_patch function_call mapping wrong: %s", bb)
	}
	if gjson.GetBytes(bb, "input.3.call_id").String() != "call_P1" || gjson.GetBytes(bb, "input.3.type").String() != "function_call_output" {
		t.Fatalf("reversed output pairing broken: %s", bb)
	}
	if gjson.GetBytes(bb, "input.4.call_id").String() != "call_E1" {
		t.Fatalf("reversed exec output pairing broken: %s", bb)
	}
	if gjson.GetBytes(bb, "input.0.role").String() != "developer" {
		t.Fatalf("developer message touched: %s", bb)
	}

	// Non-stream response restore: function_call exec (arguments containing "Patch ***") must unwrap byte-exact without patch normalization
	execUpRaw := "const s = \"*** Begin Patch ***\";\nreturn s;"
	upArgs := `{"input":"` + strings.ReplaceAll(strings.ReplaceAll(execUpRaw, `\`, `\\`), `"`, `\"`) + `"}`
	// Build JSON properly via marshal
	upArgsB, _ := json.Marshal(map[string]string{"input": execUpRaw})
	respBody := map[string]any{
		"output": []any{
			map[string]any{"type": "function_call", "id": "fc_call_R1", "call_id": "call_R1", "name": "exec", "arguments": string(upArgsB), "status": "completed"},
			map[string]any{"type": "function_call", "id": "fc_other", "call_id": "call_other", "name": "get_weather", "arguments": `{"city":"HK"}`, "status": "completed"},
		},
	}
	respBytes, _ := json.Marshal(respBody)
	names := customToolNames(loadedConfig(), rb)
	restored, changed := rewriteNonStreamBody(respBytes, names)
	_ = upArgs
	if !changed {
		t.Fatal("expected response rewrite")
	}
	outItems := gjson.GetBytes(restored, "output").Array()
	if outItems[0].Get("type").String() != "custom_tool_call" || outItems[0].Get("name").String() != "exec" || outItems[0].Get("call_id").String() != "call_R1" {
		t.Fatalf("exec response not restored to custom_tool_call: %s", outItems[0].Raw)
	}
	if outItems[0].Get("input").String() != execUpRaw {
		t.Fatalf("exec response freeform input mutated by patch normalizer: got %q want %q", outItems[0].Get("input").String(), execUpRaw)
	}
	if outItems[1].Get("type").String() != "function_call" || outItems[1].Get("name").String() != "get_weather" {
		t.Fatalf("non-bridged function_call was mutated: %s", outItems[1].Raw)
	}
}

func TestKr01NonKimiUntouchedAndStrictGuardsPreserved(t *testing.T) {
	currentConfig.Store(defaultPluginConfig())
	gptBody := `{"model":"gpt-5.5","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}],"tools":[{"type":"custom","name":"exec","description":"Run JS"},{"type":"custom","name":"apply_patch","description":"Patch"}]}`

	// Non-Kimi openai-response route -> no mutation
	reqMap := map[string]any{"SourceFormat": "openai-response", "ToFormat": "openai-response", "Model": "gpt-5.5", "RequestedModel": "gpt-5.5", "Body": []byte(gptBody)}
	raw, _ := json.Marshal(reqMap)
	out, err := interceptRequestAfterAuth(raw)
	if err != nil {
		t.Fatal(err)
	}
	var env envelope
	_ = json.Unmarshal(out, &env)
	var m map[string]any
	_ = json.Unmarshal(env.Result, &m)
	b64Str, _ := m["Body"].(string)
	bb, _ := base64.StdEncoding.DecodeString(b64Str)
	if m["Terminate"] != nil || len(bb) != 0 {
		t.Fatalf("non-Kimi GPT route mutated by plugin: term=%v body=%s", m["Terminate"], string(bb))
	}

	// Strict conflict still fails closed with 400 (two root wire tools same name, different definitions)
	conflictBody := `{"model":"kimi-k3.2-flash","input":[{"role":"user","content":[{"type":"input_text","text":"hi"}]}],"tools":[{"type":"function","name":"conf_tool","description":"A"},{"type":"function","name":"conf_tool","description":"B"}]}`
	term, st, _, m2 := kr01RunAfterAuth(t, conflictBody, "kimi-k3.2-flash", "kimi-k3.2-flash")
	if !term || st != 400 {
		t.Fatalf("expected 400 strict conflict on ambiguous wire tools, got term=%v st=%d", term, st)
	}
	if m2["Body"] != nil && m2["Body"] != "" {
		t.Fatalf("conflict termination must not carry rewrite body: %v", m2)
	}

	// Strict opaque-history guard still fails closed with 422 canonical envelope when strict flag enabled
	strictCfg := defaultPluginConfig()
	strictCfg.KimiAgentMessageRejectLossy = true
	strictCfg.KimiAgentMessageContentCompat = false
	currentConfig.Store(strictCfg)
	opaqueBody := `{"model":"kimi-k3.2-flash","input":[{"type":"agent_message","author":"w","recipient":"m","content":[{"type":"input_text","text":"x"},{"type":"encrypted_content","encrypted_content":"OPAQUE"}]}],"tools":[{"type":"custom","name":"exec","description":"Run JS"}]}`
	term422, st422, _, m422 := kr01RunAfterAuth(t, opaqueBody, "kimi-k3.2-flash", "kimi-k3.2-flash")
	if !term422 || st422 != 422 {
		t.Fatalf("expected 422 opaque-history strict guard preserved, got term=%v st=%d", term422, st422)
	}
	rbB64, _ := m422["ResponseBody"].(string)
	rbBytes, _ := base64.StdEncoding.DecodeString(rbB64)
	if !strings.Contains(string(rbBytes), "kimi_agent_context_not_supported") {
		t.Fatalf("expected canonical 422 guard code, got %s", string(rbBytes))
	}
}

func TestKr01ExecSSEExactStream(t *testing.T) {
	currentConfig.Store(defaultPluginConfig())
	// Response restore uses customToolNames from original request — build names map manually from bridged original request
	orig := `{"model":"kimi-k3.2-flash","tools":[{"type":"custom","name":"exec","description":"Run JS"}]}`
	names := customToolNames(loadedConfig(), []byte(orig))
	if len(names) == 0 {
		t.Fatal("names map empty")
	}
	chunks := []string{
		`event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"id":"fc_item1","type":"function_call","call_id":"call_sseE","name":"exec","arguments":""}}

`,
		`event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","item_id":"fc_item1","output_index":0,"sequence_number":1,"delta":"{\"input\":\"const s=\\\"*** Begin Patch ***\\\";\"}"}

`,
		`event: response.function_call_arguments.done
data: {"type":"response.function_call_arguments.done","item_id":"fc_item1","output_index":0,"sequence_number":2,"arguments":"{\"input\":\"const s=\\\"*** Begin Patch ***\\\";\"}"}

`,
	}
	var outSb strings.Builder
	for _, c := range chunks {
		b, _ := restorePassthroughBody(loadedConfig(), "openai-response", []byte(orig), nil, []byte(c))
		outSb.WriteString(string(b))
	}
	outAll := outSb.String()
	if !strings.Contains(outAll, "response.custom_tool_call_input.done") {
		t.Fatalf("SSE not converted to custom_tool_call_input events: %s", outAll)
	}
	// Extract done event input via line parse
	want := `const s="*** Begin Patch ***";`
	foundExact := false
	for _, ln := range strings.Split(outAll, "\n") {
		if strings.HasPrefix(ln, "data:") && strings.Contains(ln, "response.custom_tool_call_input.done") {
			if gjson.Get(strings.TrimSpace(ln[5:]), "input").String() == want {
				foundExact = true
			}
		}
	}
	if !foundExact {
		t.Fatalf("SSE done input did not match exact exec freeform string %q: %s", want, outAll)
	}
}
