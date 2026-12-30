package main

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

func ktdTestConfig(t *testing.T, extraYAML string) registration {
	t.Helper()
	base := "enabled: true\nbackend_claude: true\nbackend_xai: true\nbackend_kimi: true\nmodels: [\"*\"]\ntools: [\"apply_patch\", \"exec\"]\n"
	if !strings.Contains(extraYAML, "kimi_agent_message_content_compat:") {
		base += "kimi_agent_message_content_compat: false\n"
	}
	if !strings.Contains(extraYAML, "repair_orphan_tool_outputs:") {
		base += "repair_orphan_tool_outputs: false\n"
	}
	reg, err := strictKimiConfig(t, base+extraYAML, 16)
	if err != nil {
		t.Fatalf("configure failed: %v", err)
	}
	t.Cleanup(func() { configureOrphanYAML(t, "enabled: true\n") })
	return reg
}

func ktdKimiRequest(body string) pluginapi.RequestInterceptRequest {
	return pluginapi.RequestInterceptRequest{
		SourceFormat:   "openai-response",
		ToFormat:       "openai-response",
		Model:          "kimi-k3.1-pro",
		RequestedModel: "kimi-k3.1-pro",
		Stream:         false,
		Body:           []byte(body),
	}
}

func ktdRunWire(t *testing.T, req pluginapi.RequestInterceptRequest) v8TerminationTestWire {
	t.Helper()
	wire, _ := strictRPC(t, req)
	return wire
}

func ktdAssertConflict400(t *testing.T, wire v8TerminationTestWire, forbidden ...string) {
	t.Helper()
	if !wire.Terminate || wire.TerminateScope != "request" || wire.StatusCode != 400 {
		t.Fatalf("expected request-scoped 400 Terminate, got Terminate=%v scope=%q status=%d", wire.Terminate, wire.TerminateScope, wire.StatusCode)
	}
	if len(wire.Body) != 0 {
		t.Fatalf("conflict Terminate must carry empty rewrite Body, got %d bytes", len(wire.Body))
	}
	if wire.ResponseHeaders.Get("Content-Type") != "application/json" {
		t.Fatalf("conflict Content-Type = %q", wire.ResponseHeaders.Get("Content-Type"))
	}
	if string(wire.ResponseBody) != ktdConflictBody {
		t.Fatalf("conflict body must equal constant redacted body, got %s", string(wire.ResponseBody))
	}
	if gjson.GetBytes(wire.ResponseBody, "error.code").String() != ktdConflictCode {
		t.Fatalf("conflict error.code mismatch: %s", string(wire.ResponseBody))
	}
	if !json.Valid(wire.ResponseBody) || len(wire.ResponseBody) > 512 {
		t.Fatalf("conflict body invalid or oversize: %d bytes", len(wire.ResponseBody))
	}
	for _, s := range forbidden {
		if s != "" && bytes.Contains(wire.ResponseBody, []byte(s)) {
			t.Fatalf("conflict body leaked marker %q", s)
		}
	}
}

// ktdCaptureStderrResult redirects os.Stderr to a pipe and starts a continuous
// draining goroutine BEFORE fn runs. It retains at most limit bytes, records
// overflow when total bytes written exceed limit, and keeps draining after
// overflow so writers never block on a full pipe. cleanup (restore stderr,
// close write end, join reader, close read end) is installed via defer before
// fn runs and also called explicitly before return, so Fatal/Goexit/panic
// inside fn still restore stderr, close and join. recovery on the caller side
// is the caller's responsibility.
func ktdCaptureStderrResult(t *testing.T, limit int, fn func()) (out string, total int64, overflow bool) {
	t.Helper()
	if limit < 0 {
		limit = 0
	}
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	origStderr := os.Stderr
	os.Stderr = w

	var mu sync.Mutex
	retained := make([]byte, 0, limit)
	var totalBytes int64
	overFlag := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 32768)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				mu.Lock()
				totalBytes += int64(n)
				if len(retained) < limit {
					room := limit - len(retained)
					take := n
					if take > room {
						take = room
					}
					retained = append(retained, buf[:take]...)
				}
				if totalBytes > int64(limit) {
					overFlag = true
				}
				mu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			os.Stderr = origStderr
			_ = w.Close()
			<-done
			_ = r.Close()
		})
	}
	defer cleanup()

	fn()
	cleanup()

	mu.Lock()
	defer mu.Unlock()
	return string(retained), totalBytes, overFlag
}

// ktdCaptureStderr captures stderr with a 4 MiB retention cap and fails rather
// than asserting privacy properties on silently truncated output.
func ktdCaptureStderr(t *testing.T, fn func()) string {
	t.Helper()
	const defaultCap = 4 << 20
	out, total, overflow := ktdCaptureStderrResult(t, defaultCap, fn)
	if overflow {
		t.Fatalf("stderr capture exceeded bounded retention cap %d bytes (observed %d bytes); refusing to assert on truncated capture", defaultCap, total)
	}
	return out
}

func ktdEffectiveRequestBody(respBody []byte, origBody string) string {
	if len(respBody) == 0 {
		return origBody
	}
	return string(respBody)
}

func ktdAssertToolDedupSubobjectShape(t *testing.T, rawTD any) map[string]any {
	t.Helper()
	td, ok := rawTD.(map[string]any)
	if !ok {
		t.Fatalf("tool_dedup must be an object: %T", rawTD)
	}
	wantKeys := []string{
		"ran", "preflight_ran", "preflight_leaves", "preflight_unique_emitted",
		"preflight_exact_duplicates", "kept", "dropped", "conflict", "changed",
		"budget_exceeded", "digest_basis", "original_pre_plugin", "post_plugin",
		"original_pre_plugin_total", "post_plugin_total",
		"original_pre_plugin_truncated", "post_plugin_truncated",
		"original_pre_plugin_budget_exceeded", "post_plugin_budget_exceeded",
	}
	if len(td) != len(wantKeys) {
		t.Fatalf("tool_dedup key count = %d, want %d: %v", len(td), len(wantKeys), td)
	}
	for _, k := range wantKeys {
		if _, exists := td[k]; !exists {
			t.Fatalf("tool_dedup missing key %q", k)
		}
	}
	for _, listKey := range []string{"original_pre_plugin", "post_plugin"} {
		lst, ok := td[listKey].([]any)
		if !ok {
			t.Fatalf("%s must be array: %T", listKey, td[listKey])
		}
		if len(lst) > ktdManifestLimit {
			t.Fatalf("%s exceeds entry cap: %d", listKey, len(lst))
		}
		for _, item := range lst {
			em, ok := item.(map[string]any)
			if !ok || len(em) != 5 {
				t.Fatalf("manifest leaf entry must have exact 5 keys: %v", item)
			}
			for _, ek := range []string{"path", "index", "canonical_ok", "qualified_name_sha256_16", "definition_sha256_16"} {
				if _, exists := em[ek]; !exists {
					t.Fatalf("manifest leaf entry missing %q: %v", ek, em)
				}
			}
		}
	}
	return td
}

func ktdAssertBoundedManifestEnvelope(t *testing.T, stderrText string, forbidden []string) map[string]any {
	t.Helper()
	const marker = "[cpa-apply-patch] kimi400_manifest "
	if strings.Count(stderrText, marker) != 1 {
		t.Fatalf("expected exactly one manifest line, got %d: %q", strings.Count(stderrText, marker), stderrText)
	}
	for _, s := range forbidden {
		if s != "" && strings.Contains(stderrText, s) {
			t.Fatalf("bounded diagnostic leaked forbidden marker %q in stderr", s)
		}
	}
	m := ktdParseSingleManifest(t, stderrText)
	wantKeys := []string{
		"v", "version", "stage", "diagnostic_contract", "source_format", "to_format",
		"stream", "pre_bytes", "post_bytes", "diag_max_body_bytes",
		"pre_body_scan_skipped", "post_body_scan_skipped", "top_field_bytes",
		"top_other_key_count", "top_keys_scanned", "top_keys_scan_truncated",
		"top_field_bytes_capped", "include_present", "include_scanned",
		"include_truncated", "include_has_reasoning_encrypted_content",
		"max_output_tokens_present", "input_is_array", "input_items",
		"input_items_truncated", "item_type_counts", "role_counts",
		"content_part_counts", "output_part_counts", "parts_truncated",
		"call_id_states", "reasoning_enc_states", "pairing",
		"agent_message_pre_count", "agent_message_pre_truncated", "tool_dedup",
	}
	if len(m) != len(wantKeys) {
		t.Fatalf("bounded manifest top-level key count = %d, want %d: %v", len(m), len(wantKeys), m)
	}
	for _, k := range wantKeys {
		if _, ok := m[k]; !ok {
			t.Fatalf("bounded manifest missing fixed key %q", k)
		}
	}
	tfb, ok := m["top_field_bytes"].(map[string]any)
	if !ok {
		t.Fatalf("top_field_bytes must be object: %T", m["top_field_bytes"])
	}
	if len(tfb) > 64 {
		t.Fatalf("top_field_bytes exceeds 64 entry cap: %d", len(tfb))
	}
	for k, v := range tfb {
		if !k400SafeKeyRe.MatchString(k) {
			t.Fatalf("top_field_bytes key %q fails k400SafeKeyRe disclosure boundary", k)
		}
		if _, ok := v.(float64); !ok {
			t.Fatalf("top_field_bytes value for %q must be numeric byte length: %T", k, v)
		}
	}
	pairing, ok := m["pairing"].(map[string]any)
	if !ok || len(pairing) != 6 {
		t.Fatalf("pairing must have exact 6 fixed keys: %v", m["pairing"])
	}
	if s, _ := pairing["seq_sha256_16"].(string); len(s) != 16 || !isHexString16(s) {
		t.Fatalf("pairing.seq_sha256_16 invalid: %v", pairing)
	}
	ktdAssertToolDedupSubobjectShape(t, m["tool_dedup"])
	return m
}

func ktdParseSingleManifest(t *testing.T, stderrText string) map[string]any {
	t.Helper()
	const marker = "[cpa-apply-patch] kimi400_manifest "
	if strings.Count(stderrText, marker) != 1 {
		t.Fatalf("expected exactly one manifest line, got %d in %q", strings.Count(stderrText, marker), stderrText)
	}
	line := stderrText[strings.Index(stderrText, marker)+len(marker):]
	if nl := strings.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("manifest JSON decode failed: %v", err)
	}
	return m
}

func TestKimiToolDedupSameArrayAndAdditionalEquivalent(t *testing.T) {
	ktdTestConfig(t, "")
	toolA := `{"name":"fn_alpha","type":"function","description":"alpha desc","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}`
	toolAReorder := `{"parameters": {"properties": {"a": {"type": "string"}}, "type": "object"}, "description": "alpha desc", "type": "function", "name": "fn_alpha"}`
	toolB := `{"type":"function","name":"fn_beta","description":"beta","parameters":{"type":"object","properties":{}}}`
	input1Raw := `{"type":"message","role":"user","content":[{"type":"input_text","text":"keep input item raw"}]}`

	body := `{"model":"kimi-k3.1-pro","tools":[` + toolA + `,` + toolAReorder + `,` + toolB + `],` +
		`"additional_tools":[` + toolAReorder + `],"input":[{"type":"additional_tools","tools":[` + toolA + `,` + toolAReorder + `]},` + input1Raw + `]}`

	wire := ktdRunWire(t, ktdKimiRequest(body))
	if wire.Terminate || len(wire.Body) == 0 {
		t.Fatalf("expected dedup rewrite Body, got Terminate=%v BodyLen=%d status=%d", wire.Terminate, len(wire.Body), wire.StatusCode)
	}
	out := wire.Body
	tools := gjson.GetBytes(out, "tools").Array()
	if len(tools) != 2 {
		t.Fatalf("expected 2 surviving top-level tools, got %d", len(tools))
	}
	if tools[0].Raw != toolA {
		t.Fatalf("first survivor raw bytes not preserved verbatim:\ngot  %s\nwant %s", tools[0].Raw, toolA)
	}
	if tools[1].Raw != toolB {
		t.Fatalf("second tool raw bytes/order changed:\ngot  %s\nwant %s", tools[1].Raw, toolB)
	}
	if n := len(gjson.GetBytes(out, "additional_tools").Array()); n != 0 {
		t.Fatalf("root additional_tools duplicates must be dropped, remaining %d", n)
	}
	if n := len(gjson.GetBytes(out, "input.0.tools").Array()); n != 0 {
		t.Fatalf("input.0 additional_tools duplicates must be dropped, remaining %d", n)
	}
	if n := len(gjson.GetBytes(out, "input").Array()); n != 2 {
		t.Fatalf("input item count must be unchanged, got %d", n)
	}
	if got := gjson.GetBytes(out, "input.0.type").String(); got != "additional_tools" {
		t.Fatalf("input.0 type changed: %s", got)
	}
	if got := gjson.GetBytes(out, "input.1").Raw; got != input1Raw {
		t.Fatalf("input.1 non-tool item changed: got %s want %s", got, input1Raw)
	}
}

func TestKimiToolDedupKeyOrderEqualButOneNotOnePointZero(t *testing.T) {
	fnWithMin := func(minLit string) string {
		return `{"type":"function","name":"fn_num","description":"n","strict":false,"parameters":{"type":"object","properties":{"n":{"type":"number","minimum":` + minLit + `}}}}`
	}
	ktdTestConfig(t, "")
	f1 := fnWithMin("1")
	f2Reordered := `{"parameters":{"properties":{"n":{"minimum":1,"type":"number"}},"type":"object"},"strict":false,"description":"n","name":"fn_num","type":"function"}`

	t.Run("key order only merges", func(t *testing.T) {
		wire := ktdRunWire(t, ktdKimiRequest(`{"model":"kimi-k3.1-pro","tools":[`+f1+`,`+f2Reordered+`]}`))
		if wire.Terminate || len(wire.Body) == 0 || len(gjson.GetBytes(wire.Body, "tools").Array()) != 1 {
			t.Fatalf("key-order-equal tools must merge into one, got Terminate=%v body=%s", wire.Terminate, string(wire.Body))
		}
		if gjson.GetBytes(wire.Body, "tools.0").Raw != f1 {
			t.Fatalf("first survivor raw not preserved on key-order merge")
		}
	})

	for _, bad := range []string{"1.0", "1e0"} {
		t.Run("numeric literal "+bad+" conflicts", func(t *testing.T) {
			f2 := fnWithMin(bad)
			wire := ktdRunWire(t, ktdKimiRequest(`{"model":"kimi-k3.1-pro","tools":[`+f1+`,`+f2+`]}`))
			ktdAssertConflict400(t, wire, "fn_num", `"minimum"`)
		})
	}

	t.Run("ref vs inlined $defs not approximated", func(t *testing.T) {
		refTool := `{"type":"function","name":"fn_ref","parameters":{"type":"object","$defs":{"S":{"type":"string"}},"properties":{"x":{"$ref":"#/$defs/S"}}}}`
		inlineTool := `{"type":"function","name":"fn_ref","parameters":{"type":"object","properties":{"x":{"type":"string"}}}}`
		wire := ktdRunWire(t, ktdKimiRequest(`{"model":"kimi-k3.1-pro","tools":[`+refTool+`,`+inlineTool+`]}`))
		ktdAssertConflict400(t, wire, "fn_ref")
	})
}

func TestKimiToolDedupFieldConflicts(t *testing.T) {
	ktdTestConfig(t, "")
	cases := []struct {
		name  string
		first string
		next  string
		leak  string
	}{
		{
			name:  "description conflict",
			first: `{"type":"function","name":"fn_conf_desc","description":"SENTINEL_DESC_A","parameters":{"type":"object"}}`,
			next:  `{"type":"function","name":"fn_conf_desc","description":"SENTINEL_DESC_B","parameters":{"type":"object"}}`,
			leak:  "SENTINEL_DESC_A",
		},
		{
			name:  "parameters conflict",
			first: `{"type":"function","name":"fn_conf_param","parameters":{"type":"object","properties":{"x":{"type":"string"}}}}`,
			next:  `{"type":"function","name":"fn_conf_param","parameters":{"type":"object","properties":{"x":{"type":"integer"}}}}`,
			leak:  "integer",
		},
		{
			name:  "strict conflict",
			first: `{"type":"function","name":"fn_conf_strict","strict":true,"parameters":{"type":"object"}}`,
			next:  `{"type":"function","name":"fn_conf_strict","strict":false,"parameters":{"type":"object"}}`,
			leak:  "fn_conf_strict",
		},
		{
			name:  "explicit false strict vs omitted strict conflict",
			first: `{"type":"function","name":"fn_conf_strict_omit","strict":false,"parameters":{"type":"object"}}`,
			next:  `{"type":"function","name":"fn_conf_strict_omit","parameters":{"type":"object"}}`,
			leak:  "fn_conf_strict_omit",
		},
		{
			name:  "format conflict",
			first: `{"type":"custom","name":"custom_fmt_tool","description":"cf","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}}`,
			next:  `{"type":"custom","name":"custom_fmt_tool","description":"cf","format":{"type":"text"}}`,
			leak:  "grammar",
		},
		{
			name:  "custom vs function type conflict",
			first: `{"type":"custom","name":"shape_tool_sentinel","description":"d"}`,
			next:  `{"type":"function","name":"shape_tool_sentinel","description":"d","parameters":{"type":"object"}}`,
			leak:  "shape_tool_sentinel",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"kimi-k3.1-pro","tools":[` + tc.first + `,` + tc.next + `]}`
			wire := ktdRunWire(t, ktdKimiRequest(body))
			ktdAssertConflict400(t, wire, tc.leak)
		})
	}
}

func TestKimiToolDedupDuplicateKeysSurrogatesAndTrailingData(t *testing.T) {
	ktdTestConfig(t, "")
	conflictBodies := []struct {
		name string
		body string
		leak string
	}{
		{
			name: "duplicate top-level tool key",
			body: `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"dupk_top_sentinel","description":"one","description":"two","parameters":{"type":"object"}}]}`,
			leak: "dupk_top_sentinel",
		},
		{
			name: "duplicate nested parameters key",
			body: `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"dupk_nested","parameters":{"type":"object","properties":{},"properties":{"x":{"type":"string"}}}}]}`,
			leak: "dupk_nested",
		},
		{
			name: "duplicate key beats mergeable neighbor",
			body: `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"dupk_pair","description":"same"},{"type":"function","name":"dupk_pair","description":"same","description":"same"}]}`,
			leak: "dupk_pair",
		},
		{
			name: "lone high surrogate",
			body: `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"sur_hi","description":"\ud800"}]}`,
			leak: "sur_hi",
		},
		{
			name: "lone low surrogate",
			body: `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"sur_lo","description":"\udc00"}]}`,
			leak: "sur_lo",
		},
	}
	for _, tc := range conflictBodies {
		t.Run(tc.name, func(t *testing.T) {
			if !json.Valid([]byte(tc.body)) {
				t.Fatalf("fixture should be syntactically valid JSON before strict decode: %s", tc.name)
			}
			wire := ktdRunWire(t, ktdKimiRequest(tc.body))
			ktdAssertConflict400(t, wire, tc.leak)
		})
	}

	t.Run("valid surrogate pair merges", func(t *testing.T) {
		one := `{"type":"function","name":"sur_ok","description":"\ud83d\ude00 ok"}`
		wire := ktdRunWire(t, ktdKimiRequest(`{"model":"kimi-k3.1-pro","tools":[`+one+`,`+one+`]}`))
		if wire.Terminate || len(wire.Body) == 0 || len(gjson.GetBytes(wire.Body, "tools").Array()) != 1 {
			t.Fatalf("valid surrogate pair must canonicalize and merge cleanly, got %v %s", wire.Terminate, string(wire.Body))
		}
	})

	t.Run("trailing data and depth rejected by canonical helper", func(t *testing.T) {
		if _, err := ktdCanonicalObject([]byte(`{"type":"function","name":"x"}{"more":1}`)); err == nil {
			t.Fatal("expected trailing-data rejection")
		}
		if _, err := ktdCanonicalObject([]byte(`{"type":"function","name":"x"} garbage`)); err == nil {
			t.Fatal("expected trailing garbage rejection")
		}
		tooDeep := `{"type":"function","name":"deep","p":` + strings.Repeat("[", 70) + strings.Repeat("]", 70) + `}`
		if _, err := ktdCanonicalObject([]byte(tooDeep)); err == nil {
			t.Fatal("expected depth cap rejection")
		}
	})

	t.Run("trailing body data fails closed to conflict", func(t *testing.T) {
		_, _, term, stats := dedupKimiToolDeclarations([]byte(`{"model":"kimi-k3.1-pro"} trailing`))
		if term == nil || stats.Conflict != 1 || term.StatusCode != 400 || !term.Terminate {
			t.Fatalf("expected conflict Terminate on invalid body JSON, got term=%+v stats=%+v", term, stats)
		}
	})
}

func TestKimiToolDedupNamespaceNonMergeAndUncappedQualification(t *testing.T) {
	ktdTestConfig(t, "")

	t.Run("different namespaces with conflicting same local name stay separate", func(t *testing.T) {
		body := `{"model":"kimi-k3.1-pro","tools":[` +
			`{"type":"namespace","name":"ns_one","tools":[{"type":"function","name":"js","description":"d1","parameters":{"type":"object"}}]},` +
			`{"type":"namespace","name":"ns_two","tools":[{"type":"function","name":"js","description":"d2","parameters":{"type":"object"}}]}]}`
		out, changed, term, stats := dedupKimiToolDeclarations([]byte(body))
		if term != nil || changed || string(out) != body || stats.Dropped != 0 || stats.Conflict != 0 {
			t.Fatalf("distinct namespaces must never merge or conflict: term=%v changed=%v stats=%+v", term != nil, changed, stats)
		}
	})

	t.Run("namespace wrappers never merged even when names repeat", func(t *testing.T) {
		leaf := `{"type":"function","name":"leaf_a","description":"la","parameters":{"type":"object"}}`
		body := `{"model":"kimi-k3.1-pro","tools":[` +
			`{"type":"namespace","name":"ns_dup","description":"wrapper-1","tools":[` + leaf + `]},` +
			`{"type":"namespace","name":"ns_dup","description":"wrapper-2","tools":[` + leaf + `]}]}`
		out, changed, term, stats := dedupKimiToolDeclarations([]byte(body))
		if term != nil || !changed || stats.Kept != 1 || stats.Dropped != 1 || stats.Conflict != 0 {
			t.Fatalf("expected leaf-only dedup inside wrappers: changed=%v stats=%+v term=%v", changed, stats, term)
		}
		wrappers := gjson.GetBytes(out, "tools").Array()
		if len(wrappers) != 2 {
			t.Fatalf("both namespace wrappers must survive, got %d", len(wrappers))
		}
		if wrappers[0].Get("name").String() != "ns_dup" || wrappers[0].Get("description").String() != "wrapper-1" || len(wrappers[0].Get("tools").Array()) != 1 {
			t.Fatalf("first namespace wrapper altered: %s", wrappers[0].Raw)
		}
		if wrappers[1].Get("name").String() != "ns_dup" || wrappers[1].Get("description").String() != "wrapper-2" || len(wrappers[1].Get("tools").Array()) != 0 {
			t.Fatalf("second namespace wrapper must keep wrapper fields and drop only leaf duplicate: %s", wrappers[1].Raw)
		}
	})

	t.Run("long names beyond 64 chars never collide or truncate", func(t *testing.T) {
		common := strings.Repeat("a", 70)
		nameA := common + "X1"
		nameB := common + "Y2"
		nsLong := strings.Repeat("namespace_", 8) + "end"
		toolA := `{"type":"function","name":"` + nameA + `","parameters":{"type":"object"}}`
		toolB := `{"type":"function","name":"` + nameB + `","parameters":{"type":"object"}}`
		body := `{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"` + nsLong + `","tools":[` + toolA + `,` + toolB + `]}]}`
		_, changed, term, stats := dedupKimiToolDeclarations([]byte(body))
		if term != nil || changed || stats.Dropped != 0 || stats.Kept != 2 {
			t.Fatalf("names differing after char 64 must stay distinct: changed=%v stats=%+v", changed, stats)
		}

		bodyEq := `{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"` + nsLong + `","tools":[` + toolA + `,` + toolA + `]}]}`
		outEq, changedEq, termEq, statsEq := dedupKimiToolDeclarations([]byte(bodyEq))
		if termEq != nil || !changedEq || statsEq.Dropped != 1 || len(gjson.GetBytes(outEq, "tools.0.tools").Array()) != 1 {
			t.Fatalf("long identical names must still dedup without truncation: changed=%v stats=%+v", changedEq, statsEq)
		}
	})

	t.Run("namespace children array and input namespace covered", func(t *testing.T) {
		tool := `{"type":"function","name":"child_fn","description":"c","parameters":{"type":"object"}}`
		body := `{"model":"kimi-k3.1-pro","input":[{"type":"namespace","name":"ns_children","children":[` + tool + `,` + tool + `]}]}`
		out, changed, term, stats := dedupKimiToolDeclarations([]byte(body))
		if term != nil || !changed || stats.Dropped != 1 || len(gjson.GetBytes(out, "input.0.children").Array()) != 1 {
			t.Fatalf("input namespace children array not deduped: changed=%v stats=%+v", changed, stats)
		}
		if gjson.GetBytes(out, "input.0.name").String() != "ns_children" {
			t.Fatalf("namespace wrapper name changed: %s", gjson.GetBytes(out, "input.0").Raw)
		}
	})

	t.Run("host qualification rules uncapped", func(t *testing.T) {
		qualCases := []struct {
			ns   string
			name string
			want string
		}{
			{"ns", "x", "ns__x"},
			{"ns__", "x", "ns__x"},
			{"ns", "ns__x", "ns__x"},
			{"ns", "x", "ns__x"},
			{"ns", "mcp__other", "mcp__other"},
			{"", "plain", "plain"},
		}
		for _, qc := range qualCases {
			if got := ktdQualifyNamespaceToolName(qc.ns, qc.name); got != qc.want {
				t.Fatalf("qualify(%q, %q) = %q, want %q", qc.ns, qc.name, got, qc.want)
			}
		}
	})
}

func TestKimiToolDedupToolSearchOutputCoverage(t *testing.T) {
	ktdTestConfig(t, "")
	toolA := `{"type":"function","name":"ts_fn_a","description":"ta","parameters":{"type":"object"}}`
	toolB := `{"type":"function","name":"ts_fn_b","description":"tb","parameters":{"type":"object"}}`
	body := `{"model":"kimi-k3.1-pro","tools":[{"type":"tool_search","execution":"client"}],` +
		`"input":[{"type":"tool_search_output","call_id":"ts_out_1","tools":[` + toolA + `,` + toolA + `]},` +
		`{"type":"tool_search_output","execution":"client","call_id":"ts_out_2","tools":[` + toolB + `]}]}`

	wire := ktdRunWire(t, ktdKimiRequest(body))
	if wire.Terminate || len(wire.Body) == 0 {
		t.Fatalf("expected tool_search_output dedup rewrite, got Terminate=%v body=%s", wire.Terminate, string(wire.Body))
	}
	if gjson.GetBytes(wire.Body, "tools.0.type").String() != "tool_search" {
		t.Fatalf("non-leaf tool_search declaration must stay untouched: %s", string(wire.Body))
	}
	if len(gjson.GetBytes(wire.Body, "input").Array()) != 2 {
		t.Fatalf("input item count changed: %s", string(wire.Body))
	}
	if len(gjson.GetBytes(wire.Body, "input.0.tools").Array()) != 1 {
		t.Fatalf("tool_search_output.0 tools not deduped: %s", string(wire.Body))
	}
	if gjson.GetBytes(wire.Body, "input.0.call_id").String() != "ts_out_1" || gjson.GetBytes(wire.Body, "input.1.call_id").String() != "ts_out_2" {
		t.Fatalf("tool_search_output call_id values changed: %s", string(wire.Body))
	}
	if len(gjson.GetBytes(wire.Body, "input.1.tools").Array()) != 1 {
		t.Fatalf("distinct tool_search_output.1 tools must remain: %s", string(wire.Body))
	}

	serverConflicting := `{"type":"function","name":"srv_fn","description":"one"},{"type":"function","name":"srv_fn","description":"two"}`
	serverBody := `{"model":"kimi-k3.1-pro","input":[{"type":"tool_search_output","execution":"server","call_id":"ts_srv","tools":[` + serverConflicting + `]}]}`
	t.Run("server tool_search_output manifest off empty envelope Body", func(t *testing.T) {
		ktdTestConfig(t, "")
		serverWire := ktdRunWire(t, ktdKimiRequest(serverBody))
		if serverWire.Terminate {
			t.Fatalf("server-execution tool_search_output must never terminate: status=%d", serverWire.StatusCode)
		}
		if len(serverWire.Body) != 0 {
			t.Fatalf("manifest off unchanged intercept intentionally returns empty envelope Body (main.go:479): %s", string(serverWire.Body))
		}
		if ktdEffectiveRequestBody(serverWire.Body, serverBody) != serverBody {
			t.Fatalf("effective request body must equal original serverBody byte-for-byte: %s", ktdEffectiveRequestBody(serverWire.Body, serverBody))
		}
	})
	t.Run("server tool_search_output manifest on non-empty envelope Body", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		var serverWire v8TerminationTestWire
		_ = ktdCaptureStderr(t, func() {
			serverWire = ktdRunWire(t, ktdKimiRequest(serverBody))
		})
		if serverWire.Terminate {
			t.Fatalf("server-execution tool_search_output must never terminate with manifest on: status=%d", serverWire.StatusCode)
		}
		if len(serverWire.Body) == 0 || string(serverWire.Body) != serverBody {
			t.Fatalf("manifest on unchanged intercept intentionally returns newBody in envelope Body (main.go:477): %s", string(serverWire.Body))
		}
		if ktdEffectiveRequestBody(serverWire.Body, serverBody) != serverBody {
			t.Fatalf("manifest on effective request body must equal original serverBody: %s", ktdEffectiveRequestBody(serverWire.Body, serverBody))
		}
	})
}

func TestKimiToolDedupGuard422Precedence(t *testing.T) {
	reg := ktdTestConfig(t, "kimi_agent_message_reject_lossy: true\nkimi_agent_message_content_compat: false\nkimi400_manifest: true\n")
	if reg.SchemaVersion != 2 || !loadedConfig().KimiAgentMessageRejectLossy {
		t.Fatalf("strict config must negotiate schema 2 and store strict flag: reg=%+v", reg)
	}
	const marker = "[cpa-apply-patch] kimi400_manifest "

	unsafeBody := `{"model":"kimi-k3.1-pro","tools":[` +
		`{"type":"function","name":"conf_tool","description":"A"},{"type":"function","name":"conf_tool","description":"B"}],` +
		`"input":[{"type":"agent_message","author":"w","recipient":"m","content":[{"type":"input_text","text":"plain"},{"type":"encrypted_content","encrypted_content":"OPAQUE_SECRET_SENTINEL"}]}]}`

	stderrText := ktdCaptureStderr(t, func() {
		wire := ktdRunWire(t, ktdKimiRequest(unsafeBody))
		if !wire.Terminate || wire.TerminateScope != "request" || wire.StatusCode != 422 {
			t.Fatalf("strict guard must win with 422 Terminate, got Terminate=%v status=%d", wire.Terminate, wire.StatusCode)
		}
		if !bytes.Contains(wire.ResponseBody, []byte("kimi_agent_context_not_supported")) || bytes.Contains(wire.ResponseBody, []byte("kimi_tool_declaration_conflict")) {
			t.Fatalf("expected strict guard 422 body not dedup conflict, got %s", string(wire.ResponseBody))
		}
		if bytes.Contains(wire.ResponseBody, []byte("OPAQUE_SECRET_SENTINEL")) || len(wire.Body) != 0 {
			t.Fatalf("strict 422 leaked sentinel or carried rewrite body")
		}
	})
	if strings.Contains(stderrText, marker) {
		t.Fatalf("strict 422 at main.go:409-415 must precede dedup and manifest, stderr=%q", stderrText)
	}

	safeBody := `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"safe_t","description":"d"},{"type":"function","name":"safe_t","description":"d"}],` +
		`"input":[{"type":"agent_message","author":"w","recipient":"m","content":[{"type":"input_text","text":"SAFE_PLAIN_TASK"}]}]}`
	wire := ktdRunWire(t, ktdKimiRequest(safeBody))
	if wire.Terminate || len(wire.Body) == 0 {
		t.Fatalf("safe agent_message + equivalent dedup must rewrite Body, got Terminate=%v status=%d", wire.Terminate, wire.StatusCode)
	}
	if len(gjson.GetBytes(wire.Body, "tools").Array()) != 1 {
		t.Fatalf("safe strict path must dedup equivalent tools: %s", string(wire.Body))
	}
	for _, item := range gjson.GetBytes(wire.Body, "input").Array() {
		if item.Get("type").String() == "agent_message" {
			t.Fatalf("safe strict compat must have flattened agent_message: %s", string(wire.Body))
		}
	}
	if !bytes.Contains(wire.Body, []byte("SAFE_PLAIN_TASK")) {
		t.Fatalf("safe plaintext task lost during strict compat + dedup: %s", string(wire.Body))
	}
}

func TestKimiToolDedupNonKimiAndNonScopeByteIdentity(t *testing.T) {
	ktdTestConfig(t, "kimi_agent_message_reject_lossy: true\nkimi_agent_message_content_compat: true\nkimi_reasoning_input_compat: true\nrepair_orphan_tool_outputs: true\nkimi400_manifest: true\n")

	body := `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"dup_nonkimi","description":"one"},{"type":"function","name":"dup_nonkimi","description":"two"}],` +
		`"input":[{"type":"agent_message","content":[{"type":"input_text","text":"hi"},{"type":"encrypted_content","encrypted_content":"ENC"}]},{"type":"reasoning","content":null}]}`
	dupOnlyTools := `[{"type":"function","name":"dup_nonkimi","description":"one"},{"type":"function","name":"dup_nonkimi","description":"two"}]`
	nonKimiBody := `{"model":"gpt-6.1-sol","tools":` + dupOnlyTools + `,"input":[{"type":"function_call_output","output":"orphan"}]}`

	cases := []pluginapi.RequestInterceptRequest{
		{SourceFormat: "openai-response", ToFormat: "codex", Model: "gpt-6.1-sol", RequestedModel: "gpt-6.1-sol", Body: []byte(nonKimiBody)},
		{SourceFormat: "openai-response", ToFormat: "openai-response", Model: "gpt-6.1-sol", RequestedModel: "gpt-6.1-sol", Body: []byte(nonKimiBody)},
		{SourceFormat: "openai-response", ToFormat: "codex", Model: "grok-4.7", RequestedModel: "grok-4.7", Body: []byte(nonKimiBody)},
		{SourceFormat: "claude", ToFormat: "kimi", Model: "kimi-k3.1-pro", RequestedModel: "kimi-k3.1-pro", Body: []byte(body)},
		{SourceFormat: "openai", ToFormat: "kimi", Model: "kimi-k3.1-pro", RequestedModel: "kimi-k3.1-pro", Body: []byte(body)},
	}
	for i, req := range cases {
		wire := ktdRunWire(t, req)
		if wire.Terminate || len(wire.Body) != 0 {
			t.Fatalf("case %d non-scope request must return empty unchanged response, got Terminate=%v status=%d body=%s", i, wire.Terminate, wire.StatusCode, string(wire.Body))
		}
	}

	t.Run("kimi no-op manifest off envelope empty and effective body identical", func(t *testing.T) {
		ktdTestConfig(t, "")
		noDupBody := `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"solo_fn","description":"solo","parameters":{"type":"object"}}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`
		wire := ktdRunWire(t, ktdKimiRequest(noDupBody))
		if wire.Terminate || len(wire.Body) != 0 {
			t.Fatalf("Kimi no-op manifest off must return Terminate=false and empty envelope Body (main.go:479), got term=%v body=%s", wire.Terminate, string(wire.Body))
		}
		if ktdEffectiveRequestBody(wire.Body, noDupBody) != noDupBody {
			t.Fatalf("Kimi no-op effective request body must be byte-identical: %s", ktdEffectiveRequestBody(wire.Body, noDupBody))
		}
	})
	t.Run("kimi no-op manifest on envelope Body equals newBody", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		noDupBody := `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"solo_fn","description":"solo","parameters":{"type":"object"}}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`
		var wire v8TerminationTestWire
		_ = ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(noDupBody))
		})
		if wire.Terminate || string(wire.Body) != noDupBody || len(wire.Body) == 0 {
			t.Fatalf("Kimi no-op manifest on must return Terminate=false and non-empty Body==newBody (main.go:477), got term=%v body=%s", wire.Terminate, string(wire.Body))
		}
		if ktdEffectiveRequestBody(wire.Body, noDupBody) != noDupBody {
			t.Fatalf("manifest on effective request body must be byte-identical: %s", ktdEffectiveRequestBody(wire.Body, noDupBody))
		}
	})
}

func TestKimiToolDedupCustomToolNamesCallIDIndexAndSSEParity(t *testing.T) {
	ktdTestConfig(t, "")
	execCustom1 := `{"type":"custom","name":"exec","description":"run shell","format":{"type":"grammar","syntax":"lark","definition":"start: /.+/"}}`
	execCustomDup := `{"format":{"definition":"start: /.+/","syntax":"lark","type":"grammar"},"description":"run shell","name":"exec","type":"custom"}`
	body := `{"model":"kimi-k3.1-pro","tools":[` + execCustom1 + `,` + execCustomDup + `,` +
		`{"type":"function","name":"plain_fn_keep","description":"plain","parameters":{"type":"object","properties":{"q":{"type":"string"}}}}],` +
		`"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"run it"}]},` +
		`{"type":"additional_tools","tools":[{"type":"custom","name":"apply_patch","description":"patch"}]},` +
		`{"type":"custom_tool_call","call_id":"call_parity_1","name":"exec","input":"echo one"},` +
		`{"type":"function_call_output","call_id":"call_fn_9","output":"out9","id":"fco_keep_1"}` +
		`]}`

	cfg := loadedConfig()
	refBody, _ := rewriteRequestBody(cfg, []byte(body))
	wire := ktdRunWire(t, ktdKimiRequest(body))
	if wire.Terminate || len(wire.Body) == 0 {
		t.Fatalf("expected changed body from dedup, got Terminate=%v body=%s", wire.Terminate, string(wire.Body))
	}
	if len(gjson.GetBytes(refBody, "tools").Array()) != 3 {
		t.Fatalf("pre-dedup reference rewrite must still contain duplicate exec, got %s", string(refBody))
	}

	refInput := gjson.GetBytes(refBody, "input").Array()
	outInput := gjson.GetBytes(wire.Body, "input").Array()
	if len(refInput) != len(outInput) || len(outInput) != 4 {
		t.Fatalf("input item count changed by dedup: ref=%d out=%d", len(refInput), len(outInput))
	}
	for i := range refInput {
		if refInput[i].Raw != outInput[i].Raw {
			t.Fatalf("dedup altered input[%d] item bytes:\nref %s\nout %s", i, refInput[i].Raw, outInput[i].Raw)
		}
	}
	if gjson.GetBytes(wire.Body, "input.2.call_id").String() != "call_parity_1" || gjson.GetBytes(wire.Body, "input.3.call_id").String() != "call_fn_9" {
		t.Fatalf("call_id values changed: %s", string(wire.Body))
	}

	preNames := customToolNames(cfg, refBody)
	postNames := customToolNames(cfg, wire.Body)
	origNames := customToolNames(cfg, []byte(body))
	if !reflect.DeepEqual(preNames, postNames) || !reflect.DeepEqual(origNames, postNames) {
		t.Fatalf("customToolNames parity mismatch:\norig=%v\npre=%v\npost=%v", origNames, preNames, postNames)
	}

	nonStream := []byte(`{"id":"resp_p","object":"response","status":"completed","output":[` +
		`{"type":"function_call","id":"fc_x1","call_id":"call_restore_1","name":"exec","arguments":"{\"input\":\"echo restored\"}","status":"completed"},` +
		`{"type":"function_call","id":"fc_keep2","call_id":"call_plain_2","name":"plain_fn_keep","arguments":"{\"q\":\"abc\"}","status":"completed"}]}`)
	for label, origArg := range map[string][]byte{"pre-plugin OriginalRequest": []byte(body), "post-plugin OriginalRequest": wire.Body} {
		got, changed := restorePassthroughBody(cfg, "openai-response", origArg, wire.Body, nonStream)
		if !changed || len(got) == 0 {
			t.Fatalf("%s: expected non-stream restore rewrite", label)
		}
		arr := gjson.GetBytes(got, "output").Array()
		if len(arr) != 2 || arr[0].Get("type").String() != "custom_tool_call" || arr[0].Get("call_id").String() != "call_restore_1" || arr[0].Get("name").String() != "exec" || arr[0].Get("input").String() != "echo restored" {
			t.Fatalf("%s: restored output[0] wrong: %s", label, string(got))
		}
		if arr[1].Get("type").String() != "function_call" || arr[1].Get("name").String() != "plain_fn_keep" || arr[1].Get("arguments").String() == "" {
			t.Fatalf("%s: non-bridged plain function must not be restored as custom: %s", label, string(got))
		}
	}

	sseChunk := []byte("event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"fc_x1\",\"call_id\":\"call_restore_1\",\"name\":\"exec\",\"arguments\":\"{\\\"input\\\":\\\"echo sse\\\"}\",\"status\":\"completed\"}}\n\n")
	rpcBytes, err := json.Marshal(interceptRPC{
		SourceFormat:    "openai-response",
		Model:           "kimi-k3.1-pro",
		RequestedModel:  "kimi-k3.1-pro",
		OriginalRequest: wire.Body,
		RequestBody:     wire.Body,
		Body:            sseChunk,
		ChunkIndex:      0,
	})
	if err != nil {
		t.Fatalf("marshal interceptRPC: %v", err)
	}
	envRaw, err := interceptStreamChunk(rpcBytes)
	if err != nil {
		t.Fatalf("interceptStreamChunk error: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(envRaw, &env); err != nil || !env.OK {
		t.Fatalf("interceptStreamChunk envelope bad: %s", string(envRaw))
	}
	var sr pluginapi.StreamChunkInterceptResponse
	if err := json.Unmarshal(env.Result, &sr); err != nil {
		t.Fatalf("decode StreamChunkInterceptResponse: %v", err)
	}
	if len(sr.Body) == 0 || !bytes.Contains(sr.Body, []byte(`"type":"custom_tool_call"`)) || !bytes.Contains(sr.Body, []byte(`"call_id":"call_restore_1"`)) || !bytes.Contains(sr.Body, []byte(`"output_index":0`)) || !bytes.Contains(sr.Body, []byte(`echo sse`)) {
		t.Fatalf("SSE chunk restore after dedup failed: %s", string(sr.Body))
	}
}

func TestKimiToolDedupManifestPrivacyAndCounts(t *testing.T) {
	const marker = "[cpa-apply-patch] kimi400_manifest "

	t.Run("dedup success manifest", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		secretA := `{"type":"function","name":"SENTINEL_TOOL_NAME_secret77","description":"SENTINEL_DESC_secret88","parameters":{"type":"object","properties":{"p":{"type":"string","description":"SENTINEL_PARAM_secret99"}}}}`
		secretADup := `{"description":"SENTINEL_DESC_secret88","parameters":{"properties":{"p":{"type":"string","description":"SENTINEL_PARAM_secret99"}},"type":"object"},"name":"SENTINEL_TOOL_NAME_secret77","type":"function"}`
		secretB := `{"type":"function","name":"SENTINEL_OTHER_tool_name","description":"keep","parameters":{"type":"object"}}`
		body := `{"model":"kimi-k3.1-pro","tools":[` + secretA + `,` + secretADup + `,` + secretB + `],` +
			`"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"SENTINEL_PROMPT_secret100"}]},` +
			`{"type":"function_call","call_id":"call_SENTINEL_cid_123","name":"SENTINEL_TOOL_NAME_secret77","arguments":"{}"}]}`

		var wire v8TerminationTestWire
		stderrText := ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(body))
		})
		if wire.Terminate || len(wire.Body) == 0 {
			t.Fatalf("expected successful dedup rewrite, got Terminate=%v body=%s", wire.Terminate, string(wire.Body))
		}
		for _, s := range []string{"SENTINEL_TOOL_NAME_secret77", "SENTINEL_DESC_secret88", "SENTINEL_PARAM_secret99", "SENTINEL_PROMPT_secret100", "call_SENTINEL_cid_123", "SENTINEL_OTHER_tool_name"} {
			if strings.Contains(stderrText, s) {
				t.Fatalf("manifest stderr leaked raw sentinel %q: %s", s, stderrText)
			}
		}
		m := ktdParseSingleManifest(t, stderrText)
		td, ok := m["tool_dedup"].(map[string]any)
		if !ok {
			t.Fatalf("manifest missing tool_dedup object: %v", m)
		}
		if td["ran"] != true || td["conflict"] != float64(0) || td["kept"] != float64(2) || td["dropped"] != float64(1) || td["changed"] != true {
			t.Fatalf("tool_dedup counts mismatch: %v", td)
		}
		if td["original_pre_plugin_total"] != float64(3) || td["post_plugin_total"] != float64(2) {
			t.Fatalf("tool_dedup totals mismatch: %v", td)
		}
		preList, ok := td["original_pre_plugin"].([]any)
		if !ok || len(preList) != 3 {
			t.Fatalf("original_pre_plugin list wrong: %v", td["original_pre_plugin"])
		}
		postList, ok := td["post_plugin"].([]any)
		if !ok || len(postList) != 2 {
			t.Fatalf("post_plugin list wrong: %v", td["post_plugin"])
		}
		for _, raw := range append(preList, postList...) {
			entry, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("manifest leaf entry not object: %v", raw)
			}
			p, _ := entry["path"].(string)
			if !strings.HasPrefix(p, "tools") && !strings.HasPrefix(p, "input.") && p != "additional_tools" {
				t.Fatalf("manifest entry path unexpected: %q", p)
			}
			if _, ok := entry["index"].(float64); !ok {
				t.Fatalf("manifest entry index not numeric: %v", entry)
			}
			qh, _ := entry["qualified_name_sha256_16"].(string)
			dh, _ := entry["definition_sha256_16"].(string)
			if len(qh) != 16 || len(dh) != 16 || !isHexString16(qh) || !isHexString16(dh) {
				t.Fatalf("manifest digests invalid: %v", entry)
			}
			if entry["canonical_ok"] != true {
				t.Fatalf("manifest canonical_ok should be true for clean tools: %v", entry)
			}
		}
		if strings.Contains(stderrText, marker+" ") && strings.Contains(stderrText, `"name":`) {
			t.Fatalf("manifest contains raw name field: %s", stderrText)
		}
	})

	t.Run("conflict manifest privacy and single line", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		body := `{"model":"kimi-k3.1-pro","tools":[` +
			`{"type":"function","name":"SENTINEL_CONF_tool","description":"SENTINEL_CONF_desc_A"},{"type":"function","name":"SENTINEL_CONF_tool","description":"SENTINEL_CONF_desc_B"}]}`
		var wire v8TerminationTestWire
		stderrText := ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(body))
		})
		ktdAssertConflict400(t, wire, "SENTINEL_CONF_tool", "SENTINEL_CONF_desc_A", "SENTINEL_CONF_desc_B")
		for _, s := range []string{"SENTINEL_CONF_tool", "SENTINEL_CONF_desc_A", "SENTINEL_CONF_desc_B"} {
			if strings.Contains(stderrText, s) {
				t.Fatalf("conflict manifest leaked sentinel %q: %s", s, stderrText)
			}
		}
		m := ktdParseSingleManifest(t, stderrText)
		td := m["tool_dedup"].(map[string]any)
		if td["ran"] != true || td["conflict"] != float64(1) || td["changed"] != false {
			t.Fatalf("conflict manifest flags wrong: %v", td)
		}
		if td["original_pre_plugin_total"] != td["post_plugin_total"] {
			t.Fatalf("conflict manifest must not reflect partial body drops: %v", td)
		}
	})

	t.Run("non-Kimi manifest still silent", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		stderrText := ktdCaptureStderr(t, func() {
			w := ktdRunWire(t, pluginapi.RequestInterceptRequest{
				SourceFormat:   "openai-response",
				ToFormat:       "codex",
				Model:          "gpt-6.1-sol",
				RequestedModel: "gpt-6.1-sol",
				Body:           []byte(`{"model":"gpt-6.1-sol","tools":[{"type":"function","name":"x","description":"a"},{"type":"function","name":"x","description":"b"}]}`),
			})
			if w.Terminate {
				t.Fatalf("non-Kimi conflict must never Terminate: %+v", w)
			}
		})
		if stderrText != "" {
			t.Fatalf("non-Kimi manifest must stay silent, got %q", stderrText)
		}
	})

	t.Run("stderr capture drains past retention cap without deadlock", func(t *testing.T) {
		origStderr := os.Stderr
		limit := 4096
		payload := strings.Repeat("ktd-cap-drain-line-0123456789\n", 8192) + "END_MARK"
		out, total, overflow := ktdCaptureStderrResult(t, limit, func() {
			n, werr := os.Stderr.WriteString(payload)
			if werr != nil || n != len(payload) {
				panic("stderr write failed during drain test")
			}
		})
		if os.Stderr != origStderr {
			t.Fatal("os.Stderr not restored after drain test")
		}
		if !overflow {
			t.Fatalf("expected overflow for %d written bytes over %d cap", len(payload), limit)
		}
		if total != int64(len(payload)) {
			t.Fatalf("total drained bytes = %d, want exact %d (draining must continue after cap overflow)", total, len(payload))
		}
		if len(out) != limit || out != payload[:limit] {
			t.Fatalf("retained bytes must equal exact first %d bytes, got len=%d", limit, len(out))
		}
	})

	t.Run("stderr capture exact small write no overflow", func(t *testing.T) {
		origStderr := os.Stderr
		out, total, overflow := ktdCaptureStderrResult(t, 1024, func() {
			_, _ = os.Stderr.WriteString("line-one\n")
		})
		if os.Stderr != origStderr || overflow || total != 9 || out != "line-one\n" {
			t.Fatalf("small capture mismatch: out=%q total=%d overflow=%v restored=%v", out, total, overflow, os.Stderr == origStderr)
		}
	})

	t.Run("stderr capture cleanup runs on panic before recover", func(t *testing.T) {
		origStderr := os.Stderr
		recovered := func() (val any) {
			defer func() { val = recover() }()
			_, _, _ = ktdCaptureStderrResult(t, 4096, func() {
				_, _ = os.Stderr.WriteString("before-panic\n")
				panic("ktd-capture-panic-probe")
			})
			return nil
		}()
		if recovered != "ktd-capture-panic-probe" {
			t.Fatalf("expected panic to propagate after cleanup, got %v", recovered)
		}
		if os.Stderr != origStderr {
			t.Fatal("os.Stderr not restored after panic cleanup")
		}
	})

	t.Run("stderr capture cleanup runs on runtime Goexit", func(t *testing.T) {
		origStderr := os.Stderr
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			_, _, _ = ktdCaptureStderrResult(t, 4096, func() {
				_, _ = os.Stderr.WriteString("before-goexit\n")
				runtime.Goexit()
			})
		}()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("stderr capture cleanup deadlocked on runtime.Goexit")
		}
		if os.Stderr != origStderr {
			t.Fatal("os.Stderr not restored after runtime.Goexit cleanup")
		}
	})

	t.Run("oversize body rejection uses reduced fixed-key diagnostic without body scans", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		cases := []struct {
			name string
			body string
		}{
			{
				name: "above diag skip threshold below max body",
				body: `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"SENTINEL_OVER5_tool","description":"dA"},{"type":"function","name":"SENTINEL_OVER5_tool","description":"dB"}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + strings.Repeat("SENTINEL_OVER5_PAD_", 230000) + `"}]}]}`,
			},
			{
				name: "above max body budget",
				body: `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"SENTINEL_OVER32_tool","description":"dA"}],"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + strings.Repeat("SENTINEL_OVER32_PAD_", 1900000) + `"}]}]}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if len(tc.body) <= ktdDiagMaxBodyBytes {
					t.Fatalf("fixture body must exceed diag skip threshold: len=%d", len(tc.body))
				}
				var wire v8TerminationTestWire
				stderrText := ktdCaptureStderr(t, func() {
					wire = ktdRunWire(t, ktdKimiRequest(tc.body))
				})
				ktdAssertConflict400(t, wire, "SENTINEL_OVER5", "SENTINEL_OVER32")
				if len(stderrText) >= 32768 {
					t.Fatalf("reduced fixed-key oversize diagnostic must stay tiny (<32 KiB), got %d bytes", len(stderrText))
				}
				m := ktdAssertBoundedManifestEnvelope(t, stderrText, []string{"SENTINEL_OVER5_tool", "SENTINEL_OVER5_PAD_", "SENTINEL_OVER32_tool", "SENTINEL_OVER32_PAD_"})
				if m["pre_body_scan_skipped"] != true || m["post_body_scan_skipped"] != true {
					t.Fatalf("oversize path must set pre/post body scan skipped true: %v %v", m["pre_body_scan_skipped"], m["post_body_scan_skipped"])
				}
				if len(m["top_field_bytes"].(map[string]any)) != 0 || len(m["item_type_counts"].(map[string]any)) != 0 || len(m["content_part_counts"].(map[string]any)) != 0 {
					t.Fatalf("oversize reduced path must leave body-derived maps empty: %v", m["top_field_bytes"])
				}
				td := m["tool_dedup"].(map[string]any)
				if td["original_pre_plugin_total"] != float64(0) || len(td["original_pre_plugin"].([]any)) != 0 {
					t.Fatalf("oversize tool_dedup must skip entries with zero total: %v", td["original_pre_plugin_total"])
				}
				if td["original_pre_plugin_budget_exceeded"] != true || td["post_plugin_budget_exceeded"] != true {
					t.Fatalf("oversize tool_dedup must flag side budget exceeded: %v %v", td["original_pre_plugin_budget_exceeded"], td["post_plugin_budget_exceeded"])
				}
			})
		}
	})

	t.Run("large input history and content parts truncate within fixed tag allowlists", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		var sb strings.Builder
		sb.WriteString(`{"model":"kimi-k3.1-pro","input":[`)
		totalItems := ktdDiagMaxInputItems + 50
		for i := 0; i < totalItems; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			if i == 0 {
				sb.WriteString(`{"type":"message","role":"user","content":[`)
				for p := 0; p < 200; p++ {
					if p > 0 {
						sb.WriteByte(',')
					}
					sb.WriteString(`{"type":"input_text","text":"SENTINEL_PART_TEXT_88"}`)
				}
				sb.WriteString(`]}`)
			} else if i == 10 {
				sb.WriteString(`{"type":"unknown_SENTINEL_TYPE_99","role":"role_SENTINEL_ROLE_98","content":[{"type":"SENTINEL_PART_TYPE_66","text":"x"}]}`)
			} else {
				sb.WriteString(`{"type":"message","role":"user","content":[{"type":"input_text","text":"SENTINEL_HIST_PROMPT_77"}]}`)
			}
		}
		sb.WriteString(`]}`)
		body := sb.String()
		var wire v8TerminationTestWire
		stderrText := ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(body))
		})
		if wire.Terminate {
			t.Fatalf("large non-conflicting history must not terminate on dedup, status=%d", wire.StatusCode)
		}
		m := ktdAssertBoundedManifestEnvelope(t, stderrText, []string{"SENTINEL_PART_TEXT_88", "SENTINEL_TYPE_99", "SENTINEL_ROLE_98", "SENTINEL_PART_TYPE_66", "SENTINEL_HIST_PROMPT_77"})
		if m["input_items"] != float64(ktdDiagMaxInputItems) || m["input_items_truncated"] != true || m["parts_truncated"] != true {
			t.Fatalf("input/part truncation limits not reported accurately: items=%v trunc=%v partsTrunc=%v", m["input_items"], m["input_items_truncated"], m["parts_truncated"])
		}
		itc := m["item_type_counts"].(map[string]any)
		for k := range itc {
			if !k400KnownItemTypes[k] && k != "__absent__" && k != "__other__" {
				t.Fatalf("item_type_counts key outside fixed allowlist: %q", k)
			}
		}
		if itc["__other__"] == nil {
			t.Fatalf("unknown type must map to __other__: %v", itc)
		}
		rc := m["role_counts"].(map[string]any)
		for k := range rc {
			if !ktdDiagKnownRoles[k] && k != "__absent__" && k != "__other__" {
				t.Fatalf("role_counts key outside fixed allowlist: %q", k)
			}
		}
		cpc := m["content_part_counts"].(map[string]any)
		allowedPartTags := map[string]bool{"__nonobject__": true}
		for k := range k400KnownPartTypes {
			allowedPartTags[k] = true
		}
		allowedPartTags["__absent__"] = true
		allowedPartTags["__other__"] = true
		for fullK := range cpc {
			slash := strings.IndexByte(fullK, '/')
			if slash < 0 {
				t.Fatalf("content_part_counts key missing slash separator: %q", fullK)
			}
			itPart, pPart := fullK[:slash], fullK[slash+1:]
			if (!k400KnownItemTypes[itPart] && itPart != "__absent__" && itPart != "__other__") || !allowedPartTags[pPart] {
				t.Fatalf("content_part_counts key outside fixed Cartesian allowlist: %q", fullK)
			}
		}
		// Bound serialized manifest size (256 KiB generous ceiling for fixed maps + <=512 leaf digests).
		if len(stderrText) >= 256*1024 {
			t.Fatalf("manifest output exceeds bounded size ceiling: %d bytes", len(stderrText))
		}
	})

	t.Run("bounded diagnostic redaction and inherited top_field_bytes boundary on success and conflict", func(t *testing.T) {
		// Privacy contract: tool_dedup is structurally redacted. Inherited
		// top_field_bytes intentionally exposes schema-shaped root key names
		// matching k400SafeKeyRe (e.g. "okKey" below, byte lengths only, never
		// values); non-matching key names are only counted in top_other_key_count.
		longCid := "call_" + strings.Repeat("SENTINEL_LONGCID_", 400)
		baseInput := `,"input":[{"type":"function_call","call_id":"call_SENTINEL_CID_14","name":"SENTINEL_TOOL_NAME_11","arguments":"{\"a\":\"SENTINEL_ARGS_16\"}"},` +
			`{"type":"custom_tool_call_output","call_id":"` + longCid + `","output":"SENTINEL_OUT_17"},` +
			`{"type":"reasoning","encrypted_content":"SENTINEL_ENC_15"}]}`
		rootPre := `{"model":"kimi-k3.1-pro","okKey":"SENTINEL_VAL_A","bad key SENTINEL_BADKEY":"v","tools":[`
		okTools := `{"type":"function","name":"SENTINEL_TOOL_NAME_11","description":"SENTINEL_DESC_12","parameters":{"type":"object"}}]`
		confTools := `{"type":"function","name":"SENTINEL_TOOL_NAME_11","description":"SENTINEL_DESC_12","parameters":{"type":"object"}},{"type":"function","name":"SENTINEL_TOOL_NAME_11","description":"SENTINEL_OTHER_DESC_19","parameters":{"type":"object"}}]`
		forbidden := []string{
			"SENTINEL_VAL_A", "SENTINEL_BADKEY", "SENTINEL_TOOL_NAME_11", "SENTINEL_DESC_12",
			"SENTINEL_OTHER_DESC_19", "call_SENTINEL_CID_14", "SENTINEL_LONGCID_",
			"SENTINEL_OUT_17", "SENTINEL_ENC_15", "SENTINEL_ARGS_16",
		}

		t.Run("success path", func(t *testing.T) {
			ktdTestConfig(t, "kimi400_manifest: true\n")
			body := rootPre + okTools + baseInput
			var wire v8TerminationTestWire
			stderrText := ktdCaptureStderr(t, func() {
				wire = ktdRunWire(t, ktdKimiRequest(body))
			})
			if wire.Terminate {
				t.Fatalf("success fixture must not terminate: status=%d", wire.StatusCode)
			}
			m := ktdAssertBoundedManifestEnvelope(t, stderrText, forbidden)
			tfb := m["top_field_bytes"].(map[string]any)
			if _, ok := tfb["okKey"]; !ok {
				t.Fatalf("inherited schema-shaped key okKey expected in top_field_bytes on non-oversize path: %v", tfb)
			}
			if m["top_other_key_count"] == nil || m["top_other_key_count"].(float64) < 1 {
				t.Fatalf("non-schema key must be counted in top_other_key_count: %v", m["top_other_key_count"])
			}
			cidStates := m["call_id_states"].(map[string]any)
			if cidStates["oversize"] == nil || cidStates["oversize"].(float64) < 1 {
				t.Fatalf("long call_id must count under oversize state without emitting string: %v", cidStates)
			}
		})

		t.Run("conflict path", func(t *testing.T) {
			ktdTestConfig(t, "kimi400_manifest: true\n")
			body := rootPre + confTools + baseInput
			var wire v8TerminationTestWire
			stderrText := ktdCaptureStderr(t, func() {
				wire = ktdRunWire(t, ktdKimiRequest(body))
			})
			ktdAssertConflict400(t, wire, forbidden...)
			m := ktdAssertBoundedManifestEnvelope(t, stderrText, forbidden)
			td := m["tool_dedup"].(map[string]any)
			if td["conflict"] != float64(1) {
				t.Fatalf("conflict manifest must report conflict=1: %v", td)
			}
		})
	})

	// v4 item 4: exposed processed-counter exact-limit and one-over subtests (AUTHORED_UNRUN).
	sumCounts := func(mp map[string]any) float64 {
		var s float64
		for _, v := range mp {
			fv, ok := v.(float64)
			if !ok {
				t.Fatalf("summary map value must be numeric float64, got %T", v)
			}
			s += fv
		}
		return s
	}

	t.Run("v4 top_keys_scanned exact limit 128 matches processed summary", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		var sb strings.Builder
		sb.WriteString(`{"model":"kimi-k3.1-pro"`)
		for i := 0; i < ktdDiagMaxTopKeys-1; i++ {
			ib, _ := json.Marshal(i)
			sb.WriteString(`,"k`)
			sb.Write(ib)
			sb.WriteString(`":1`)
		}
		sb.WriteString(`}`)
		var wire v8TerminationTestWire
		stderrText := ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(sb.String()))
		})
		if wire.Terminate {
			t.Fatalf("exact 128 top keys fixture must not terminate on dedup, status=%d", wire.StatusCode)
		}
		m := ktdAssertBoundedManifestEnvelope(t, stderrText, nil)
		if m["top_keys_scanned"] != float64(ktdDiagMaxTopKeys) || m["top_keys_scan_truncated"] != false {
			t.Fatalf("exact 128 top keys count/trunc wrong: %v %v", m["top_keys_scanned"], m["top_keys_scan_truncated"])
		}
		// Summary agreement and budget isolation: every scanned key matches k400SafeKeyRe so
		// top_other_key_count is 0; top_field_bytes has its own independent retention cap of
		// ktdDiagMaxTopFieldEntries (64 < 128), so 64 retained entries and top_field_bytes_capped
		// true are expected from the 64-entry retention cap and do not indicate the 128 scan cap.
		if m["top_other_key_count"] != float64(0) {
			t.Fatalf("all 128 keys are safe short keys so top_other_key_count must be 0: %v", m["top_other_key_count"])
		}
		tfb := m["top_field_bytes"].(map[string]any)
		if len(tfb) != ktdDiagMaxTopFieldEntries || m["top_field_bytes_capped"] != true {
			t.Fatalf("top_field_bytes retention cap state wrong: len=%d capped=%v", len(tfb), m["top_field_bytes_capped"])
		}
	})

	t.Run("v4 top_keys_scanned one over 129 stops at 128 and skips lookahead", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		// The 129th (lookahead) key exceeds ktdDiagMaxTopKeyRawBytes (200 > 128). Only a
		// cap-before-increment loop stops at 128 with top_keys_scan_truncated=true while
		// leaving top_keys_scanned=128 and top_other_key_count=0 (lookahead unprocessed).
		longKey := strings.Repeat("k", 200)
		var sb strings.Builder
		sb.WriteString(`{"model":"kimi-k3.1-pro"`)
		for i := 0; i < ktdDiagMaxTopKeys-1; i++ {
			ib, _ := json.Marshal(i)
			sb.WriteString(`,"k`)
			sb.Write(ib)
			sb.WriteString(`":1`)
		}
		sb.WriteString(`,"` + longKey + `":1}`)
		var wire v8TerminationTestWire
		stderrText := ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(sb.String()))
		})
		if wire.Terminate {
			t.Fatalf("one-over 129 top keys fixture must not terminate on dedup, status=%d", wire.StatusCode)
		}
		m := ktdAssertBoundedManifestEnvelope(t, stderrText, []string{longKey})
		if m["top_keys_scanned"] != float64(ktdDiagMaxTopKeys) || m["top_keys_scan_truncated"] != true {
			t.Fatalf("one-over 129 top keys must report exact processed 128 and truncated true: %v %v", m["top_keys_scanned"], m["top_keys_scan_truncated"])
		}
		if m["top_other_key_count"] != float64(0) {
			t.Fatalf("lookahead 129th key must not be processed into top_other_key_count: %v", m["top_other_key_count"])
		}
		tfb := m["top_field_bytes"].(map[string]any)
		if len(tfb) != ktdDiagMaxTopFieldEntries || m["top_field_bytes_capped"] != true {
			t.Fatalf("top_field_bytes retention cap state wrong: len=%d capped=%v", len(tfb), m["top_field_bytes_capped"])
		}
	})

	t.Run("v4 include_scanned exact limit 256 includes last element", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		var sb strings.Builder
		sb.WriteString(`{"model":"kimi-k3.1-pro","include":[`)
		for i := 0; i < ktdDiagMaxIncludeItems-1; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`"x"`)
		}
		sb.WriteString(`,"reasoning.encrypted_content"]}`)
		var wire v8TerminationTestWire
		stderrText := ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(sb.String()))
		})
		if wire.Terminate {
			t.Fatalf("exact 256 include fixture must not terminate on dedup, status=%d", wire.StatusCode)
		}
		m := ktdAssertBoundedManifestEnvelope(t, stderrText, nil)
		if m["include_present"] != true || m["include_scanned"] != float64(ktdDiagMaxIncludeItems) || m["include_truncated"] != false {
			t.Fatalf("exact 256 include count/flags wrong: present=%v scanned=%v trunc=%v", m["include_present"], m["include_scanned"], m["include_truncated"])
		}
		if m["include_has_reasoning_encrypted_content"] != true {
			t.Fatalf("index 255 reasoning.encrypted_content is inside 256 processed items and must be seen: %v", m["include_has_reasoning_encrypted_content"])
		}
	})

	t.Run("v4 include_scanned one over 257 stops at 256 and skips lookahead element", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		// reasoning.encrypted_content sits at index 256 (257th element), one past the cap.
		// Cap-before-increment stops at include_scanned=256 with include_truncated=true and
		// never processes the lookahead, so include_has_reasoning_encrypted_content stays
		// false; seeing it true would prove the lookahead element was processed.
		var sb strings.Builder
		sb.WriteString(`{"model":"kimi-k3.1-pro","include":[`)
		for i := 0; i < ktdDiagMaxIncludeItems; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`"x"`)
		}
		sb.WriteString(`,"reasoning.encrypted_content"]}`)
		var wire v8TerminationTestWire
		stderrText := ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(sb.String()))
		})
		if wire.Terminate {
			t.Fatalf("one-over 257 include fixture must not terminate on dedup, status=%d", wire.StatusCode)
		}
		m := ktdAssertBoundedManifestEnvelope(t, stderrText, nil)
		if m["include_present"] != true || m["include_scanned"] != float64(ktdDiagMaxIncludeItems) || m["include_truncated"] != true {
			t.Fatalf("one-over 257 include must report exact processed 256 and truncated true: %v %v %v", m["include_present"], m["include_scanned"], m["include_truncated"])
		}
		if m["include_has_reasoning_encrypted_content"] != false {
			t.Fatalf("lookahead element at index 256 must not be processed into include_has_reasoning_encrypted_content: %v", m["include_has_reasoning_encrypted_content"])
		}
	})

	t.Run("v4 input_items exact limit 2048 matches item and role summaries", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		item := `{"type":"message","role":"user","content":[{"type":"input_text","text":"SENTINEL_ITEM_PART_BODY"}]}`
		var sb strings.Builder
		sb.WriteString(`{"model":"kimi-k3.1-pro","input":[`)
		for i := 0; i < ktdDiagMaxInputItems; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(item)
		}
		sb.WriteString(`]}`)
		var wire v8TerminationTestWire
		stderrText := ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(sb.String()))
		})
		if wire.Terminate {
			t.Fatalf("exact 2048 input items fixture must not terminate on dedup, status=%d", wire.StatusCode)
		}
		m := ktdAssertBoundedManifestEnvelope(t, stderrText, []string{"SENTINEL_ITEM_PART_BODY"})
		if m["input_items"] != float64(ktdDiagMaxInputItems) || m["input_items_truncated"] != false {
			t.Fatalf("exact 2048 input_items count/trunc wrong: %v %v", m["input_items"], m["input_items_truncated"])
		}
		// Budget isolation: 1 part per item gives itemPartsTotal=2048 < ktdDiagMaxTotalParts
		// (8192) and 1 < ktdDiagMaxPartsPerItem (128), so parts_truncated stays false.
		if m["parts_truncated"] != false {
			t.Fatalf("2048 single-part items are below part caps so parts_truncated must be false: %v", m["parts_truncated"])
		}
		itc := m["item_type_counts"].(map[string]any)
		rc := m["role_counts"].(map[string]any)
		if len(itc) != 1 || itc["message"] != float64(ktdDiagMaxInputItems) || sumCounts(itc) != float64(ktdDiagMaxInputItems) {
			t.Fatalf("item_type_counts must agree exactly with input_items=2048: %v", itc)
		}
		if len(rc) != 1 || rc["user"] != float64(ktdDiagMaxInputItems) || sumCounts(rc) != float64(ktdDiagMaxInputItems) {
			t.Fatalf("role_counts must agree exactly with input_items=2048: %v", rc)
		}
		if m["agent_message_pre_count"] != float64(0) || m["agent_message_pre_truncated"] != false {
			t.Fatalf("exact 2048 pre input without agent_message must have pre count 0 and pre trunc false: %v %v", m["agent_message_pre_count"], m["agent_message_pre_truncated"])
		}
	})

	t.Run("v4 input_items one over 2049 stops at 2048 and skips lookahead summaries", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		item := `{"type":"message","role":"user","content":[{"type":"input_text","text":"SENTINEL_ITEM_PART_BODY"}]}`
		lookahead := `{"type":"agent_message","role":"assistant","content":[{"type":"input_text","text":"SENTINEL_LOOKAHEAD_ITEM_TEXT_99"}]}`
		var sb strings.Builder
		sb.WriteString(`{"model":"kimi-k3.1-pro","input":[`)
		for i := 0; i < ktdDiagMaxInputItems; i++ {
			sb.WriteString(item)
			sb.WriteByte(',')
		}
		sb.WriteString(lookahead + `]}`)
		var wire v8TerminationTestWire
		stderrText := ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(sb.String()))
		})
		if wire.Terminate {
			t.Fatalf("one-over 2049 input items fixture must not terminate on dedup, status=%d", wire.StatusCode)
		}
		m := ktdAssertBoundedManifestEnvelope(t, stderrText, []string{"SENTINEL_ITEM_PART_BODY", "SENTINEL_LOOKAHEAD_ITEM_TEXT_99"})
		if m["input_items"] != float64(ktdDiagMaxInputItems) || m["input_items_truncated"] != true {
			t.Fatalf("one-over 2049 input_items must report exact processed 2048 and truncated true: %v %v", m["input_items"], m["input_items_truncated"])
		}
		// Summary agreement: lookahead (agent_message/assistant) is never processed, so
		// item_type_counts and role_counts each contain only the 2048 processed message/user
		// items and their sums equal input_items (2048). Part totals also stay 2048 < 8192.
		if m["parts_truncated"] != false {
			t.Fatalf("lookahead parts must not be scanned so parts_truncated stays false: %v", m["parts_truncated"])
		}
		itc := m["item_type_counts"].(map[string]any)
		rc := m["role_counts"].(map[string]any)
		if len(itc) != 1 || itc["message"] != float64(ktdDiagMaxInputItems) || sumCounts(itc) != m["input_items"] {
			t.Fatalf("item_type_counts sum must equal processed input_items and exclude lookahead: %v", itc)
		}
		if len(rc) != 1 || rc["user"] != float64(ktdDiagMaxInputItems) || sumCounts(rc) != m["input_items"] {
			t.Fatalf("role_counts sum must equal processed input_items and exclude lookahead: %v", rc)
		}
		// Pre-side input scan also stops at ktdDiagMaxInputItems (2048): preInSeen is an
		// internal scan counter and agent_message_pre_count counts only processed items,
		// so the agent_message lookahead at index 2048 sets agent_message_pre_truncated
		// without incrementing agent_message_pre_count.
		if m["agent_message_pre_count"] != float64(0) || m["agent_message_pre_truncated"] != true {
			t.Fatalf("pre lookahead agent_message must set pre truncated flag without pre count increment: %v %v", m["agent_message_pre_count"], m["agent_message_pre_truncated"])
		}
	})
}

func isHexString16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func TestKimiToolDedupCanonicalRulesDirect(t *testing.T) {
	c1, err := ktdCanonicalObject([]byte(`{"b":1,"a":[true,null,"s"]}`))
	if err != nil {
		t.Fatalf("canonical c1 failed: %v", err)
	}
	c2, err := ktdCanonicalObject([]byte(` { "a" : [ true , null , "s" ] , "b" : 1 } `))
	if err != nil {
		t.Fatalf("canonical c2 failed: %v", err)
	}
	if !bytes.Equal(c1, c2) || string(c1) != `{"a":[true,null,"s"],"b":1}` {
		t.Fatalf("canonical bytes mismatch: %s vs %s", string(c1), string(c2))
	}
	if !json.Valid(c1) {
		t.Fatalf("canonical output must be valid JSON: %s", string(c1))
	}

	n1, err1 := ktdCanonicalObject([]byte(`{"v":1}`))
	n2, err2 := ktdCanonicalObject([]byte(`{"v":1.0}`))
	if err1 != nil || err2 != nil || bytes.Equal(n1, n2) {
		t.Fatalf("1 and 1.0 must produce distinct canonical bytes: %s vs %s", string(n1), string(n2))
	}
	z1, _ := ktdCanonicalObject([]byte(`{"v":-0}`))
	z2, _ := ktdCanonicalObject([]byte(`{"v":0}`))
	if bytes.Equal(z1, z2) {
		t.Fatalf("-0 and 0 literal bytes must remain distinct: %s vs %s", string(z1), string(z2))
	}

	badInputs := []string{
		`{"a":{"x":1,"x":2}}`,
		`{"a":[{"y":1,"y":2}]}`,
		`{"s":"\udfff"}`,
		`{"s":"\ud800x"}`,
		`{"a":1} {"b":2}`,
		`[1,2,3]`,
	}
	for _, in := range badInputs {
		if _, err := ktdCanonicalObject([]byte(in)); err == nil {
			t.Fatalf("expected canonical rejection for input: %s", in)
		}
	}
	okSur, err := ktdCanonicalObject([]byte(`{"s":"\ud83d\ude00"}`))
	if err != nil || !json.Valid(okSur) {
		t.Fatalf("valid surrogate pair should canonicalize: %s %v", string(okSur), err)
	}
}

// ---- v2 reviewed findings 1-3 regression tests (AUTHORED UNRUN) ----

func ktdTestDedupPipelineWithPreflight(t *testing.T, body string) ([]byte, bool, *kimiTerminationResponse, ktdToolDedupStats) {
	t.Helper()
	origEvidence, _, pTerm := preflightKimiToolDeclarations([]byte(body))
	if pTerm != nil {
		return nil, false, pTerm, ktdToolDedupStats{PreflightRan: true, Ran: true, Conflict: 1}
	}
	cfg := loadedConfig()
	newBody, _ := rewriteRequestBody(cfg, []byte(body))
	out, changed, term, stats := dedupKimiToolDeclarations(newBody, origEvidence)
	stats.PreflightRan = true
	return out, changed, term, stats
}

func TestKimiToolDedupPreflightBeforeLossyBridge(t *testing.T) {
	ktdTestConfig(t, "")

	t.Run("bridged grammar vs text conflicts before bridge", func(t *testing.T) {
		one := `{"type":"custom","name":"apply_patch","description":"SENTINEL_BRIDGE_D","format":{"type":"grammar","syntax":"lark","definition":"start: /a+/"}}`
		two := `{"type":"custom","name":"apply_patch","description":"SENTINEL_BRIDGE_D","format":{"type":"text"}}`
		body := `{"model":"kimi-k3.1-pro","tools":[` + one + `,` + two + `]}`
		wire := ktdRunWire(t, ktdKimiRequest(body))
		ktdAssertConflict400(t, wire, "apply_patch", "lark", "start:")
		_, _, pTerm := preflightKimiToolDeclarations([]byte(body))
		if pTerm == nil || pTerm.StatusCode != 400 || !pTerm.Terminate || pTerm.TerminateScope != "request" {
			t.Fatalf("expected preflight Terminate 400 before bridge: %+v", pTerm)
		}
	})

	t.Run("bridged exec different grammars conflict", func(t *testing.T) {
		one := `{"type":"custom","name":"exec","description":"run","format":{"type":"grammar","syntax":"lark","definition":"SENTINEL_G1 start: /a+/"}}`
		two := `{"type":"custom","name":"exec","description":"run","format":{"type":"grammar","syntax":"lark","definition":"SENTINEL_G2 start: /b+/"}}`
		wire := ktdRunWire(t, ktdKimiRequest(`{"model":"kimi-k3.1-pro","tools":[`+one+`,`+two+`]}`))
		ktdAssertConflict400(t, wire, "exec", "SENTINEL_G1", "SENTINEL_G2")
	})

	t.Run("bridged strict difference conflicts", func(t *testing.T) {
		one := `{"type":"custom","name":"apply_patch","description":"d","strict":true}`
		two := `{"type":"custom","name":"apply_patch","description":"d","strict":false}`
		wire := ktdRunWire(t, ktdKimiRequest(`{"model":"kimi-k3.1-pro","tools":[`+one+`,`+two+`]}`))
		ktdAssertConflict400(t, wire, "apply_patch")
	})

	t.Run("bridged unknown key difference conflicts", func(t *testing.T) {
		one := `{"type":"custom","name":"exec","description":"d","SENTINEL_UNKNOWN_FIELD":{"k":1}}`
		two := `{"type":"custom","name":"exec","description":"d"}`
		wire := ktdRunWire(t, ktdKimiRequest(`{"model":"kimi-k3.1-pro","tools":[`+one+`,`+two+`]}`))
		ktdAssertConflict400(t, wire, "exec", "SENTINEL_UNKNOWN_FIELD")
	})

	t.Run("custom vs function equal to bridge output still conflicts", func(t *testing.T) {
		fnBridgeBytes, err := json.Marshal(customToolAsFunction("apply_patch", "patch desc"))
		if err != nil {
			t.Fatalf("marshal bridge schema: %v", err)
		}
		customOrig := `{"type":"custom","name":"apply_patch","description":"patch desc"}`
		body := `{"model":"kimi-k3.1-pro","tools":[` + customOrig + `,` + string(fnBridgeBytes) + `]}`
		refBody, rewrote := rewriteRequestBody(loadedConfig(), []byte(body))
		if !rewrote || len(gjson.GetBytes(refBody, "tools").Array()) != 2 || gjson.GetBytes(refBody, "tools.0").Raw != gjson.GetBytes(refBody, "tools.1").Raw {
			t.Fatalf("fixture premise broken: bridge should make the two objects equal raw, got %s", string(refBody))
		}
		wire := ktdRunWire(t, ktdKimiRequest(body))
		ktdAssertConflict400(t, wire, "apply_patch")
	})

	t.Run("original duplicate key erased by bridge conflicts", func(t *testing.T) {
		one := `{"type":"custom","name":"apply_patch","description":"SENTINEL_DK_ERASE","description":"SENTINEL_DK_ERASE"}`
		two := `{"type":"custom","name":"apply_patch","description":"SENTINEL_DK_ERASE"}`
		body := `{"model":"kimi-k3.1-pro","tools":[` + one + `,` + two + `]}`
		if !json.Valid([]byte(body)) {
			t.Fatal("duplicate-key JSON fixture should pass json.Valid")
		}
		refBody, _ := rewriteRequestBody(loadedConfig(), []byte(body))
		if gjson.GetBytes(refBody, "tools.0").Raw != gjson.GetBytes(refBody, "tools.1").Raw {
			t.Fatalf("fixture premise broken: bridge should erase duplicate key: %s", string(refBody))
		}
		wire := ktdRunWire(t, ktdKimiRequest(body))
		ktdAssertConflict400(t, wire, "apply_patch", "SENTINEL_DK_ERASE")
	})

	t.Run("original invalid strict and parameters values rejected before bridge", func(t *testing.T) {
		singleBadStrict := `{"model":"kimi-k3.1-pro","tools":[{"type":"custom","name":"apply_patch","description":"d","strict":"SENTINEL_BAD_STRICT"}]}`
		wire := ktdRunWire(t, ktdKimiRequest(singleBadStrict))
		ktdAssertConflict400(t, wire, "apply_patch", "SENTINEL_BAD_STRICT")

		badParams := `{"model":"kimi-k3.1-pro","tools":[{"type":"custom","name":"exec","description":"d","parameters":[]},{"type":"custom","name":"exec","description":"d","strict":false,"parameters":{"type":"object"}}]}`
		wire2 := ktdRunWire(t, ktdKimiRequest(badParams))
		ktdAssertConflict400(t, wire2, "exec")
	})

	t.Run("original lone surrogates conflated by bridge rejected", func(t *testing.T) {
		one := `{"type":"custom","name":"exec","description":"\ud800"}`
		two := `{"type":"custom","name":"exec","description":"\udc00"}`
		body := `{"model":"kimi-k3.1-pro","tools":[` + one + `,` + two + `]}`
		wire := ktdRunWire(t, ktdKimiRequest(body))
		ktdAssertConflict400(t, wire, "exec")
	})

	t.Run("equivalent bridged originals merge after bridge with raw post survivor", func(t *testing.T) {
		e1 := `{"type":"custom","name":"exec","description":"eq shell","format":{"type":"grammar","syntax":"lark","definition":"start: /x+/"}}`
		e2 := `{"format":{"definition":"start: /x+/","syntax":"lark","type":"grammar"},"description":"eq shell","name":"exec","type":"custom"}`
		body := `{"model":"kimi-k3.1-pro","tools":[` + e1 + `,` + e2 + `]}`
		out, changed, term, stats := ktdTestDedupPipelineWithPreflight(t, body)
		if term != nil || !changed || stats.Dropped != 1 || stats.Kept != 1 {
			t.Fatalf("equivalent bridged originals must merge in Stage 2: changed=%v stats=%+v term=%v", changed, stats, term)
		}
		refBody, _ := rewriteRequestBody(loadedConfig(), []byte(body))
		refTools := gjson.GetBytes(refBody, "tools").Array()
		outTools := gjson.GetBytes(out, "tools").Array()
		if len(outTools) != 1 || outTools[0].Raw != refTools[0].Raw {
			t.Fatalf("first post-rewrite survivor raw not preserved: got %s want %s", string(out), refTools[0].Raw)
		}
		wire := ktdRunWire(t, ktdKimiRequest(body))
		if wire.Terminate || len(wire.Body) == 0 || len(gjson.GetBytes(wire.Body, "tools").Array()) != 1 || !isBridgedFunctionSchema(gjson.GetBytes(wire.Body, "tools.0")) {
			t.Fatalf("wire bridged dedup failed: %s", string(wire.Body))
		}
		if _, ok := customToolNames(loadedConfig(), wire.Body)["exec"]; !ok {
			t.Fatalf("customToolNames lost bridged exec after dedup")
		}
	})

	t.Run("no partial output and immutable original evidence gates Stage 2", func(t *testing.T) {
		dupA := `{"type":"function","name":"pre_ok_dup","description":"ok","parameters":{"type":"object"}}`
		c1 := `{"type":"function","name":"pre_conf_t","description":"one"}`
		c2 := `{"type":"function","name":"pre_conf_t","description":"two"}`
		body := `{"model":"kimi-k3.1-pro","tools":[` + dupA + `,` + dupA + `,` + c1 + `,` + c2 + `]}`
		wire := ktdRunWire(t, ktdKimiRequest(body))
		ktdAssertConflict400(t, wire, "pre_ok_dup", "pre_conf_t")

		origBody := `{"model":"kimi-k3.1-pro","tools":[` + dupA + `,` + dupA + `]}`
		origEvidence, pStats, pTerm := preflightKimiToolDeclarations([]byte(origBody))
		if pTerm != nil || origEvidence == nil || pStats.PreflightLeaves != 2 || pStats.PreflightUniqueKeys != 1 || pStats.PreflightExactDuplicates != 1 {
			t.Fatalf("preflight evidence wrong: leaves=%+v term=%v", pStats, pTerm)
		}
		bridgeBody, _ := rewriteRequestBody(loadedConfig(), []byte(origBody))
		out, changed, term, dStats := dedupKimiToolDeclarations(bridgeBody, origEvidence)
		if term != nil || !changed || dStats.Dropped != 1 || len(gjson.GetBytes(out, "tools").Array()) != 1 {
			t.Fatalf("Stage 2 with matching evidence failed: changed=%v stats=%+v", changed, dStats)
		}
		out2, changed2, term2, _ := dedupKimiToolDeclarations(bridgeBody, map[string][]byte{})
		if term2 == nil || term2.StatusCode != 400 || changed2 || string(out2) != string(bridgeBody) {
			t.Fatalf("Stage 2 must refuse dedup for identities absent from original evidence and return no partial output: changed=%v term=%v", changed2, term2)
		}
	})
}

func TestKimiToolDedupHostEmittedNameCollisionKeys(t *testing.T) {
	ktdTestConfig(t, "")

	t.Run("namespace ns child x vs child ns__x share emitted ns__x", func(t *testing.T) {
		body := `{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"ns","tools":[{"type":"function","name":"x","description":"d"},{"type":"function","name":"ns__x","description":"d"}]}]}`
		wire := ktdRunWire(t, ktdKimiRequest(body))
		ktdAssertConflict400(t, wire, "ns__x")
	})

	t.Run("root ns__x vs namespace ns child x collide on host emitted name", func(t *testing.T) {
		body := `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"ns__x","description":"d"},{"type":"namespace","name":"ns","tools":[{"type":"function","name":"x","description":"d"}]}]}`
		wire := ktdRunWire(t, ktdKimiRequest(body))
		ktdAssertConflict400(t, wire, "ns__x")
	})

	t.Run("direct leaf ignores root namespace field for collision key", func(t *testing.T) {
		conflictBody := `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"plain_direct","namespace":"wrapA","description":"d"},{"type":"function","name":"plain_direct","namespace":"wrapB","description":"d"}]}`
		wire := ktdRunWire(t, ktdKimiRequest(conflictBody))
		ktdAssertConflict400(t, wire, "plain_direct", "wrapA")

		distinctEmitted := `{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"x","namespace":"ns","description":"d"},{"type":"namespace","name":"ns","tools":[{"type":"function","name":"x","description":"d"}]}]}`
		out, changed, term, stats := ktdTestDedupPipelineWithPreflight(t, distinctEmitted)
		if term != nil || changed || stats.Dropped != 0 || string(out) != distinctEmitted {
			t.Fatalf("direct x and namespace child ns__x must have distinct emitted names: changed=%v stats=%+v", changed, stats)
		}
	})

	t.Run("identical mcp__same across wrappers dedups leaf keeping wrappers", func(t *testing.T) {
		leaf := `{"type":"function","name":"mcp__same","description":"m","parameters":{"type":"object"}}`
		body := `{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"nsA","tools":[` + leaf + `]},{"type":"namespace","name":"nsB","tools":[` + leaf + `]}]}`
		out, changed, term, stats := ktdTestDedupPipelineWithPreflight(t, body)
		if term != nil || !changed || stats.Dropped != 1 || stats.Kept != 1 {
			t.Fatalf("mcp__same equal originals across wrappers must dedup leaf: changed=%v stats=%+v term=%v", changed, stats, term)
		}
		wrappers := gjson.GetBytes(out, "tools").Array()
		if len(wrappers) != 2 || wrappers[0].Get("name").String() != "nsA" || wrappers[1].Get("name").String() != "nsB" {
			t.Fatalf("namespace wrappers must both survive: %s", string(out))
		}
		if len(wrappers[0].Get("tools").Array()) != 1 || len(wrappers[1].Get("tools").Array()) != 0 {
			t.Fatalf("wrapper child array dedup counts wrong: %s", string(out))
		}

		unequal := `{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"nsA","tools":[{"type":"function","name":"mcp__same","description":"one"}]},{"type":"namespace","name":"nsB","tools":[{"type":"function","name":"mcp__same","description":"two"}]}]}`
		wire := ktdRunWire(t, ktdKimiRequest(unequal))
		ktdAssertConflict400(t, wire, "mcp__same")
	})

	t.Run("trailing double underscore namespace variants", func(t *testing.T) {
		if ktdQualifyNamespaceToolName("ns__", "x") != "ns__x" || ktdQualifyNamespaceToolName("ns", "ns__x") != "ns__x" {
			t.Fatal("host qualification port mismatch on trailing __ namespace")
		}
		body := `{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"ns__","tools":[{"type":"function","name":"x","description":"d"}]},{"type":"namespace","name":"ns","tools":[{"type":"function","name":"ns__x","description":"d"}]}]}`
		wire := ktdRunWire(t, ktdKimiRequest(body))
		ktdAssertConflict400(t, wire, "ns__x")

		eqBody := `{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"ns__","tools":[{"type":"function","name":"x","description":"d"}]},{"type":"namespace","name":"ns__","tools":[{"type":"function","name":"x","description":"d"}]}]}`
		out, changed, term, stats := ktdTestDedupPipelineWithPreflight(t, eqBody)
		if term != nil || !changed || stats.Dropped != 1 || len(gjson.GetBytes(out, "tools").Array()) != 2 {
			t.Fatalf("equal originals in trailing __ wrappers must dedup leaf only: changed=%v stats=%+v term=%v", changed, stats, term)
		}
	})

	t.Run("same local name distinct emitted names never merge", func(t *testing.T) {
		leaf := `{"type":"function","name":"x","description":"d"}`
		body := `{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"nsA","tools":[` + leaf + `]},{"type":"namespace","name":"nsB","tools":[` + leaf + `]}]}`
		out, changed, term, stats := ktdTestDedupPipelineWithPreflight(t, body)
		if term != nil || changed || stats.Dropped != 0 || stats.Kept != 2 || string(out) != body {
			t.Fatalf("distinct emitted names nsA__x vs nsB__x must stay separate: changed=%v stats=%+v", changed, stats)
		}
	})

	t.Run("nested namespace wrapper rejected rather than invented normalization", func(t *testing.T) {
		body := `{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"ns_outer","tools":[{"type":"namespace","name":"ns_inner","tools":[{"type":"function","name":"leaf"}]}]}]}`
		wire := ktdRunWire(t, ktdKimiRequest(body))
		ktdAssertConflict400(t, wire, "ns_outer", "ns_inner")

		inBody := `{"model":"kimi-k3.1-pro","input":[{"type":"namespace","name":"in_outer","children":[{"type":"namespace","name":"in_inner","tools":[]}]}]}`
		wire2 := ktdRunWire(t, ktdKimiRequest(inBody))
		ktdAssertConflict400(t, wire2, "in_outer", "in_inner")
	})

	t.Run("wrapper with both tools and children follows host tools selection", func(t *testing.T) {
		leaf := `{"type":"function","name":"sel_leaf","description":"d"}`
		other := `{"type":"function","name":"other_child_keep","description":"k"}`
		body := `{"model":"kimi-k3.1-pro","tools":[{"type":"namespace","name":"ns_sel","tools":[` + leaf + `,` + leaf + `],"children":[` + other + `]}]}`
		out, changed, term, stats := ktdTestDedupPipelineWithPreflight(t, body)
		if term != nil || !changed || stats.Dropped != 1 {
			t.Fatalf("tools-first wrapper selection dedup failed: changed=%v stats=%+v term=%v", changed, stats, term)
		}
		if len(gjson.GetBytes(out, "tools.0.tools").Array()) != 1 || gjson.GetBytes(out, "tools.0.children").Raw != gjson.GetBytes([]byte(body), "tools.0.children").Raw {
			t.Fatalf("children array must stay untouched when tools array selected: %s", string(out))
		}
	})

	// Survivor-order fixtures use key-order and whitespace-distinct but canonically
	// equal originals. For a namespace "ns" child named "ns__x", host
	// QualifyResponsesNamespaceToolName returns "ns__x" unchanged, so the child's
	// full JSON object has "name":"ns__x" and shares BOTH emitted name ns__x and
	// canonical original bytes with a direct leaf named "ns__x".
	mkCanonPair := func(t *testing.T, name, desc string) (string, string) {
		t.Helper()
		rawSpaced := "{ \"type\" : \"function\" , \"description\" : \"" + desc + "\" , \"name\" : \"" + name + "\" , \"parameters\" : { \"type\" : \"object\" } }"
		rawCompact := `{"name":"` + name + `","parameters":{"type":"object"},"description":"` + desc + `","type":"function"}`
		c1, err1 := ktdCanonicalObject([]byte(rawSpaced))
		c2, err2 := ktdCanonicalObject([]byte(rawCompact))
		if err1 != nil || err2 != nil || !bytes.Equal(c1, c2) || rawSpaced == rawCompact {
			t.Fatalf("fixture pair must be distinct raw bytes but canonically equal: err=%v/%v", err1, err2)
		}
		return rawSpaced, rawCompact
	}
	runOrder := func(t *testing.T, body string) ([]byte, v8TerminationTestWire, ktdToolDedupStats) {
		t.Helper()
		out, changed, term, stats := ktdTestDedupPipelineWithPreflight(t, body)
		if term != nil || !changed {
			t.Fatalf("expected changed dedup rewrite, got term=%v changed=%v", term != nil, changed)
		}
		wire := ktdRunWire(t, ktdKimiRequest(body))
		if wire.Terminate || len(wire.Body) == 0 {
			t.Fatalf("expected non-terminated wire rewrite, got term=%v status=%d", wire.Terminate, wire.StatusCode)
		}
		return out, wire, stats
	}

	t.Run("A direct beats namespace child even when direct occurs later physically", func(t *testing.T) {
		ktdTestConfig(t, "")
		rawDirect, rawChild := mkCanonPair(t, "ns__x", "d1")
		wrapper := `{"tools":[` + rawChild + `],"description":"wrap-desc","name":"ns","type":"namespace"}`
		// Child physically at tools.0.tools.0 (encounter order before direct), direct at tools.1.
		body := `{"model":"kimi-k3.1-pro","tools":[` + wrapper + `,` + rawDirect + `]}`
		out, wire, stats := runOrder(t, body)
		if stats.Kept != 1 || stats.Dropped != 1 {
			t.Fatalf("kept/dropped stats wrong: %+v", stats)
		}
		for _, b := range [][]byte{out, wire.Body} {
			if len(gjson.GetBytes(b, "tools").Array()) != 2 {
				t.Fatalf("namespace wrapper and direct leaf must both remain in root tools: %s", string(b))
			}
			if gjson.GetBytes(b, "tools.0.type").String() != "namespace" ||
				gjson.GetBytes(b, "tools.0.name").String() != "ns" ||
				gjson.GetBytes(b, "tools.0.description").Raw != `"wrap-desc"` ||
				len(gjson.GetBytes(b, "tools.0.tools").Array()) != 0 {
				t.Fatalf("namespace wrapper must be preserved with only equivalent leaf removed: %s", gjson.GetBytes(b, "tools.0").Raw)
			}
			if got := gjson.GetBytes(b, "tools.1").Raw; got != rawDirect {
				t.Fatalf("later direct declaration must survive byte-exact, got %q want %q", got, rawDirect)
			}
		}
	})

	t.Run("A direct before namespace child when direct physically first", func(t *testing.T) {
		ktdTestConfig(t, "")
		rawDirect, rawChild := mkCanonPair(t, "ns__x", "d1")
		wrapper := `{"type":"namespace","name":"ns","tools":[` + rawChild + `]}`
		body := `{"model":"kimi-k3.1-pro","tools":[` + rawDirect + `,` + wrapper + `]}`
		out, wire, stats := runOrder(t, body)
		if stats.Kept != 1 || stats.Dropped != 1 {
			t.Fatalf("kept/dropped stats wrong: %+v", stats)
		}
		for _, b := range [][]byte{out, wire.Body} {
			if got := gjson.GetBytes(b, "tools.0").Raw; got != rawDirect {
				t.Fatalf("physically first direct declaration must survive byte-exact, got %q want %q", got, rawDirect)
			}
			if len(gjson.GetBytes(b, "tools.1.tools").Array()) != 0 || gjson.GetBytes(b, "tools.1.name").String() != "ns" {
				t.Fatalf("trailing wrapper must survive with empty tools: %s", gjson.GetBytes(b, "tools.1").Raw)
			}
		}
	})

	t.Run("A input additional_tools precede root additional_tools regardless of JSON key order", func(t *testing.T) {
		ktdTestConfig(t, "")
		rawIn, rawRoot := mkCanonPair(t, "prioAddTool", "dAdd")
		// Root additional_tools JSON key textually BEFORE input so only host source order explains winner.
		body := `{"additional_tools":[` + rawRoot + `],"model":"kimi-k3.1-pro","input":[{"type":"additional_tools","tools":[` + rawIn + `]}]}`
		out, wire, stats := runOrder(t, body)
		if stats.Kept != 1 || stats.Dropped != 1 {
			t.Fatalf("kept/dropped stats wrong: %+v", stats)
		}
		for _, b := range [][]byte{out, wire.Body} {
			if got := gjson.GetBytes(b, "input.0.tools.0").Raw; got != rawIn {
				t.Fatalf("input additional_tools leaf must win over root additional_tools byte-exact, got %q want %q", got, rawIn)
			}
			if !gjson.GetBytes(b, "additional_tools").Exists() || len(gjson.GetBytes(b, "additional_tools").Array()) != 0 {
				t.Fatalf("root additional_tools must be emptied of equivalent duplicate: %s", gjson.GetBytes(b, "additional_tools").Raw)
			}
		}

		// Two input additional_tools: first in input order wins over later one.
		rawIn1, rawIn2 := mkCanonPair(t, "prioAddTool2", "dAdd2")
		body2 := `{"model":"kimi-k3.1-pro","input":[{"type":"additional_tools","tools":[` + rawIn1 + `]},{"type":"additional_tools","tools":[` + rawIn2 + `]}]}`
		out2, wire2, stats2 := runOrder(t, body2)
		if stats2.Kept != 1 || stats2.Dropped != 1 {
			t.Fatalf("kept/dropped stats wrong on two input additional_tools: %+v", stats2)
		}
		for _, b := range [][]byte{out2, wire2.Body} {
			if gjson.GetBytes(b, "input.0.tools.0").Raw != rawIn1 ||
				len(gjson.GetBytes(b, "input.1.tools").Array()) != 0 ||
				gjson.GetBytes(b, "input.1.type").String() != "additional_tools" {
				t.Fatalf("input additional_tools must follow input order and preserve items: %s", string(b))
			}
		}
	})

	t.Run("A mixed source priorities never interleave tool_search_output with additional_tools", func(t *testing.T) {
		ktdTestConfig(t, "")
		rawP0, rawP1 := mkCanonPair(t, "mixSrcTool", "dMix")
		_, rawInAddP1 := mkCanonPair(t, "mixSrcTool", "dMix")
		_, rawP2b := mkCanonPair(t, "mixSrcTool", "dMix")
		// JSON key order and input array order put lower-priority sources first:
		// tool_search_output (input.0, p2) appears before additional_tools (input.1, p1),
		// and root additional_tools appears textually before root tools (p0).
		body := `{"additional_tools":[` + rawP1 + `],"input":[` +
			`{"type":"tool_search_output","execution":"client","call_id":"ts_keep_me","tools":[` + rawP2b + `]},` +
			`{"type":"additional_tools","tools":[` + rawInAddP1 + `]}],"model":"kimi-k3.1-pro","tools":[` + rawP0 + `]}`
		out, wire, stats := runOrder(t, body)
		if stats.Kept != 1 || stats.Dropped != 3 {
			t.Fatalf("expected 1 kept 3 dropped across 4 leaves in 3 sources, got %+v", stats)
		}
		for _, b := range [][]byte{out, wire.Body} {
			if gjson.GetBytes(b, "tools.0").Raw != rawP0 {
				t.Fatalf("priority 0 root tools leaf must survive byte-exact: %s", string(b))
			}
			if len(gjson.GetBytes(b, "additional_tools").Array()) != 0 || len(gjson.GetBytes(b, "input.1.tools").Array()) != 0 {
				t.Fatalf("priority 1 additional_tools duplicates must be dropped: %s", string(b))
			}
			if len(gjson.GetBytes(b, "input.0.tools").Array()) != 0 ||
				gjson.GetBytes(b, "input.0.type").String() != "tool_search_output" ||
				gjson.GetBytes(b, "input.0.call_id").Raw != `"ts_keep_me"` {
				t.Fatalf("tool_search_output item/call_id preserved with only duplicate leaf removed: %s", gjson.GetBytes(b, "input.0").Raw)
			}
		}

		// No root tools: input.1 additional_tools (p1) beats input.0 tool_search_output (p2)
		// even though tool_search_output appears first in input order.
		bodyTS := `{"model":"kimi-k3.1-pro","input":[` +
			`{"type":"tool_search_output","execution":"client","call_id":"ts_second","tools":[` + rawP2b + `]},` +
			`{"type":"additional_tools","tools":[` + rawP1 + `]}]}`
		outTS, _, statsTS := runOrder(t, bodyTS)
		if statsTS.Kept != 1 || statsTS.Dropped != 1 {
			t.Fatalf("TS priority stats wrong: %+v", statsTS)
		}
		if len(gjson.GetBytes(outTS, "input.0.tools").Array()) != 0 || gjson.GetBytes(outTS, "input.1.tools.0").Raw != rawInAddP1 {
			t.Fatalf("declared additional_tools p1 must beat earlier tool_search_output p2 without interleaving: %s", string(outTS))
		}
	})

	t.Run("A source priority outranks direct flag across priorities", func(t *testing.T) {
		ktdTestConfig(t, "")
		rawDirect, rawChild := mkCanonPair(t, "ns__prio", "dPrio")
		// Namespace child in root tools (priority 0, direct=false) vs direct leaf in root additional_tools (priority 1, direct=true).
		body := `{"model":"kimi-k3.1-pro","additional_tools":[` + rawDirect + `],"tools":[{"type":"namespace","name":"ns","tools":[` + rawChild + `]}]}`
		out, wire, stats := runOrder(t, body)
		if stats.Kept != 1 || stats.Dropped != 1 {
			t.Fatalf("priority stats wrong: %+v", stats)
		}
		for _, b := range [][]byte{out, wire.Body} {
			if gjson.GetBytes(b, "tools.0.tools.0").Raw != rawChild || len(gjson.GetBytes(b, "additional_tools").Array()) != 0 {
				t.Fatalf("priority 0 namespace child must beat priority 1 direct leaf per SourcePriority-first rule: %s", string(b))
			}
		}
	})

	t.Run("A unequal canonical originals reject across source priorities", func(t *testing.T) {
		ktdTestConfig(t, "")
		crossCases := []string{
			`{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"crossP","description":"prio_desc_AAA"}],"input":[{"type":"tool_search_output","execution":"client","tools":[{"type":"function","name":"crossP","description":"prio_desc_BBB"}]}]}`,
			`{"model":"kimi-k3.1-pro","additional_tools":[{"type":"function","name":"crossP","description":"prio_desc_AAA"}],"input":[{"type":"tool_search_output","execution":"client","tools":[{"type":"function","name":"crossP","description":"prio_desc_BBB"}]}]}`,
			`{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"crossP","description":"prio_desc_AAA"}],"additional_tools":[{"type":"function","name":"crossP","description":"prio_desc_BBB"}]}`,
		}
		for _, cb := range crossCases {
			wire := ktdRunWire(t, ktdKimiRequest(cb))
			ktdAssertConflict400(t, wire, "crossP", "prio_desc_AAA", "prio_desc_BBB")
		}
	})

	t.Run("A standalone input namespace is plugin-only superset ranked below host sources", func(t *testing.T) {
		// Host responsesToolSourcesFromGetter (responses_tools.go:86-126) collects
		// ONLY root tools (p0), additional_tools (p1), and client tool_search_output
		// (p2). It does NOT collect bare input items of type "namespace" as a source.
		// This plugin still validates and dedups bare input namespaces as a
		// plugin-only superset at priority 3 (below all host sources); we assert
		// only plugin behavior here and never claim host collects them.
		ktdTestConfig(t, "")
		rawDirect, rawChild := mkCanonPair(t, "supNs__supTool", "dSup")
		body := `{"model":"kimi-k3.1-pro","input":[{"type":"namespace","name":"supNs","tools":[` + rawChild + `]}],"tools":[` + rawDirect + `]}`
		out, wire, stats := runOrder(t, body)
		if stats.Kept != 1 || stats.Dropped != 1 {
			t.Fatalf("superset priority stats wrong: %+v", stats)
		}
		for _, b := range [][]byte{out, wire.Body} {
			if gjson.GetBytes(b, "tools.0").Raw != rawDirect ||
				gjson.GetBytes(b, "input.0.name").String() != "supNs" ||
				gjson.GetBytes(b, "input.0.type").String() != "namespace" ||
				len(gjson.GetBytes(b, "input.0.tools").Array()) != 0 {
				t.Fatalf("host p0 direct must beat plugin-only p3 input namespace leaf while wrapper survives: %s", string(b))
			}
		}

		// Two bare input namespaces with equal emitted name (child "supNs2__k" in ns "supNs2"
		// and child "mcp__sameSup" via mcp__ prefix) dedup leaf-only within priority 3.
		leafSup := `{"type":"function","name":"mcp__sameSup","description":"sup","parameters":{"type":"object"}}`
		supTwo := `{"model":"kimi-k3.1-pro","input":[{"type":"namespace","name":"supA","tools":[` + leafSup + `]},{"type":"namespace","name":"supB","tools":[` + leafSup + `]}]}`
		outSup, changedSup, termSup, statsSup := ktdTestDedupPipelineWithPreflight(t, supTwo)
		if termSup != nil || !changedSup || statsSup.Kept != 1 || statsSup.Dropped != 1 ||
			len(gjson.GetBytes(outSup, "input").Array()) != 2 ||
			len(gjson.GetBytes(outSup, "input.0.tools").Array()) != 1 ||
			len(gjson.GetBytes(outSup, "input.1.tools").Array()) != 0 {
			t.Fatalf("two plugin-superset input namespaces must dedup leaf-only keeping wrappers: out=%s stats=%+v", string(outSup), statsSup)
		}

		// Unequal bare input namespace leaves also reject with 400 (validated, never silently dropped).
		uneqSup := `{"model":"kimi-k3.1-pro","input":[{"type":"namespace","name":"supA","tools":[{"type":"function","name":"mcp__sameSup","description":"supA_desc"}]},{"type":"namespace","name":"supB","tools":[{"type":"function","name":"mcp__sameSup","description":"supB_desc"}]}]}`
		wireSup := ktdRunWire(t, ktdKimiRequest(uneqSup))
		ktdAssertConflict400(t, wireSup, "mcp__sameSup", "supA_desc", "supB_desc")
	})
}

func TestKimiToolDedupContainerAndWrapperValidation(t *testing.T) {
	ktdTestConfig(t, "kimi400_manifest: true\n")

	expectConflictNoLeak := func(t *testing.T, body string, leaks ...string) {
		t.Helper()
		if !json.Valid([]byte(body)) {
			t.Fatalf("fixture must be syntactically valid JSON: %s", body)
		}
		stderrText := ktdCaptureStderr(t, func() {
			wire := ktdRunWire(t, ktdKimiRequest(body))
			ktdAssertConflict400(t, wire, leaks...)
		})
		for _, s := range leaks {
			if s != "" && strings.Contains(stderrText, s) {
				t.Fatalf("manifest stderr leaked forbidden value %q: %s", s, stderrText)
			}
		}
		if strings.Contains(stderrText, "[cpa-apply-patch] kimi400_manifest ") {
			m := ktdParseSingleManifest(t, stderrText)
			td := m["tool_dedup"].(map[string]any)
			if td["conflict"] != float64(1) || td["changed"] != false || td["dropped"] != float64(0) {
				t.Fatalf("conflict manifest counts wrong: %v", td)
			}
		}
	}

	modelPrefix := `{"model":"kimi-k3.1-pro","tools":[`
	cases := []struct {
		name  string
		body  string
		leaks []string
	}{
		{"wrapper missing name", modelPrefix + `{"type":"namespace","tools":[]}]}`, nil},
		{"wrapper name wrong type", modelPrefix + `{"type":"namespace","name":123,"tools":[]}]}`, nil},
		{"wrapper name blank", modelPrefix + `{"type":"namespace","name":"   ","tools":[]}]}`, nil},
		{"wrapper tools object not array", modelPrefix + `{"type":"namespace","name":"SENTINEL_W1","tools":{},"children":[{"type":"function","name":"a"}]}]}`, []string{"SENTINEL_W1"}},
		{"wrapper children string not array", modelPrefix + `{"type":"namespace","name":"SENTINEL_W2","tools":[{"type":"function","name":"a"}],"children":"bad"}]}`, []string{"SENTINEL_W2"}},
		{"leaf name wrong type", modelPrefix + `{"type":"function","name":123}]}`, nil},
		{"leaf type wrong type", modelPrefix + `{"type":123,"name":"a"}]}`, nil},
		{"leaf function wrong type", modelPrefix + `{"type":"function","name":"a","function":"SENTINEL_FN_BAD"}]}`, []string{"SENTINEL_FN_BAD"}},
		{"leaf function.name wrong type", modelPrefix + `{"type":"function","name":"a","function":{"name":9}}]}`, nil},
		{"direct namespace field wrong type", modelPrefix + `{"type":"function","name":"a","namespace":5}]}`, nil},
		{"duplicate wrapper name key", modelPrefix + `{"type":"namespace","name":"SENTINEL_W_DUP","name":"SENTINEL_W_DUP","description":"SENTINEL_WRAP_DESC","tools":[]}]}`, []string{"SENTINEL_W_DUP", "SENTINEL_WRAP_DESC"}},
		{"duplicate wrapper tools key", modelPrefix + `{"type":"namespace","name":"ns_dk","tools":[],"tools":[]}]}`, []string{"ns_dk"}},
		{"duplicate input additional_tools container key", `{"model":"kimi-k3.1-pro","input":[{"type":"additional_tools","tools":[],"tools":[]}]}`, nil},
		{"root duplicate tools container key", `{"model":"kimi-k3.1-pro","tools":[],"tools":[]}`, nil},
		{"nested array inside tools", modelPrefix + `[{"type":"function","name":"SENTINEL_NESTED_ARR"}]]}`, []string{"SENTINEL_NESTED_ARR"}},
		{"nested array inside wrapper tools", modelPrefix + `{"type":"namespace","name":"ns_narr","tools":[[{"type":"function","name":"a"}]]}]}`, nil},
		{"root tools object not array", `{"model":"kimi-k3.1-pro","tools":{"type":"function"}}`, nil},
		{"root additional_tools string not array", `{"model":"kimi-k3.1-pro","additional_tools":"SENTINEL_ADDT"}`, []string{"SENTINEL_ADDT"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectConflictNoLeak(t, tc.body, tc.leaks...)
		})
	}

	t.Run("non leaf tool types manifest on envelope Body equals newBody", func(t *testing.T) {
		// Outer test config at TestKimiToolDedupContainerAndWrapperValidation sets
		// kimi400_manifest: true, so unchanged no-op intentionally returns newBody.
		ktdTestConfig(t, "kimi400_manifest: true\n")
		body := `{"model":"kimi-k3.1-pro","tools":[{"type":"web_search"},{"type":"web_search"}]}`
		var wire v8TerminationTestWire
		_ = ktdCaptureStderr(t, func() {
			wire = ktdRunWire(t, ktdKimiRequest(body))
		})
		if wire.Terminate {
			t.Fatalf("non-leaf web_search tools must never terminate: status=%d", wire.StatusCode)
		}
		if len(wire.Body) == 0 || string(wire.Body) != body {
			t.Fatalf("manifest on no-op envelope Body must equal newBody byte-for-byte: %s", string(wire.Body))
		}
		if ktdEffectiveRequestBody(wire.Body, body) != body || len(gjson.GetBytes(wire.Body, "tools").Array()) != 2 {
			t.Fatalf("non-leaf web_search effective request must keep both tools: %s", string(wire.Body))
		}
	})
	t.Run("non leaf tool types manifest off envelope empty and effective identical", func(t *testing.T) {
		ktdTestConfig(t, "")
		body := `{"model":"kimi-k3.1-pro","tools":[{"type":"web_search"},{"type":"web_search"}]}`
		wire := ktdRunWire(t, ktdKimiRequest(body))
		if wire.Terminate || len(wire.Body) != 0 {
			t.Fatalf("manifest off non-leaf no-op must have Terminate=false and empty Body, got term=%v body=%s", wire.Terminate, string(wire.Body))
		}
		eff := ktdEffectiveRequestBody(wire.Body, body)
		if eff != body || len(gjson.GetBytes([]byte(eff), "tools").Array()) != 2 {
			t.Fatalf("manifest off effective request body must equal original with 2 web_search tools: %s", eff)
		}
	})
}

func TestKimiToolDedupSharedBudgetBoundaries(t *testing.T) {
	t.Run("exact canonical depth boundary passes at 64 fails at 65", func(t *testing.T) {
		ktdTestConfig(t, "kimi400_manifest: true\n")
		toolAtArrays := func(n int) string {
			return `{"type":"function","name":"depth_edge_t","description":"d","deep":` + strings.Repeat("[", n) + `0` + strings.Repeat("]", n) + `}`
		}
		t63 := toolAtArrays(63)
		t64 := toolAtArrays(64)
		if _, err := ktdCanonicalObject([]byte(t63)); err != nil {
			t.Fatalf("scalar at depth 64 (63 arrays) must pass canonical depth budget: %v", err)
		}
		if _, err := ktdCanonicalObject([]byte(t64)); err == nil {
			t.Fatal("scalar at depth 65 (64 arrays) must fail canonical depth budget")
		}
		bodyOK := `{"model":"kimi-k3.1-pro","tools":[` + t63 + `,` + t63 + `]}`
		wireOK := ktdRunWire(t, ktdKimiRequest(bodyOK))
		if wireOK.Terminate || len(wireOK.Body) == 0 || len(gjson.GetBytes(wireOK.Body, "tools").Array()) != 1 {
			t.Fatalf("depth boundary OK pair must dedup cleanly: Terminate=%v body=%s", wireOK.Terminate, string(wireOK.Body))
		}
		bodyBad := `{"model":"kimi-k3.1-pro","tools":[` + t64 + `,` + t64 + `]}`
		_, st, pTerm := preflightKimiToolDeclarations([]byte(bodyBad))
		if pTerm == nil || !st.BudgetExceeded {
			t.Fatalf("depth budget exceed must set BudgetExceeded and return Terminate: %+v term=%v", st, pTerm)
		}
		wireBad := ktdRunWire(t, ktdKimiRequest(bodyBad))
		ktdAssertConflict400(t, wireBad, "depth_edge_t")
	})

	t.Run("exact node and byte budgets via shared budget object", func(t *testing.T) {
		ktdTestConfig(t, "")
		leaf := `{"type":"function","name":"node_budget_t","description":"d"}`
		body := `{"model":"kimi-k3.1-pro","tools":[` + leaf + `]}`
		bFull := newKtdBudget()
		_, _, pTerm := preflightKimiToolDeclarationsWithBudget([]byte(body), bFull)
		if pTerm != nil || bFull.nodes == 0 {
			t.Fatalf("baseline budget scan failed: %+v", pTerm)
		}
		used := bFull.nodes

		bFit := newKtdBudget()
		bFit.maxNodes = used
		if _, _, ft := preflightKimiToolDeclarationsWithBudget([]byte(body), bFit); ft != nil {
			t.Fatalf("exact node budget fit must pass: %v", ft)
		}
		bOver := newKtdBudget()
		bOver.maxNodes = used - 1
		_, stOver, ot := preflightKimiToolDeclarationsWithBudget([]byte(body), bOver)
		if ot == nil || ot.StatusCode != 400 || !stOver.BudgetExceeded || string(ot.ResponseBody) != ktdConflictBody {
			t.Fatalf("node budget+1 must fail with constant redacted 400 Terminate: %+v", stOver)
		}

		bBytes := newKtdBudget()
		bBytes.maxBytes = 16
		_, _, bt := preflightKimiToolDeclarationsWithBudget([]byte(body), bBytes)
		if bt == nil || bt.StatusCode != 400 || string(bt.ResponseBody) != ktdConflictBody {
			t.Fatalf("byte budget exceed must return constant redacted 400 Terminate: %+v", bt)
		}

		// Raw input bytes (b.bytes) and canonical output bytes (b.canonBytes) are
		// accounted separately and must be independently enforceable.
		canonLeaf, errCanonLeaf := ktdCanonicalObject([]byte(leaf))
		if errCanonLeaf != nil {
			t.Fatalf("canonical leaf failed: %v", errCanonLeaf)
		}
		bAcc := newKtdBudget()
		if _, _, at := preflightKimiToolDeclarationsWithBudget([]byte(body), bAcc); at != nil {
			t.Fatalf("accounting budget pass must succeed: %v", at)
		}
		if bAcc.bytes != len(leaf) || bAcc.canonBytes != len(canonLeaf) {
			t.Fatalf("raw bytes vs canonical bytes accounting mismatch: raw=%d (want %d) canon=%d (want %d)", bAcc.bytes, len(leaf), bAcc.canonBytes, len(canonLeaf))
		}
		bCanon := newKtdBudget()
		bCanon.maxCanonBytes = len(canonLeaf) - 1
		_, stCanon, ct := preflightKimiToolDeclarationsWithBudget([]byte(body), bCanon)
		if ct == nil || ct.StatusCode != 400 || !stCanon.BudgetExceeded || bCanon.bytes != len(leaf) || bCanon.canonBytes <= bCanon.maxCanonBytes {
			t.Fatalf("canonical output byte cap must trigger budget 400 while raw byte accounting stays exact: st=%+v term=%v rawBytes=%d", stCanon, ct, bCanon.bytes)
		}
	})

	t.Run("manifest budget and entry truncation never log raw values", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(`{"model":"kimi-k3.1-pro","tools":[`)
		for i := 0; i < 300; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			ib, _ := json.Marshal(i)
			sb.WriteString(`{"type":"function","name":"SENTINEL_CAP_TOOL_`)
			sb.Write(ib)
			sb.WriteString(`","description":"SENTINEL_CAP_DESC"}`)
		}
		sb.WriteString(`]}`)
		body := sb.String()
		m := ktdToolDedupManifest([]byte(body), []byte(body), nil)
		mbBytes, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal manifest: %v", err)
		}
		if bytes.Contains(mbBytes, []byte("SENTINEL_CAP_TOOL_")) || bytes.Contains(mbBytes, []byte("SENTINEL_CAP_DESC")) {
			t.Fatalf("manifest leaked raw tool names or descriptions: %s", string(mbBytes))
		}
		if m["original_pre_plugin_total"] != 300 || m["original_pre_plugin_truncated"] != true {
			t.Fatalf("entry cap truncation flags wrong: total=%v trunc=%v", m["original_pre_plugin_total"], m["original_pre_plugin_truncated"])
		}
		preList := m["original_pre_plugin"].([]map[string]any)
		if len(preList) != ktdManifestLimit {
			t.Fatalf("pre entries len = %d, want %d", len(preList), ktdManifestLimit)
		}

		allowedTop := map[string]bool{
			"ran": true, "preflight_ran": true, "preflight_leaves": true,
			"preflight_unique_emitted": true, "preflight_exact_duplicates": true,
			"kept": true, "dropped": true, "conflict": true, "changed": true,
			"budget_exceeded": true, "digest_basis": true,
			"original_pre_plugin": true, "post_plugin": true,
			"original_pre_plugin_total": true, "post_plugin_total": true,
			"original_pre_plugin_truncated": true, "post_plugin_truncated": true,
			"original_pre_plugin_budget_exceeded": true, "post_plugin_budget_exceeded": true,
		}
		if len(m) != len(allowedTop) {
			t.Fatalf("tool_dedup manifest key count = %d, want %d: %v", len(m), len(allowedTop), m)
		}
		for k := range m {
			if !allowedTop[k] {
				t.Fatalf("unexpected tool_dedup manifest key %q", k)
			}
		}
		for _, e := range preList {
			if len(e) != 5 {
				t.Fatalf("manifest entry key count must be 5, got %v", e)
			}
			for _, k := range []string{"path", "index", "canonical_ok", "qualified_name_sha256_16", "definition_sha256_16"} {
				if _, ok := e[k]; !ok {
					t.Fatalf("manifest entry missing key %q: %v", k, e)
				}
			}
		}

		mbTiny := newKtdBudget()
		mbTiny.maxNodes = 12
		_, _, tinyTrunc, tinyBudget := ktdCollectManifestLeavesBudgeted([]byte(body), mbTiny)
		if !tinyBudget || !tinyTrunc {
			t.Fatalf("tiny manifest budget must report budget_exceeded and truncated, got budget=%v trunc=%v", tinyBudget, tinyTrunc)
		}

		ktdTestConfig(t, "kimi400_manifest: true\n")
		var big strings.Builder
		big.WriteString(`{"model":"kimi-k3.1-pro","tools":[`)
		limitPlus := ktdMaxArrayElements + 1
		for i := 0; i < limitPlus; i++ {
			if i > 0 {
				big.WriteByte(',')
			}
			ib, _ := json.Marshal(i)
			big.WriteString(`{"type":"function","name":"SENTINEL_BIGARR_`)
			big.Write(ib)
			big.WriteString(`"}`)
		}
		big.WriteString(`]}`)
		stderrText := ktdCaptureStderr(t, func() {
			wire := ktdRunWire(t, ktdKimiRequest(big.String()))
			ktdAssertConflict400(t, wire, "SENTINEL_BIGARR_")
		})
		if strings.Contains(stderrText, "SENTINEL_BIGARR_") {
			t.Fatalf("budget exceeded manifest leaked raw tool name: %s", stderrText)
		}
	})

	// v4 item 4: manifest leaf total exact-limit and one-over subtests (AUTHORED_UNRUN).
	// Fixture layout uses at most ktdMaxArrayElements (4096) leaves per array so maxArrElems
	// is never exceeded on any array: root tools (up to 4096), root additional_tools (up to
	// 4096), and input additional_tools items (.tools arrays of up to 4096 leaves each).
	// Only the first ktdManifestLimit (256) leaves are canonical-decoded into entries.
	buildLeafBody := func(targetLeaves int) []byte {
		leafAt := func(idx int) string {
			ib, _ := json.Marshal(idx)
			return `{"type":"function","name":"cap_leaf_` + string(ib) + `"}`
		}
		arrayOf := func(n, startIdx int) string {
			var ab strings.Builder
			ab.WriteByte('[')
			for j := 0; j < n; j++ {
				if j > 0 {
					ab.WriteByte(',')
				}
				ab.WriteString(leafAt(startIdx + j))
			}
			ab.WriteByte(']')
			return ab.String()
		}
		firstRoot := targetLeaves
		if firstRoot > ktdMaxArrayElements {
			firstRoot = ktdMaxArrayElements
		}
		secondRoot := targetLeaves - firstRoot
		if secondRoot > ktdMaxArrayElements {
			secondRoot = ktdMaxArrayElements
		}
		rem := targetLeaves - firstRoot - secondRoot
		var sb strings.Builder
		sb.WriteString(`{"model":"kimi-k3.1-pro","tools":`)
		sb.WriteString(arrayOf(firstRoot, 0))
		sb.WriteString(`,"additional_tools":`)
		sb.WriteString(arrayOf(secondRoot, firstRoot))
		sb.WriteString(`,"input":[`)
		written := 0
		first := true
		for rem > 0 {
			n := rem
			if n > ktdMaxArrayElements {
				n = ktdMaxArrayElements
			}
			if !first {
				sb.WriteByte(',')
			}
			first = false
			sb.WriteString(`{"type":"additional_tools","tools":`)
			sb.WriteString(arrayOf(n, firstRoot+secondRoot+written))
			sb.WriteByte('}')
			written += n
			rem -= n
		}
		sb.WriteString(`]}`)
		return []byte(sb.String())
	}

	t.Run("v4 manifest leaf total exact 32768 collector and manifest side fields", func(t *testing.T) {
		exactBody := buildLeafBody(ktdMaxTotalArrayElements)
		// Budget isolation guard (verified arithmetically at runtime): body is below both
		// ktdDiagMaxBodyBytes (4 MiB) and maxBodyBytes (32 MiB); input items = 6 <<
		// maxInputItems (16384); walkNodes <= ktdMaxTotalArrayElements+8 (32776) <<
		// ktdMaxCanonicalNodes (300000); walkRawBytes <= 3*len(exactBody) < maxWalkBytes
		// (ktdMaxCanonicalBytes = 32 MiB); emitted names ~16 B < maxNameBytes (2048 B);
		// canonical decode runs only for first 256 leaves. Thus no traversal budget stops
		// exact 32768: budgetExceeded is false. truncated is true solely because of the
		// ktdManifestLimit (256) retention cap (len(entries) < total in return).
		if len(exactBody) >= ktdDiagMaxBodyBytes || 3*len(exactBody) >= ktdMaxCanonicalBytes || 2*ktdMaxTotalArrayElements >= ktdMaxCanonicalNodes {
			t.Fatalf("exact leaf fixture violates byte/node isolation bounds: len=%d", len(exactBody))
		}
		entries, total, trunc, budgetExc := ktdCollectManifestLeavesBudgeted(exactBody, newKtdBudget())
		if total != ktdMaxTotalArrayElements || budgetExc || !trunc || len(entries) != ktdManifestLimit {
			t.Fatalf("exact leaf total direct collector mismatch: total=%d budget=%v trunc=%v retained=%d", total, budgetExc, trunc, len(entries))
		}
		m := ktdToolDedupManifest(exactBody, exactBody, nil)
		if m["original_pre_plugin_total"] != ktdMaxTotalArrayElements || m["post_plugin_total"] != ktdMaxTotalArrayElements {
			t.Fatalf("exact leaf total manifest side totals wrong: %v %v", m["original_pre_plugin_total"], m["post_plugin_total"])
		}
		if m["original_pre_plugin_budget_exceeded"] != false || m["post_plugin_budget_exceeded"] != false {
			t.Fatalf("exact leaf total manifest side budget flags must be false: %v %v", m["original_pre_plugin_budget_exceeded"], m["post_plugin_budget_exceeded"])
		}
		if m["original_pre_plugin_truncated"] != true || m["post_plugin_truncated"] != true {
			t.Fatalf("exact leaf total manifest side truncated flags must reflect retention cap: %v %v", m["original_pre_plugin_truncated"], m["post_plugin_truncated"])
		}
		preList := m["original_pre_plugin"].([]map[string]any)
		postList := m["post_plugin"].([]map[string]any)
		if len(preList) != ktdManifestLimit || len(postList) != ktdManifestLimit {
			t.Fatalf("manifest retained slices must equal ktdManifestLimit: %d %d", len(preList), len(postList))
		}
	})

	t.Run("v4 manifest leaf total one over 32769 stops at 32768 with independent side budgets", func(t *testing.T) {
		exactBody := buildLeafBody(ktdMaxTotalArrayElements)
		overBody := buildLeafBody(ktdMaxTotalArrayElements + 1)
		// Which budget stopped this fixture: ONLY maxTotalElem (ktdMaxTotalArrayElements =
		// 32768). Every array holds <= 4096 leaves (maxArrElems never exceeded), input items
		// = 7 <= maxInputItems (16384), walkNodes <= 32776 < ktdMaxCanonicalNodes (300000),
		// walkRawBytes <= 3*len(overBody) < ktdMaxCanonicalBytes (32 MiB), emitted names
		// ~16 B < maxNameBytes (2048 B). The 32769th leaf is a lookahead that hits the
		// maxTotalElem check BEFORE total increments, so stopBudget sets budgetExceeded
		// and truncated without inflating total (total stays 32768).
		if len(overBody) >= ktdDiagMaxBodyBytes || 3*len(overBody) >= ktdMaxCanonicalBytes || 2*(ktdMaxTotalArrayElements+1) >= ktdMaxCanonicalNodes {
			t.Fatalf("one-over leaf fixture violates byte/node isolation bounds: len=%d", len(overBody))
		}
		entries, total, trunc, budgetExc := ktdCollectManifestLeavesBudgeted(overBody, newKtdBudget())
		if total != ktdMaxTotalArrayElements || !budgetExc || !trunc || len(entries) != ktdManifestLimit {
			t.Fatalf("one-over leaf total direct collector mismatch: total=%d budget=%v trunc=%v retained=%d", total, budgetExc, trunc, len(entries))
		}
		// Corresponding manifest fields via ktdToolDedupManifest -> independent fresh
		// bPre/bPost per-side budgets inside ktdToolDedupManifestWithLimit. Mixing overBody
		// on one side and exactBody on the other proves per-side budget independence.
		mPreOver := ktdToolDedupManifest(overBody, exactBody, nil)
		if mPreOver["original_pre_plugin_total"] != ktdMaxTotalArrayElements || mPreOver["original_pre_plugin_budget_exceeded"] != true || mPreOver["original_pre_plugin_truncated"] != true {
			t.Fatalf("pre over side manifest fields wrong: %v %v %v", mPreOver["original_pre_plugin_total"], mPreOver["original_pre_plugin_budget_exceeded"], mPreOver["original_pre_plugin_truncated"])
		}
		if mPreOver["post_plugin_total"] != ktdMaxTotalArrayElements || mPreOver["post_plugin_budget_exceeded"] != false || mPreOver["post_plugin_truncated"] != true {
			t.Fatalf("post exact side must stay budget-clean with retention truncation only: %v %v %v", mPreOver["post_plugin_total"], mPreOver["post_plugin_budget_exceeded"], mPreOver["post_plugin_truncated"])
		}
		mPostOver := ktdToolDedupManifest(exactBody, overBody, nil)
		if mPostOver["original_pre_plugin_total"] != ktdMaxTotalArrayElements || mPostOver["original_pre_plugin_budget_exceeded"] != false {
			t.Fatalf("pre exact side under post-over manifest wrong: %v %v", mPostOver["original_pre_plugin_total"], mPostOver["original_pre_plugin_budget_exceeded"])
		}
		if mPostOver["post_plugin_total"] != ktdMaxTotalArrayElements || mPostOver["post_plugin_budget_exceeded"] != true || mPostOver["post_plugin_truncated"] != true {
			t.Fatalf("post over side manifest fields wrong: %v %v %v", mPostOver["post_plugin_total"], mPostOver["post_plugin_budget_exceeded"], mPostOver["post_plugin_truncated"])
		}
	})

	t.Run("v4 manifest leaf total synthetic maxTotalElem seam exact and one over", func(t *testing.T) {
		// Established synthetic test-budget seam: maxTotalElem override on fresh ktdBudget
		// (same seam pattern as mbTiny.maxNodes above), set to 20 which is below the 256
		// ktdManifestLimit retention cap so retention truncation is also isolated out.
		// Only maxTotalElem stops one-over: exact 20 has total=20, truncated=false,
		// budgetExceeded=false; one-over 21 stops at total=20 with truncated=true,
		// budgetExceeded=true and 20 retained entries.
		body20 := buildLeafBody(20)
		body21 := buildLeafBody(21)
		mbExact := newKtdBudget()
		mbExact.maxTotalElem = 20
		eExact, tExact, trExact, beExact := ktdCollectManifestLeavesBudgeted(body20, mbExact)
		if tExact != 20 || trExact || beExact || len(eExact) != 20 {
			t.Fatalf("synthetic exact maxTotalElem=20 must pass with zero flags: total=%d trunc=%v budget=%v n=%d", tExact, trExact, beExact, len(eExact))
		}
		mbOver := newKtdBudget()
		mbOver.maxTotalElem = 20
		eOver, tOver, trOver, beOver := ktdCollectManifestLeavesBudgeted(body21, mbOver)
		if tOver != 20 || !trOver || !beOver || len(eOver) != 20 {
			t.Fatalf("synthetic one-over maxTotalElem=20 must stop at 20 with budget/trunc flags and count 20: total=%d trunc=%v budget=%v n=%d", tOver, trOver, beOver, len(eOver))
		}
	})
}

func TestKimiToolDedupClosingTokenBudgetErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "object_close", raw: `{"a":0}`},
		{name: "array_close", raw: `[0]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decode := func(b *ktdBudget) error {
				dec := json.NewDecoder(strings.NewReader(tc.raw))
				dec.UseNumber()
				_, err := ktdDecodeCanonicalValue(dec, 0, b)
				return err
			}
			baseline := newKtdBudget()
			if err := decode(baseline); err != nil || baseline.nodes < 2 {
				t.Fatalf("baseline decode failed: nodes=%d err=%v", baseline.nodes, err)
			}
			fit := newKtdBudget()
			fit.maxNodes = baseline.nodes
			if err := decode(fit); err != nil || fit.nodes != baseline.nodes {
				t.Fatalf("exact closing-token budget failed: nodes=%d err=%v", fit.nodes, err)
			}
			over := newKtdBudget()
			over.maxNodes = baseline.nodes - 1
			if err := decode(over); !ktdIsBudgetErr(err) || over.nodes != baseline.nodes {
				t.Fatalf("closing-token error must retain budget classification: nodes=%d err=%v", over.nodes, err)
			}
		})
	}

	body := []byte(`{"model":"kimi-k3.1-pro","tools":[{"type":"function","name":"closing_budget_t","x":[]}]}`)
	baseline := newKtdBudget()
	if _, _, term := preflightKimiToolDeclarationsWithBudget(body, baseline); term != nil || baseline.nodes < 3 {
		t.Fatalf("preflight baseline failed: nodes=%d term=%v", baseline.nodes, term)
	}
	for _, stage := range []string{"preflight", "dedup"} {
		t.Run(stage, func(t *testing.T) {
			fit := newKtdBudget()
			fit.maxNodes = baseline.nodes
			if stage == "preflight" {
				_, stats, term := preflightKimiToolDeclarationsWithBudget(body, fit)
				if term != nil || stats.BudgetExceeded {
					t.Fatalf("exact-fit preflight failed: stats=%+v term=%v", stats, term)
				}
			} else {
				out, changed, term, stats := dedupKimiToolDeclarationsWithBudget(body, nil, fit)
				if term != nil || changed || stats.BudgetExceeded || !bytes.Equal(out, body) {
					t.Fatalf("exact-fit dedup failed: stats=%+v term=%v", stats, term)
				}
			}
			for _, offset := range []int{1, 2} {
				b := newKtdBudget()
				b.maxNodes = baseline.nodes - offset
				var stats ktdToolDedupStats
				var term *kimiTerminationResponse
				if stage == "preflight" {
					var evidence map[string][]byte
					evidence, stats, term = preflightKimiToolDeclarationsWithBudget(body, b)
					if evidence != nil {
						t.Fatal("budget failure returned partial preflight evidence")
					}
				} else {
					var out []byte
					var changed bool
					out, changed, term, stats = dedupKimiToolDeclarationsWithBudget(body, nil, b)
					if changed || !bytes.Equal(out, body) {
						t.Fatal("budget failure changed the original body")
					}
				}
				if term == nil || !term.Terminate || term.TerminateScope != "request" || term.StatusCode != 400 || string(term.ResponseBody) != ktdConflictBody || !stats.BudgetExceeded || stats.Conflict != 1 || stats.Changed || stats.Kept != 0 || stats.Dropped != 0 {
					t.Fatalf("closing-token budget must return constant request-scoped 400 without partial output: offset=%d stats=%+v term=%v", offset, stats, term)
				}
			}
		})
	}
}
