package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The legacy imported SDK (v7.2.101) does not expose termination fields.
// Exact CPA v8.1.37-0 describes them in sdk/pluginapi/types.go and says
// SchemaVersion 2 introduced active termination in sdk/pluginabi/types.go.
// Keep this experimental JSON mirror at that lowest feature version. A real
// host decode/dispatch test is mandatory before enabling it in production.
const kimiTerminationSchemaVersion uint32 = 2

// Fields deliberately use the exact host field names/types, not a speculative
// body rewrite. A host lacking termination must not negotiate this mode.
type kimiTerminationResponse struct {
	Terminate       bool
	TerminateScope  string
	StatusCode      int
	ResponseHeaders http.Header
	ResponseBody    []byte
}

type agentGuardReason string

const (
	guardMalformedInput agentGuardReason = "ambiguous_input"
	guardUnsupported    agentGuardReason = "unsupported_agent_message"
	guardOpaqueOrPlain  agentGuardReason = "unverified_encrypted_content"
	guardRewriteFailed  agentGuardReason = "agent_message_rewrite_failed"
)

func kimiAgentTermination(reason agentGuardReason) ([]byte, error) {
	// Only constant enum/message/param. Never include raw text, IDs, payload
	// hashes, headers or any claimed producer provenance from the request.
	type wireError struct {
		Message string           `json:"message"`
		Type    string           `json:"type"`
		Code    string           `json:"code"`
		Param   string           `json:"param"`
		Reason  agentGuardReason `json:"reason"`
	}
	body, err := json.Marshal(struct {
		Error wireError `json:"error"`
	}{Error: wireError{
		Message: "Kimi fallback cannot safely preserve this agent-message context. Use a compatible provider or a new verified plain-text task.",
		Type:    "invalid_request_error", Code: "kimi_agent_context_not_supported", Param: "input", Reason: reason,
	}})
	if err != nil {
		return nil, err
	}
	return okEnvelope(kimiTerminationResponse{
		Terminate: true, TerminateScope: "request", StatusCode: http.StatusUnprocessableEntity,
		ResponseHeaders: http.Header{"Content-Type": []string{"application/json"}, "Cache-Control": []string{"no-store"}},
		ResponseBody:    body,
	})
}

// uniqueAgentGuardObject rejects duplicate keys; neither first-wins nor last-
// wins parsing is a safe way to resolve an ambiguous type/content contract.
// Only relevant top-level/input/item/part objects are inspected. No payload
// contents are logged, and nested reasoning state is never inspected.
func uniqueAgentGuardObject(raw []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return nil, fmt.Errorf("expected object")
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, fmt.Errorf("invalid object")
		}
		k, ok := key.(string)
		if !ok {
			return nil, fmt.Errorf("invalid key")
		}
		if _, exists := fields[k]; exists {
			return nil, fmt.Errorf("duplicate key")
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, fmt.Errorf("invalid value")
		}
		fields[k] = value
	}
	end, err := d.Token()
	if err != nil || end != json.Delim('}') {
		return nil, fmt.Errorf("invalid object end")
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected data")
	}
	return fields, nil
}

func stringField(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	// encoding/json replaces lone UTF-16 surrogate escapes with U+FFFD.
	// Reject those rather than silently changing a purported plaintext task.
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if i >= len(raw)-1 || raw[i] != 'u' {
			continue
		}
		if i+4 >= len(raw) {
			return "", false
		}
		code, err := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		if err != nil {
			return "", false
		}
		i += 4
		if code >= 0xD800 && code <= 0xDBFF {
			if i+6 >= len(raw) || raw[i+1] != '\\' || raw[i+2] != 'u' {
				return "", false
			}
			low, err := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
			if err != nil || low < 0xDC00 || low > 0xDFFF {
				return "", false
			}
			i += 6
		} else if code >= 0xDC00 && code <= 0xDFFF {
			return "", false
		}
	}
	return s, true
}

func onlyFields(fields map[string]json.RawMessage, allowed ...string) bool {
	for k := range fields {
		ok := false
		for _, name := range allowed {
			if k == name {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// checkKimiAgentMessageSafety returns whether a validated agent_message is
// present and (if any) a deterministic reason to stop before rewriting. Only
// explicit typed text/image parts and string content are accepted. Header or
// labels never establish payload custody. All encrypted_content is blocked,
// including ordinary-looking plaintext, without interpreting its value.
func checkKimiAgentMessageSafety(body []byte) (bool, agentGuardReason) {
	if !utf8.Valid(body) {
		return false, guardMalformedInput
	}
	root, err := uniqueAgentGuardObject(body)
	if err != nil {
		return false, guardMalformedInput
	}
	in := root["input"]
	if len(in) == 0 {
		return false, ""
	}
	if _, valid := stringField(in); valid {
		return false, ""
	}
	if in[0] != '[' {
		// Provider schemas permit a string or array, not a hidden object.
		// Refuse an ambiguous malformed shape in opt-in strict mode.
		return false, guardMalformedInput
	}
	var items []json.RawMessage
	if err := json.Unmarshal(in, &items); err != nil {
		return false, guardMalformedInput
	}
	found := false
	for _, item := range items {
		if len(item) == 0 || item[0] != '{' {
			return found, guardMalformedInput
		}
		fields, err := uniqueAgentGuardObject(item)
		if err != nil {
			// A duplicate type/content field could hide a later agent item.
			return found, guardMalformedInput
		}
		typ, _ := stringField(fields["type"])
		if strings.TrimSpace(typ) != "agent_message" {
			continue
		}
		found = true
		if typ != "agent_message" || !onlyFields(fields, "type", "id", "author", "recipient", "content") {
			return found, guardUnsupported
		}
		for _, k := range []string{"id", "author", "recipient"} {
			if v, ok := fields[k]; ok {
				if _, valid := stringField(v); !valid {
					return found, guardUnsupported
				}
			}
		}
		content := fields["content"]
		if _, ok := stringField(content); ok {
			continue
		}
		if len(content) == 0 || content[0] != '[' {
			return found, guardUnsupported
		}
		var parts []json.RawMessage
		if err := json.Unmarshal(content, &parts); err != nil || len(parts) == 0 {
			return found, guardUnsupported
		}
		for _, part := range parts {
			p, err := uniqueAgentGuardObject(part)
			if err != nil {
				return found, guardUnsupported
			}
			ptype, _ := stringField(p["type"])
			if ptype == "encrypted_content" || p["encrypted_content"] != nil {
				return found, guardOpaqueOrPlain
			}
			switch ptype {
			case "input_text", "output_text":
				if !onlyFields(p, "type", "text") {
					return found, guardUnsupported
				}
				if _, ok := stringField(p["text"]); !ok {
					return found, guardUnsupported
				}
			case "input_image":
				if !onlyFields(p, "type", "image_url", "detail") {
					return found, guardUnsupported
				}
				u, ok := stringField(p["image_url"])
				if !ok || strings.TrimSpace(u) == "" {
					return found, guardUnsupported
				}
				if d, exists := p["detail"]; exists {
					value, ok := stringField(d)
					if !ok || (value != "auto" && value != "low" && value != "high" && value != "original") {
						return found, guardUnsupported
					}
				}
			default:
				return found, guardUnsupported
			}
		}
	}
	return found, ""
}
