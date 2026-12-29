package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// kimi400.go implements default-off, Kimi-only diagnostics and minimal
// compatibility repairs for the generic upstream HTTP 400
// ("Invalid request Error", keys message/type only) seen on ch71
// kimi-k3.1-pro(max) fallback. Non-Kimi routes never match kimi400RequestScope.

func kimi400RequestScope(cfg pluginConfig, toFormat, requestedModel, execModel string, body []byte) bool {
	if !cfg.Enabled || !cfg.BackendKimi {
		return false
	}
	toFormat = strings.ToLower(strings.TrimSpace(toFormat))
	if toFormat != "openai-response" && toFormat != "kimi" {
		return false
	}
	return isKimiModel(requestedModel) || isKimiModel(execModel) || isKimiModel(gjson.GetBytes(body, "model").String())
}

func k400ValidPartText(v gjson.Result) (string, bool) {
	if v.Type != gjson.String {
		return "", false
	}
	return v.String(), true
}

// kimiAgentMessageToUser mirrors agentMessageAsUser's From/To prefix and role,
// but only emits Kimi ResponsesInputContentPart shapes (input_text / input_image)
// so unsupported parts, including every encrypted_content part, are omitted.
// Only supported text/image parts are kept; omitted parts may contain plaintext
// delegated tasks or results. This is lossy compatibility, not lossless replay.
func kimiAgentMessageToUser(item gjson.Result) ([]byte, bool) {
	content := item.Get("content")
	if !content.Exists() {
		return nil, false
	}
	parts := make([]map[string]any, 0, 4)
	author := strings.TrimSpace(item.Get("author").String())
	recipient := strings.TrimSpace(item.Get("recipient").String())
	if author != "" || recipient != "" {
		label := strings.TrimSpace("From " + author + " to " + recipient)
		parts = append(parts, map[string]any{"type": "input_text", "text": label})
	}
	if content.IsArray() {
		for _, p := range content.Array() {
			if !p.IsObject() {
				continue
			}
			switch strings.TrimSpace(p.Get("type").String()) {
			case "input_text":
				if txt, ok := k400ValidPartText(p.Get("text")); ok {
					parts = append(parts, map[string]any{"type": "input_text", "text": txt})
				}
			case "output_text":
				if txt, ok := k400ValidPartText(p.Get("text")); ok {
					parts = append(parts, map[string]any{"type": "input_text", "text": txt})
				}
			case "input_image":
				if u, ok := k400ValidPartText(p.Get("image_url")); ok && strings.TrimSpace(u) != "" {
					part := map[string]any{"type": "input_image", "image_url": u}
					if d, ok := k400ValidPartText(p.Get("detail")); ok {
						switch d {
						case "auto", "low", "high", "original":
							part["detail"] = d
						}
					}
					parts = append(parts, part)
				}
			}
		}
	} else if content.Type == gjson.String {
		parts = append(parts, map[string]any{"type": "input_text", "text": content.String()})
	}
	if len(parts) == 0 {
		parts = append(parts, map[string]any{"type": "input_text", "text": "[non-text agent content omitted]"})
	}
	raw, err := json.Marshal(map[string]any{"type": "message", "role": "user", "content": parts})
	if err != nil {
		return nil, false
	}
	return raw, true
}

// rewriteKimiAgentMessagesCompat runs BEFORE rewriteRequestBody on the Kimi
// scope only, pre-flattening agent_message items with Kimi-valid parts so the
// generic rewriteAgentMessages pass leaves them unchanged. Non-Kimi paths and
// flag-off calls keep agentMessageAsUser byte-for-byte.
func rewriteKimiAgentMessagesCompat(body []byte) ([]byte, bool) {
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
		if strings.TrimSpace(item.Get("type").String()) != "agent_message" {
			continue
		}
		raw, ok := kimiAgentMessageToUser(item)
		if !ok {
			continue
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

// normalizeKimiReasoningInputs removes provider-foreign encrypted_content on
// reasoning input items (not in Kimi's ResponsesReasoningItem input schema) and
// explicit JSON null content (Kimi expects an array when content is present and
// falls back to summary when content is omitted). Summary and non-null content
// are preserved verbatim; all other item types are untouched.
func normalizeKimiReasoningInputs(body []byte) ([]byte, bool) {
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
		if strings.TrimSpace(item.Get("type").String()) != "reasoning" {
			continue
		}
		prefix := fmt.Sprintf("input.%d", i)
		if item.Get("encrypted_content").Exists() {
			out, errDel := sjson.DeleteBytes(next, prefix+".encrypted_content")
			if errDel != nil {
				return body, false
			}
			next = out
			changed = true
		}
		c := item.Get("content")
		if c.Type == gjson.Null && c.Raw != "" {
			out, errDel := sjson.DeleteBytes(next, prefix+".content")
			if errDel != nil {
				return body, false
			}
			next = out
			changed = true
		}
	}
	return next, changed
}

func k400SumHex(b []byte, n int) string {
	s := sha256.Sum256(b)
	full := hex.EncodeToString(s[:])
	if n > len(full) {
		n = len(full)
	}
	return full[:n]
}

var k400KnownItemTypes = map[string]bool{
	"message": true, "reasoning": true, "function_call": true, "function_call_output": true,
	"custom_tool_call": true, "custom_tool_call_output": true, "agent_message": true,
	"additional_tools": true, "namespace": true, "web_search_call": true,
	"item_reference": true, "configuration_update": true,
}

var k400KnownPartTypes = map[string]bool{
	"input_text": true, "output_text": true, "input_image": true, "input_file": true,
	"encrypted_content": true, "summary_text": true, "reasoning_text": true, "text": true,
}

var k400KnownToolTypes = map[string]bool{
	"function": true, "custom": true, "namespace": true, "web_search": true,
	"web_search_preview": true, "tool_search": true, "apply_patch": true, "shell": true,
	"local_shell": true, "code_interpreter": true, "image_generation": true,
	"computer_use_preview": true, "mcp": true,
}

var k400SchemaKeys = map[string]bool{
	"type": true, "properties": true, "required": true, "additionalProperties": true,
	"oneOf": true, "anyOf": true, "allOf": true, "not": true, "enum": true, "const": true,
	"items": true, "$ref": true, "$defs": true, "definitions": true, "pattern": true,
	"format": true, "minimum": true, "maximum": true, "minItems": true, "maxItems": true,
	"description": true, "encrypted": true,
}

var k400SafeKeyRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,40}$`)

func k400TagOrOther(v string, allowed map[string]bool) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "__absent__"
	}
	if allowed[v] {
		return v
	}
	return "__other__"
}

func k400OutCallID(item gjson.Result) string {
	for _, k := range []string{"call_id", "tool_call_id", "callId"} {
		v := strings.TrimSpace(item.Get(k).String())
		if v != "" {
			return v
		}
	}
	return ""
}

func k400SummarizeToolsField(arr gjson.Result, fieldPath string, entries *[]map[string]any, total *int) {
	if !arr.Exists() || !arr.IsArray() {
		return
	}
	k400WalkToolArray(arr, fieldPath, entries, total, 0)
}

func k400WalkToolArray(arr gjson.Result, path string, entries *[]map[string]any, total *int, depth int) {
	if depth > 8 {
		return
	}
	for _, tool := range arr.Array() {
		*total = *total + 1
		if len(*entries) >= 256 {
			continue
		}
		ttype := k400TagOrOther(tool.Get("type").String(), k400KnownToolTypes)
		entry := map[string]any{
			"path":      path,
			"type":      ttype,
			"name_sha8": k400SumHex([]byte(strings.TrimSpace(tool.Get("name").String())), 8),
		}
		switch ttype {
		case "function":
			if isBridgedFunctionSchema(tool) {
				entry["bridged_schema"] = true
			}
			params := tool.Get("parameters")
			if params.Exists() && params.IsObject() {
				pkeys := make([]string, 0, 8)
				otherKeys := 0
				params.ForEach(func(k, _ gjson.Result) bool {
					if k400SchemaKeys[k.String()] {
						pkeys = append(pkeys, k.String())
					} else {
						otherKeys++
					}
					return true
				})
				sort.Strings(pkeys)
				switch params.Get("type").String() {
				case "object", "string", "array", "number", "integer", "boolean", "null":
					entry["param_root_type"] = params.Get("type").String()
				default:
					entry["param_root_type"] = "__other__"
				}
				entry["param_root_keys"] = pkeys
				entry["param_other_key_count"] = otherKeys
				entry["schema_sha256_12"] = k400SumHex([]byte(params.Raw), 12)
			}
		case "custom":
			switch strings.ToLower(strings.TrimSpace(tool.Get("name").String())) {
			case "apply_patch":
				entry["name_class"] = "apply_patch"
			case "exec":
				entry["name_class"] = "exec"
			default:
				entry["name_class"] = "other"
			}
			if tool.Get("format").Exists() {
				switch tool.Get("format.type").String() {
				case "grammar", "text":
					entry["format_type"] = tool.Get("format.type").String()
				default:
					entry["format_type"] = "__other__"
				}
			}
		}
		*entries = append(*entries, entry)
	}
	for i, tool := range arr.Array() {
		if strings.TrimSpace(tool.Get("type").String()) == "namespace" {
			if nested := tool.Get("tools"); nested.Exists() && nested.IsArray() {
				k400WalkToolArray(nested, fmt.Sprintf("%s.%d.tools", path, i), entries, total, depth+1)
			}
			if nested := tool.Get("children"); nested.Exists() && nested.IsArray() {
				k400WalkToolArray(nested, fmt.Sprintf("%s.%d.children", path, i), entries, total, depth+1)
			}
		}
	}
}

// emitKimi400Manifest logs one compact JSON line containing ONLY field paths,
// allowlisted structural type tags, counts, byte sizes, booleans, and sha256
// hashes. No prompt text, descriptions, tool arguments/outputs, raw call IDs,
// tool names, or header/auth metadata are ever included.
func emitKimi400Manifest(req pluginapi.RequestInterceptRequest, preBody, postBody []byte, dedupStats ...ktdToolDedupStats) {
	m := map[string]any{
		"v":             1,
		"version":       pluginVersion,
		"stage":         "after_auth_post_plugin",
		"source_format": strings.ToLower(strings.TrimSpace(req.SourceFormat)),
		"to_format":     strings.ToLower(strings.TrimSpace(req.ToFormat)),
		"stream":        req.Stream,
		"pre_bytes":     len(preBody),
		"post_bytes":    len(postBody),
	}
	if m["source_format"] == "" {
		m["source_format"] = "__absent__"
	}
	if m["to_format"] == "" {
		m["to_format"] = "__absent__"
	}

	topFields := map[string]int{}
	otherTopKeys := 0
	gjson.ParseBytes(postBody).ForEach(func(key, value gjson.Result) bool {
		k := key.String()
		if k400SafeKeyRe.MatchString(k) && len(topFields) < 64 {
			topFields[k] = len(value.Raw)
		} else {
			otherTopKeys++
		}
		return true
	})
	m["top_field_bytes"] = topFields
	m["top_other_key_count"] = otherTopKeys

	m["include_present"] = gjson.GetBytes(postBody, "include").Exists()
	incArr := gjson.GetBytes(postBody, "include")
	if incArr.IsArray() {
		m["include_len"] = len(incArr.Array())
		hasReasoningEnc := false
		for _, el := range incArr.Array() {
			if el.String() == "reasoning.encrypted_content" {
				hasReasoningEnc = true
			}
		}
		m["include_has_reasoning_encrypted_content"] = hasReasoningEnc
	}
	m["max_output_tokens_present"] = gjson.GetBytes(postBody, "max_output_tokens").Exists()
	if mt := gjson.GetBytes(postBody, "max_output_tokens"); mt.Exists() && mt.Type == gjson.Number {
		m["max_output_tokens"] = mt.Int()
	}

	input := gjson.GetBytes(postBody, "input")
	m["input_is_array"] = input.IsArray()
	itemTypeCounts := map[string]int{}
	roleCounts := map[string]int{}
	contentPartCounts := map[string]int{}
	outputPartCounts := map[string]int{}
	callIDStates := map[string]int{}
	reasoningEncStates := map[string]int{}
	callHashes := map[string]bool{}
	outHashes := map[string]bool{}
	seqHashes := make([]string, 0)
	totalItems := 0
	if input.IsArray() {
		for _, item := range input.Array() {
			totalItems++
			it := strings.TrimSpace(item.Get("type").String())
			itTag := k400TagOrOther(it, k400KnownItemTypes)
			itemTypeCounts[itTag]++

			role := strings.TrimSpace(item.Get("role").String())
			switch role {
			case "user", "assistant", "developer", "system":
				roleCounts[role]++
			case "":
				roleCounts["__absent__"]++
			default:
				roleCounts["__other__"]++
			}

			if c := item.Get("content"); c.IsArray() {
				for _, p := range c.Array() {
					pt := "__nonobject__"
					if p.IsObject() {
						pt = k400TagOrOther(p.Get("type").String(), k400KnownPartTypes)
					}
					contentPartCounts[itTag+"/"+pt]++
				}
			}
			if o := item.Get("output"); o.IsArray() {
				for _, p := range o.Array() {
					pt := "__nonobject__"
					if p.IsObject() {
						pt = k400TagOrOther(p.Get("type").String(), k400KnownPartTypes)
					}
					outputPartCounts[itTag+"/"+pt]++
				}
			}

			switch it {
			case "function_call", "custom_tool_call":
				cid := strings.TrimSpace(item.Get("call_id").String())
				if cid != "" {
					h := k400SumHex([]byte(cid), 16)
					callHashes[h] = true
					seqHashes = append(seqHashes, "c:"+h)
				}
			case "function_call_output", "custom_tool_call_output":
				rawCid := item.Get("call_id")
				cid := strings.TrimSpace(rawCid.String())
				state := "nonempty"
				if rawCid.Raw == "" {
					state = "missing"
				} else if cid == "" {
					state = "empty"
				}
				callIDStates[it+"/"+state]++
				if cid != "" {
					h := k400SumHex([]byte(cid), 16)
					outHashes[h] = true
					seqHashes = append(seqHashes, "o:"+h)
				}
			case "reasoning":
				ec := item.Get("encrypted_content")
				switch {
				case !ec.Exists() || ec.Raw == "":
					reasoningEncStates["absent"]++
				case ec.Type == gjson.Null:
					reasoningEncStates["null"]++
				case ec.Type == gjson.String:
					reasoningEncStates["string"]++
				default:
					reasoningEncStates["other"]++
				}
			}
		}
	}
	m["input_items"] = totalItems
	m["item_type_counts"] = itemTypeCounts
	m["role_counts"] = roleCounts
	m["content_part_counts"] = contentPartCounts
	m["output_part_counts"] = outputPartCounts
	m["call_id_states"] = callIDStates
	m["reasoning_enc_states"] = reasoningEncStates

	unmatchedOut := 0
	for h := range outHashes {
		if !callHashes[h] {
			unmatchedOut++
		}
	}
	withoutOut := 0
	for h := range callHashes {
		if !outHashes[h] {
			withoutOut++
		}
	}
	pairingDigest := sha256.Sum256([]byte(strings.Join(seqHashes, ",")))
	m["pairing"] = map[string]any{
		"calls_distinct":    len(callHashes),
		"outputs_distinct":  len(outHashes),
		"unmatched_outputs": unmatchedOut,
		"calls_without_out": withoutOut,
		"seq_sha256_16":     hex.EncodeToString(pairingDigest[:])[:16],
	}

	preInput := gjson.GetBytes(preBody, "input")
	agentPre := 0
	if preInput.IsArray() {
		for _, item := range preInput.Array() {
			if strings.TrimSpace(item.Get("type").String()) == "agent_message" {
				agentPre++
			}
		}
	}
	m["agent_message_pre_count"] = agentPre

	toolEntries := make([]map[string]any, 0)
	toolTotal := 0
	k400SummarizeToolsField(gjson.GetBytes(postBody, "tools"), "tools", &toolEntries, &toolTotal)
	if input.IsArray() {
		for i, item := range input.Array() {
			t := strings.TrimSpace(item.Get("type").String())
			if t == "additional_tools" || t == "namespace" {
				base := fmt.Sprintf("input.%d.tools", i)
				k400SummarizeToolsField(item.Get("tools"), base, &toolEntries, &toolTotal)
			}
		}
	}
	m["tools_total"] = toolTotal
	m["tools_entries"] = toolEntries
	m["tool_dedup"] = ktdToolDedupManifest(req.Body, postBody, dedupStats)

	if raw, err := json.Marshal(m); err == nil {
		fmt.Fprintf(os.Stderr, "[cpa-apply-patch] kimi400_manifest %s\n", raw)
	}
}
