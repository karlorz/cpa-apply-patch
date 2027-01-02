package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func countEmittedNameInBody(body []byte, wantEmitted string) int {
	root := gjson.ParseBytes(body)
	n := 0
	var walk func(gjson.Result, string)
	walk = func(arr gjson.Result, ns string) {
		if !arr.IsArray() {
			return
		}
		for _, el := range arr.Array() {
			t := el.Get("type").String()
			if t == "namespace" {
				nn := el.Get("name").String()
				ca := el.Get("tools")
				if !ca.IsArray() {
					ca = el.Get("children")
				}
				walk(ca, nn)
				continue
			}
			if t != "custom" && t != "function" && t != "" {
				continue
			}
			name := el.Get("name").String()
			if name == "" {
				name = el.Get("function.name").String()
			}
			em := name
			if ns != "" {
				em = ktdQualifyNamespaceToolName(ns, name)
			}
			if em == wantEmitted {
				n++
			}
		}
	}
	walk(root.Get("tools"), "")
	walk(root.Get("additional_tools"), "")
	for _, item := range root.Get("input").Array() {
		switch item.Get("type").String() {
		case "additional_tools":
			walk(item.Get("tools"), "")
		case "tool_search_output":
			walk(item.Get("tools"), "")
		case "namespace":
			ca := item.Get("tools")
			if !ca.IsArray() {
				ca = item.Get("children")
			}
			walk(ca, item.Get("name").String())
		}
	}
	return n
}

func buildADLikeDescVariantPayload(fnParam string) string {
	mkFn := func(desc string) map[string]any {
		return map[string]any{"type": "function", "name": "pw", "strict": false, "description": desc,
			"parameters": json.RawMessage(fnParam)}
	}
	execCustom := map[string]any{"type": "custom", "name": "exec", "description": "Run JS",
		"format": map[string]any{"type": "grammar", "syntax": "lark", "definition": "start: rule\nrule: /.+/"}}
	rootTools := []any{execCustom, map[string]any{"type": "function", "name": "other", "parameters": map[string]any{"type": "object"}}}
	input := make([]any, 58)
	input[0] = map[string]any{"type": "additional_tools", "tools": []any{
		map[string]any{"type": "namespace", "name": "nsx", "tools": []any{mkFn(strings.Repeat("A", 6800))}},
	}}
	input[56] = map[string]any{"type": "tool_search_output", "execution": "client", "call_id": "ts_dup", "tools": []any{execCustom}}
	input[57] = map[string]any{"type": "additional_tools", "tools": []any{
		map[string]any{"type": "namespace", "name": "nsx", "tools": []any{mkFn(strings.Repeat("B", 6980))}},
	}}
	// fill other input slots with plain messages and a custom_tool_call + output pair
	for i := 1; i < 56; i++ {
		if i%4 == 0 {
			input[i] = map[string]any{"type": "custom_tool_call", "call_id": "call_keep", "name": "exec", "input": "1+1"}
		} else if i%4 == 1 {
			input[i] = map[string]any{"type": "custom_tool_call_output", "call_id": "call_keep", "output": "2"}
		} else {
			input[i] = map[string]any{"type": "message", "role": "user", "content": "hi"}
		}
	}
	body, _ := json.Marshal(map[string]any{"model": "auto/kimi-k3.2-flash", "tools": rootTools, "input": input})
	return string(body)
}

func TestKr01DescVariantDedupFlag(t *testing.T) {
	p := buildADLikeDescVariantPayload(`{"type":"object","properties":{"q":{"type":"string"}}}`)
	// Default flag off: strict Item223 preflight still conflicts 400
	cfgOff := defaultPluginConfig()
	currentConfig.Store(cfgOff)
	term, _, bb, _ := kr01RunAfterAuth(t, p, "kimi-k3.2-flash", "kimi-k3.2-flash")
	if !term || len(bb) != 0 {
		t.Fatalf("expected default preflight conflict with flag off, term=%v", term)
	}
	// Flag on: identical-schema description variants collapse to 1 winner, bridge succeeds, exec bridged too
	cfgOn := defaultPluginConfig()
	cfgOn.KimiFunctionDescVariantDedup = true
	cfgOn.KimiToolSearchInlineTools = true
	currentConfig.Store(cfgOn)
	term2, _, bb2, _ := kr01RunAfterAuth(t, p, "kimi-k3.2-flash", "kimi-k3.2-flash")
	if term2 || len(bb2) == 0 {
		t.Fatalf("expected bridge success with flag on, term=%v", term2)
	}
	if got := countEmittedNameInBody(bb2, "nsx__pw"); got != 1 {
		t.Fatalf("expected 1 nsx__pw leaf on wire, got %d: %s", got, string(bb2))
	}
	// Winner should carry 'A' description from earlier input[0] container
	hasA := strings.Contains(string(bb2), strings.Repeat("A", 50))
	hasB := strings.Contains(string(bb2), strings.Repeat("B", 50))
	if !hasA || hasB {
		t.Fatalf("expected higher-priority winner description preserved (hasA=%v hasB=%v)", hasA, hasB)
	}
	if !strings.Contains(string(bb2), `"call_keep"`) {
		t.Fatalf("tool call_id pairing missing on wire")
	}
	currentConfig.Store(defaultPluginConfig())

	// Ambiguous parameters difference with flag ON must still fail closed 400
	pAmbig := buildADLikeDescVariantPayload(`{"type":"object","properties":{"other":{"type":"number"}}}`)
	term3, _, _, _ := kr01RunAfterAuth(t, pAmbig, "kimi-k3.2-flash", "kimi-k3.2-flash")
	currentConfig.Store(defaultPluginConfig())
	if !term3 {
		t.Fatalf("ambiguous parameters conflict was wrongly deduped")
	}

	// Non-Kimi route byte-identical with flag on vs flag off (zero effect from new flag)
	currentConfig.Store(defaultPluginConfig())
	termOff4, _, bbOff4, _ := kr01RunAfterAuth(t, strings.Replace(p, `"model":"auto/kimi-k3.2-flash"`, `"model":"gpt-5.5"`, 1), "gpt-5.5", "gpt-5.5")
	cfgOn2 := defaultPluginConfig()
	cfgOn2.KimiFunctionDescVariantDedup = true
	currentConfig.Store(cfgOn2)
	termOn4, _, bbOn4, _ := kr01RunAfterAuth(t, strings.Replace(p, `"model":"auto/kimi-k3.2-flash"`, `"model":"gpt-5.5"`, 1), "gpt-5.5", "gpt-5.5")
	currentConfig.Store(defaultPluginConfig())
	if termOff4 != termOn4 || string(bbOff4) != string(bbOn4) {
		t.Fatalf("non-Kimi route changed by desc variant flag")
	}
}

func TestKr01AdditionalToolsRoleDefault(t *testing.T) {
	body := `{"model":"kimi-k3.2-flash","tools":[{"type":"function","name":"f1","parameters":{"type":"object"}}],"input":[{"type":"additional_tools","tools":[{"type":"function","name":"f1","parameters":{"type":"object"}}]},{"type":"additional_tools","tools":[{"type":"function","name":"f2","parameters":{"type":"object"}}]}]}`
	c := defaultPluginConfig()
	c.KimiToolSearchInlineTools = true
	currentConfig.Store(c)
	term, _, bb, _ := kr01RunAfterAuth(t, body, "kimi-k3.2-flash", "kimi-k3.2-flash")
	currentConfig.Store(defaultPluginConfig())
	if term || gjson.GetBytes(bb, "input.0.type").String() != "additional_tools" || gjson.GetBytes(bb, "input.0.role").String() != "developer" || len(gjson.GetBytes(bb, "input").Array()) != 1 {
		t.Fatalf("expected only non-empty f2 additional_tools with role developer, term=%v bb=%s", term, bb)
	}
}

func TestKr01EmptyNamespaceOmittedAfterDedup(t *testing.T) {
	p := buildADLikeDescVariantPayload(`{"type":"object","properties":{"q":{"type":"string"}}}`)
	// Give namespaces description on wire expectation check: plugin fills missing description too
	c := defaultPluginConfig()
	c.KimiFunctionDescVariantDedup = true
	c.KimiToolSearchInlineTools = true
	currentConfig.Store(c)
	term, _, bb, _ := kr01RunAfterAuth(t, p, "kimi-k3.2-flash", "kimi-k3.2-flash")
	currentConfig.Store(defaultPluginConfig())
	if term {
		t.Fatalf("unexpected termination")
	}
	for _, item := range gjson.GetBytes(bb, "input").Array() {
		ty := item.Get("type").String()
		if ty == "additional_tools" {
			if item.Get("role").String() != "developer" || len(item.Get("tools").Array()) == 0 {
				t.Fatalf("invalid additional_tools left on wire: %s", item.Raw)
			}
		}
		for _, el := range item.Get("tools").Array() {
			if el.Get("type").String() == "namespace" {
				if !el.Get("tools").IsArray() || len(el.Get("tools").Array()) == 0 || strings.TrimSpace(el.Get("description").String()) == "" {
					t.Fatalf("empty or descriptionless namespace left on wire: %s", el.Raw)
				}
			}
		}
	}
}
