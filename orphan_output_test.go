package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

func configureOrphanYAML(t *testing.T, yamlText string) {
	t.Helper()
	raw, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte(yamlText)})
	if err != nil {
		t.Fatalf("marshal lifecycle request: %v", err)
	}
	envRaw, err := handleMethod(pluginabi.MethodPluginReconfigure, raw)
	if err != nil {
		t.Fatalf("reconfigure rpc error: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(envRaw, &env); err != nil || !env.OK {
		t.Fatalf("reconfigure failed: env=%s err=%v", envRaw, err)
	}
}

func runAfterAuthRPC(t *testing.T, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	t.Helper()
	raw, err := json.Marshal(rpcRequestInterceptRequest{RequestInterceptRequest: req})
	if err != nil {
		t.Fatalf("marshal intercept request: %v", err)
	}
	envRaw, err := handleMethod(pluginabi.MethodRequestInterceptAfter, raw)
	if err != nil {
		t.Fatalf("intercept rpc error: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(envRaw, &env); err != nil || !env.OK {
		t.Fatalf("intercept failed: env=%s err=%v", envRaw, err)
	}
	var resp pluginapi.RequestInterceptResponse
	if err := json.Unmarshal(env.Result, &resp); err != nil {
		t.Fatalf("decode intercept result: %v (result=%s)", err, env.Result)
	}
	return resp
}

func kimiAfterAuthBody(t *testing.T, body string) (string, bool) {
	t.Helper()
	resp := runAfterAuthRPC(t, pluginapi.RequestInterceptRequest{
		SourceFormat:   "openai-response",
		ToFormat:       "openai-response",
		Model:          "kimi-k3.1-pro",
		RequestedModel: "gpt-6.1-sol",
		Body:           []byte(body),
	})
	if len(resp.Body) == 0 {
		return body, false
	}
	return string(resp.Body), true
}

func TestRepairOrphanToolOutputsExplicitOff(t *testing.T) {
	configureOrphanYAML(t, "enabled: true\nbackend_kimi: true\nmodels: [\"*\"]\ntools: [apply_patch, exec]\nrepair_orphan_tool_outputs: false\n")
	if loadedConfig().RepairOrphanToolOutputs {
		t.Fatal("explicit false must disable orphan repair")
	}
	if loadedConfig().BackendKimi != true || loadedConfig().BackendClaude != true || loadedConfig().BackendXAI != true {
		t.Fatal("absent backend booleans must keep defaults")
	}
	in := `{"model":"kimi-k3.1-pro","input":[{"type":"function_call_output","name":"codex_app","id":"fco_1","output":"hello"}]}`
	out, changed := kimiAfterAuthBody(t, in)
	if changed || out != in {
		t.Fatalf("flag-off must leave orphan body unchanged:\n got=%s\nwant=%s", out, in)
	}
}

func TestRepairOrphanToolOutputsVersionAndConfigField(t *testing.T) {
	configureOrphanYAML(t, "")
	if !loadedConfig().RepairOrphanToolOutputs {
		t.Fatal("empty YAML config must enable orphan repair")
	}
	configureOrphanYAML(t, "repair_orphan_tool_outputs: true\n")
	if !loadedConfig().RepairOrphanToolOutputs {
		t.Fatal("explicit repair_orphan_tool_outputs: true must enable flag")
	}
	configureOrphanYAML(t, "repair_orphan_tool_outputs: false\n")
	if loadedConfig().RepairOrphanToolOutputs {
		t.Fatal("explicit repair_orphan_tool_outputs: false must disable flag")
	}

	raw, err := handleMethod(pluginabi.MethodPluginRegister, []byte(`{}`))
	if err != nil {
		t.Fatalf("register rpc: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
		t.Fatalf("register envelope: %s err=%v", raw, err)
	}
	var reg registration
	if err := json.Unmarshal(env.Result, &reg); err != nil {
		t.Fatalf("registration decode: %v", err)
	}
	if reg.Metadata.Version != "0.4.4-13" {
		t.Fatalf("plugin version = %q, want 0.4.4-13", reg.Metadata.Version)
	}
	if reg.Metadata.Author != "karlorz" || reg.Metadata.GitHubRepository != "https://github.com/karlorz/cpa-apply-patch" {
		t.Fatalf("plugin metadata ownership changed: author=%q repo=%q", reg.Metadata.Author, reg.Metadata.GitHubRepository)
	}
	found := false
	for _, f := range reg.Metadata.ConfigFields {
		if f.Name == "repair_orphan_tool_outputs" {
			found = true
			if f.Type != pluginapi.ConfigFieldTypeBoolean {
				t.Fatalf("repair field type = %q, want boolean", f.Type)
			}
		}
	}
	if !found {
		t.Fatal("registration ConfigFields missing repair_orphan_tool_outputs")
	}
}

func TestRepairOrphanToolOutputsShapes(t *testing.T) {
	configureOrphanYAML(t, "repair_orphan_tool_outputs: true\ntools: [apply_patch, exec]\n")
	cases := []struct {
		name     string
		item     string
		wantText string
	}{
		{
			name:     "named orphan missing call_id with fco id",
			item:     `{"type":"function_call_output","id":"fco_abc","name":"codex_app","output":"synthetic-result"}`,
			wantText: "Tool output from codex_app:\nsynthetic-result",
		},
		{
			name:     "non-fco item id never treated as call_id",
			item:     `{"type":"function_call_output","id":"ctco_123","name":"codex_app","output":"payload"}`,
			wantText: "Tool output from codex_app:\npayload",
		},
		{
			name:     "empty call_id and whitespace call_id",
			item:     `{"type":"function_call_output","call_id":"   ","name":"exec","output":"  kept surrounding spaces  "}`,
			wantText: "Tool output from exec:\n  kept surrounding spaces  ",
		},
		{
			name:     "null call_id unnamed fallback label",
			item:     `{"type":"function_call_output","call_id":null,"output":"unnamed out"}`,
			wantText: "Tool output from tool:\nunnamed out",
		},
		{
			name:     "object output raw json preserved",
			item:     `{"type":"function_call_output","name":"lookup","output":{"ok":true,"n":3}}`,
			wantText: "Tool output from lookup:\n" + `{"ok":true,"n":3}`,
		},
		{
			name:     "array output raw json preserved",
			item:     `{"type":"function_call_output","name":"list","output":[1,"two",null]}`,
			wantText: "Tool output from list:\n" + `[1,"two",null]`,
		},
		{
			name:     "null output becomes empty placeholder",
			item:     `{"type":"function_call_output","name":"noop","output":null}`,
			wantText: "Tool output from noop:\n(empty)",
		},
		{
			name:     "missing output becomes empty placeholder",
			item:     `{"type":"function_call_output","name":"noop"}`,
			wantText: "Tool output from noop:\n(empty)",
		},
		{
			name:     "blank string output becomes empty placeholder",
			item:     `{"type":"function_call_output","name":"blank","output":"  \n "}`,
			wantText: "Tool output from blank:\n(empty)",
		},
		{
			name:     "boolean false output preserved",
			item:     `{"type":"function_call_output","name":"flag","output":false}`,
			wantText: "Tool output from flag:\nfalse",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := `{"model":"kimi-k3.1-pro","input":[{"type":"message","role":"user","content":"before"},` + tc.item + `]}`
			out, changed := kimiAfterAuthBody(t, in)
			if !changed {
				t.Fatalf("expected body rewrite, got unchanged %s", out)
			}
			items := gjson.Get(out, "input").Array()
			if len(items) != 2 {
				t.Fatalf("expected 2 items, got %d", len(items))
			}
			if items[0].Get("type").String() != "message" || items[0].Get("content").String() != "before" {
				t.Fatalf("unrelated preceding item altered: %s", items[0].Raw)
			}
			got := items[1]
			if got.Get("type").String() != "message" || got.Get("role").String() != "user" {
				t.Fatalf("item not converted to user message: %s", got.Raw)
			}
			if got.Get("content").IsArray() != true || len(got.Get("content").Array()) != 1 {
				t.Fatalf("expected single content part: %s", got.Raw)
			}
			part := got.Get("content.0")
			if part.Get("type").String() != "input_text" || part.Get("text").String() != tc.wantText {
				t.Fatalf("content text mismatch:\n got=%q\nwant=%q", part.Get("text").String(), tc.wantText)
			}
			if got.Get("call_id").Exists() || got.Get("id").Exists() || got.Get("output").Exists() {
				t.Fatalf("converted message retained tool-output fields: %s", got.Raw)
			}

			// Idempotency: second pass must report no change and identical body.
			out2, changed2 := kimiAfterAuthBody(t, out)
			if changed2 || out2 != out {
				t.Fatalf("second pass not idempotent: changed2=%v\nout=%s\nout2=%s", changed2, out, out2)
			}
		})
	}
}

func TestRepairOrphanToolOutputsPreservesPairedAndOtherIDs(t *testing.T) {
	configureOrphanYAML(t, "repair_orphan_tool_outputs: true\ntools: [apply_patch, exec]\n")
	// Valid call_id, alternate call_id keys, and paired calls must not be rewritten.
	in := `{"model":"kimi-k3.1-pro","input":[` +
		`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read_file","arguments":"{\"p\":1}"},` +
		`{"type":"function_call_output","id":"fco_1","call_id":"call_1","output":"ok-1"},` +
		`{"type":"function_call_output","id":"fco_2","call_id":"   ","tool_call_id":"tc_2","output":"via-tool-call-id"},` +
		`{"type":"function_call_output","id":"fco_3","callId":"callCamel3","output":"via-callId"}` +
		`]}`
	out, changed := kimiAfterAuthBody(t, in)
	if changed || out != in {
		t.Fatalf("paired/alternate-call-id outputs must be untouched:\n got=%s\nwant=%s", out, in)
	}

	// Mixed array: only orphan is converted, call_id-bearing items stay byte-identical.
	mixed := `{"model":"kimi-k3.1-pro","input":[` +
		`{"type":"function_call","call_id":"call_a","name":"f","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_a","output":"paired"},` +
		`{"type":"function_call_output","name":"codex_app","output":"orphan"}` +
		`]}`
	outMixed, changedMixed := kimiAfterAuthBody(t, mixed)
	if !changedMixed {
		t.Fatal("mixed array with one orphan must change")
	}
	arr := gjson.Get(outMixed, "input").Array()
	if len(arr) != 3 {
		t.Fatalf("expected 3 items, got %d", len(arr))
	}
	if arr[0].Get("type").String() != "function_call" || arr[0].Get("call_id").String() != "call_a" {
		t.Fatalf("function_call altered: %s", arr[0].Raw)
	}
	if arr[1].Get("type").String() != "function_call_output" || arr[1].Get("call_id").String() != "call_a" || arr[1].Get("output").String() != "paired" {
		t.Fatalf("paired output altered: %s", arr[1].Raw)
	}
	if arr[2].Get("type").String() != "message" {
		t.Fatalf("orphan not rewritten: %s", arr[2].Raw)
	}
}

func TestRepairOrphanToolOutputsPreservesExistingPatches(t *testing.T) {
	configureOrphanYAML(t, "repair_orphan_tool_outputs: true\nbackend_kimi: true\ntools: [apply_patch, exec]\n")
	in := `{"model":"kimi-k3.1-pro",` +
		`"tools":[{"type":"custom","name":"exec","description":"run"},{"type":"custom","name":"apply_patch"}],` +
		`"input":[` +
		`{"type":"custom_tool_call","call_id":"c_exec","name":"exec","input":"echo hi"},` +
		`{"type":"custom_tool_call_output","call_id":"c_exec","output":"hi"},` +
		`{"type":"custom_tool_call","call_id":"c_patch","name":"apply_patch","input":"*** Begin Patch ***\n*** End Patch"},` +
		`{"type":"custom_tool_call_output","call_id":"c_patch","output":"patched"},` +
		`{"type":"agent_message","author":"sub","recipient":"parent","content":[{"type":"input_text","text":"child done"}]},` +
		`{"type":"function_call_output","name":"codex_app","output":"orphan"}` +
		`]}`
	out, changed := kimiAfterAuthBody(t, in)
	if !changed {
		t.Fatal("expected rewrite")
	}
	root := gjson.Parse(out)
	// Tools bridged to function schemas
	for i, wantName := range []string{"exec", "apply_patch"} {
		tool := root.Get(fmt.Sprintf("tools.%d", i))
		if tool.Get("type").String() != "function" || tool.Get("name").String() != wantName {
			t.Fatalf("tool %d not bridged as before: %s", i, tool.Raw)
		}
	}
	items := root.Get("input").Array()
	if len(items) != 6 {
		t.Fatalf("expected 6 items, got %d", len(items))
	}
	// Bridged custom calls become function_call with call_id preserved; their outputs stay function_call_output
	if items[0].Get("type").String() != "function_call" || items[0].Get("call_id").String() != "c_exec" || items[0].Get("name").String() != "exec" {
		t.Fatalf("bridged custom call changed: %s", items[0].Raw)
	}
	if items[1].Get("type").String() != "function_call_output" || items[1].Get("call_id").String() != "c_exec" {
		t.Fatalf("bridged custom output with call_id altered by sanitizer: %s", items[1].Raw)
	}
	// Patchenv normalization on apply_patch envelope (existing behavior)
	var argsMap map[string]string
	if err := json.Unmarshal([]byte(items[2].Get("arguments").String()), &argsMap); err != nil {
		t.Fatalf("function_call arguments not JSON: %s err=%v", items[2].Get("arguments").String(), err)
	}
	if !strings.Contains(argsMap["input"], "*** Begin Patch\n") {
		t.Fatalf("apply_patch patchenv normalize lost: %s", argsMap["input"])
	}
	if items[3].Get("type").String() != "function_call_output" || items[3].Get("call_id").String() != "c_patch" {
		t.Fatalf("apply_patch output altered: %s", items[3].Raw)
	}
	// agent_message flatten still works
	if items[4].Get("type").String() != "message" || items[4].Get("role").String() != "user" {
		t.Fatalf("agent_message flatten lost: %s", items[4].Raw)
	}
	texts := items[4].Get("content").Array()
	if len(texts) != 2 || !strings.Contains(texts[0].Get("text").String(), "From sub to parent") || texts[1].Get("text").String() != "child done" {
		t.Fatalf("agent_message content changed: %s", items[4].Raw)
	}
	// Orphan converted
	if items[5].Get("type").String() != "message" || !strings.Contains(items[5].Get("content.0.text").String(), "Tool output from codex_app:\norphan") {
		t.Fatalf("orphan not repaired alongside existing rewrites: %s", items[5].Raw)
	}

	// Bridged custom_tool_call with empty call_id produces call_id-less function_call_output, then sanitizer repairs it.
	bridgeEmpty := `{"model":"kimi-k3.1-pro","input":[` +
		`{"type":"custom_tool_call","name":"exec","input":"echo x"},` +
		`{"type":"custom_tool_call_output","name":"exec","output":"x"}` +
		`]}`
	bOut, bChanged := kimiAfterAuthBody(t, bridgeEmpty)
	if !bChanged {
		t.Fatal("bridge empty expected change")
	}
	for _, it := range gjson.Get(bOut, "input").Array() {
		if it.Get("type").String() == "function_call_output" && strings.TrimSpace(it.Get("call_id").String()) == "" {
			t.Fatalf("call_id-less function_call_output survived bridge+sanitizer: %s", bOut)
		}
	}
}

func TestRepairOrphanToolOutputsNonKimiBypass(t *testing.T) {
	configureOrphanYAML(t, "repair_orphan_tool_outputs: true\nbackend_kimi: true\nmodels: [\"*\"]\ntools: [apply_patch, exec]\n")
	orphanInput := `[{"type":"function_call_output","id":"ctco_x","name":"exec","output":"must-stay"}]`
	cases := []struct {
		name string
		req  pluginapi.RequestInterceptRequest
	}{
		{
			name: "openai gpt native openai-response",
			req: pluginapi.RequestInterceptRequest{
				SourceFormat: "openai-response", ToFormat: "openai-response",
				Model: "gpt-6.1-sol", RequestedModel: "gpt-6.1-sol",
				Body: []byte(`{"model":"gpt-6.1-sol","input":` + orphanInput + `}`),
			},
		},
		{
			name: "claude backend",
			req: pluginapi.RequestInterceptRequest{
				SourceFormat: "openai-response", ToFormat: "claude",
				Model: "claude-sonnet-4-6", RequestedModel: "claude-sonnet-4-6",
				Body: []byte(`{"model":"claude-sonnet-4-6","input":` + orphanInput + `}`),
			},
		},
		{
			name: "xai grok codex backend",
			req: pluginapi.RequestInterceptRequest{
				SourceFormat: "openai-response", ToFormat: "codex",
				Model: "grok-4.5", RequestedModel: "grok-4.5",
				Body: []byte(`{"model":"grok-4.5","input":` + orphanInput + `}`),
			},
		},
		{
			name: "openai chat source format",
			req: pluginapi.RequestInterceptRequest{
				SourceFormat: "openai", ToFormat: "openai-response",
				Model: "kimi-k3.1-pro", RequestedModel: "kimi-k3.1-pro",
				Body: []byte(`{"model":"kimi-k3.1-pro","input":` + orphanInput + `}`),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := runAfterAuthRPC(t, tc.req)
			if len(resp.Body) != 0 && string(resp.Body) != string(tc.req.Body) {
				t.Fatalf("non-Kimi path must not be rewritten:\n got=%s\nwant=%s", resp.Body, tc.req.Body)
			}
		})
	}

	// Explicit kimi ToFormat also enables scoped sanitizer.
	body := `{"model":"kimi-k3.1-pro","input":` + orphanInput + `}`
	kimiFmtResp := runAfterAuthRPC(t, pluginapi.RequestInterceptRequest{
		SourceFormat: "openai-response", ToFormat: "kimi",
		Model: "kimi-k3.1-pro", RequestedModel: "kimi-k3.1-pro", Body: []byte(body),
	})
	if len(kimiFmtResp.Body) == 0 || !strings.Contains(string(kimiFmtResp.Body), `"role":"user"`) {
		t.Fatalf("ToFormat=kimi with backend_kimi=true must repair orphan: %s", kimiFmtResp.Body)
	}

	// backend_kimi disabled must also disable sanitizer.
	configureOrphanYAML(t, "repair_orphan_tool_outputs: true\nbackend_kimi: false\ntools: [apply_patch, exec]\n")
	resp := runAfterAuthRPC(t, pluginapi.RequestInterceptRequest{
		SourceFormat: "openai-response", ToFormat: "openai-response",
		Model: "kimi-k3.1-pro", RequestedModel: "kimi-k3.1-pro", Body: []byte(body),
	})
	if len(resp.Body) != 0 && string(resp.Body) != body {
		t.Fatalf("backend_kimi=false must bypass sanitizer: %s", resp.Body)
	}
	// enabled: false global toggle disables sanitizer.
	configureOrphanYAML(t, "enabled: false\nrepair_orphan_tool_outputs: true\n")
	resp = runAfterAuthRPC(t, pluginapi.RequestInterceptRequest{
		SourceFormat: "openai-response", ToFormat: "openai-response",
		Model: "kimi-k3.1-pro", RequestedModel: "kimi-k3.1-pro",
		Body: []byte(`{"model":"kimi-k3.1-pro","input":` + orphanInput + `}`),
	})
	if len(resp.Body) != 0 {
		t.Fatalf("enabled=false must bypass sanitizer: %s", resp.Body)
	}
}

func TestRepairOrphanToolOutputsFailClosedMalformed(t *testing.T) {
	// Verify MethodPluginRegister (initial lifecycle) also honors the flag.
	rawReg, err := json.Marshal(lifecycleRequest{ConfigYAML: []byte("repair_orphan_tool_outputs: true\n")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handleMethod(pluginabi.MethodPluginRegister, rawReg); err != nil {
		t.Fatalf("register failed: %v", err)
	}
	if !loadedConfig().RepairOrphanToolOutputs {
		t.Fatal("MethodPluginRegister did not apply repair_orphan_tool_outputs bool")
	}

	// Direct unit check of sanitizer fail-closed semantics on malformed shapes.
	for _, bad := range []string{
		``,
		`{"input":[`,
		`{"input":`,
		`not json`,
		`{"input":null}`,
		`{"input":"not-array"}`,
		`{"input":{"0":{"type":"function_call_output"}}}`,
	} {
		out, changed := repairKimiOrphanToolOutputs([]byte(bad))
		if changed || string(out) != bad {
			t.Fatalf("malformed/non-array input must be left unchanged: in=%q out=%q changed=%v", bad, out, changed)
		}
	}

	// Non-object items in input array must survive verbatim while multiple orphans convert.
	mixedNonObj := `{"model":"kimi-k3.1-pro","input":[` +
		`null,123,"plain-string",[1,2],` +
		`{"type":"function_call_output","name":"first","output":"o1"},` +
		`{"type":"function_call","call_id":"c_keep","name":"f","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"c_keep","output":"paired"},` +
		`{"type":"function_call_output","call_id":null,"name":"second","output":{"x":1}}` +
		`]}`
	out, changed := repairKimiOrphanToolOutputs([]byte(mixedNonObj))
	if !changed {
		t.Fatal("expected multiple orphans rewritten")
	}
	arr := gjson.GetBytes(out, "input").Array()
	if len(arr) != 8 {
		t.Fatalf("array length changed: %d -> %s", len(arr), out)
	}
	for i, want := range []string{"null", "123", `"plain-string"`, `[1,2]`} {
		if strings.TrimSpace(arr[i].Raw) != want {
			t.Fatalf("non-object item %d changed: got %s want %s", i, arr[i].Raw, want)
		}
	}
	if arr[5].Get("type").String() != "function_call" || arr[6].Get("call_id").String() != "c_keep" {
		t.Fatalf("paired items changed: %s", arr[5].Raw+" | "+arr[6].Raw)
	}
	if arr[4].Get("type").String() != "message" || !strings.Contains(arr[4].Get("content.0.text").String(), "Tool output from first:\no1") {
		t.Fatalf("first orphan wrong: %s", arr[4].Raw)
	}
	if arr[7].Get("type").String() != "message" || arr[7].Get("content.0.text").String() != "Tool output from second:\n"+`{"x":1}` {
		t.Fatalf("second orphan wrong: %s", arr[7].Raw)
	}

	// Malformed outer RPC envelope returns error and plugin stays healthy on next valid request.
	if _, err := interceptRequestAfterAuth([]byte(`{"Body":`)); err == nil {
		t.Fatal("malformed RPC envelope should return error")
	}
	configureOrphanYAML(t, "repair_orphan_tool_outputs: true\ntools: [apply_patch, exec]\n")
	afterBody, afterChanged := kimiAfterAuthBody(t, `{"model":"kimi-k3.1-pro","input":[{"type":"function_call_output","name":"codex_app","output":"still-ok"}]}`)
	if !afterChanged || gjson.Get(afterBody, "input.0.content.0.text").String() != "Tool output from codex_app:\nstill-ok" || gjson.Get(afterBody, "input.0.role").String() != "user" {
		t.Fatalf("plugin not healthy after malformed envelope: %s", afterBody)
	}
}
