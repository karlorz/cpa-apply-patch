package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

// Exact non-edit subset of v8.1.37-0 RequestInterceptResponse (source
// 3e39a77c... sdk/pluginapi/types.go); the runtime's moego decoding and actual
// pluginhost dispatch are a separate acceptance gate.
type v8TerminationTestWire struct {
	Headers         http.Header
	Body            []byte
	ClearHeaders    []string
	Terminate       bool
	TerminateScope  string
	StatusCode      int
	ResponseHeaders http.Header
	ResponseBody    []byte
}

func strictKimiConfig(t *testing.T, cfg string, schema uint32) (registration, error) {
	t.Helper()
	raw, _ := json.Marshal(lifecycleRequest{ConfigYAML: []byte(cfg), SchemaVersion: schema})
	data, err := handleMethod(pluginabi.MethodPluginReconfigure, raw)
	if err != nil {
		return registration{}, err
	}
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil || !env.OK {
		t.Fatalf("registration envelope rejected: %s / %v", data, err)
	}
	var reg registration
	if err := json.Unmarshal(env.Result, &reg); err != nil {
		t.Fatal(err)
	}
	return reg, nil
}

func strictConfig(t *testing.T, extra string) {
	t.Helper()
	reg, err := strictKimiConfig(t, "enabled: true\nbackend_kimi: true\nmodels: [\"*\"]\ntools: [\"apply_patch\", \"exec\"]\nkimi_agent_message_reject_lossy: true\n"+extra, 16)
	if err != nil || reg.SchemaVersion != 2 {
		t.Fatalf("strict mode not negotiated: %v / %d", err, reg.SchemaVersion)
	}
	t.Cleanup(func() { configureOrphanYAML(t, "enabled: true\n") })
}

func strictRPC(t *testing.T, req pluginapi.RequestInterceptRequest) (v8TerminationTestWire, []byte) {
	t.Helper()
	payload, err := json.Marshal(rpcRequestInterceptRequest{RequestInterceptRequest: req})
	if err != nil {
		t.Fatal(err)
	}
	out, err := handleMethod(pluginabi.MethodRequestInterceptAfter, payload)
	if err != nil {
		t.Fatal(err)
	}
	var e envelope
	if err := json.Unmarshal(out, &e); err != nil || !e.OK {
		t.Fatalf("invalid rpc envelope: %v", err)
	}
	var wire v8TerminationTestWire
	if err := json.Unmarshal(e.Result, &wire); err != nil {
		t.Fatal(err)
	}
	return wire, out
}

func reqAgentParts(parts string) string {
	return `{"model":"kimi-k3.1-pro(max)","input":[{"type":"agent_message","id":"am_synth","author":"worker","recipient":"lead","content":` + parts + `}]}`
}

func TestKimiSemanticGuardNegotiation(t *testing.T) {
	configureOrphanYAML(t, "enabled: true\nkimi_agent_message_content_compat: true\n")
	t.Cleanup(func() { configureOrphanYAML(t, "enabled: true\n") })
	for _, v := range []uint32{0, 1} {
		if _, err := strictKimiConfig(t, "kimi_agent_message_reject_lossy: true\n", v); err != errKimiTerminationSchema {
			t.Fatalf("host schema %d must fail explicitly: %v", v, err)
		}
		if cfg := loadedConfig(); cfg.KimiAgentMessageRejectLossy || !cfg.KimiAgentMessageContentCompat {
			t.Fatalf("failed negotiation changed old config")
		}
	}
	for _, v := range []uint32{2, 16} {
		reg, err := strictKimiConfig(t, "kimi_agent_message_reject_lossy: true\n", v)
		if err != nil || reg.SchemaVersion != 2 || !loadedConfig().KimiAgentMessageRejectLossy {
			t.Fatalf("schema %d not accepted: %v / %d", v, err, reg.SchemaVersion)
		}
	}
	reg, err := strictKimiConfig(t, "enabled: true\n", 1)
	if err != nil || reg.SchemaVersion != 1 || loadedConfig().KimiAgentMessageRejectLossy {
		t.Fatal("legacy schema/config not restored")
	}
}

func TestKimiSemanticGuardBlockedInputs(t *testing.T) {
	strictConfig(t, "kimi_agent_message_content_compat: true\n")
	const secretLooking = "SYNTH_TEST_PRIVATE_PAYLOAD_NOT_A_REAL_SECRET"
	cases := []struct {
		name, body string
		reason     agentGuardReason
	}{
		{"plaintext_in_encrypted", reqAgentParts(`[{"type":"encrypted_content","encrypted_content":"` + secretLooking + `"}]`), guardOpaqueOrPlain},
		{"opaque_in_encrypted", reqAgentParts(`[{"type":"encrypted_content","encrypted_content":"SYNTH_OPAQUE_SENTINEL"}]`), guardOpaqueOrPlain},
		{"claimed_provenance_not_trusted", reqAgentParts(`[{"type":"encrypted_content","encrypted_content":"SYNTH_PLAIN","plaintext":true,"producer_verified":true}]`), guardOpaqueOrPlain},
		{"mixed_header_and_payload", reqAgentParts(`[{"type":"input_text","text":"Message Type: NEW_TASK"},{"type":"encrypted_content","encrypted_content":"SYNTH_PLAIN"}]`), guardOpaqueOrPlain},
		{"contradictory_typed_part", reqAgentParts(`[{"type":"input_text","text":"SYNTH_HEADER","encrypted_content":"SYNTH_PLAIN"}]`), guardOpaqueOrPlain},
		{"file", reqAgentParts(`[{"type":"input_file","file_id":"synthetic"}]`), guardUnsupported},
		{"audio", reqAgentParts(`[{"type":"input_audio","audio":"synthetic"}]`), guardUnsupported},
		{"future", reqAgentParts(`[{"type":"future","value":"synthetic"}]`), guardUnsupported},
		{"extra_text_part_field", reqAgentParts(`[{"type":"input_text","text":"SYNTH","unknown":"other"}]`), guardUnsupported},
		{"null", reqAgentParts(`null`), guardUnsupported},
		{"missing", `{"input":[{"type":"agent_message","id":"synth"}]}`, guardUnsupported},
		{"empty_array", reqAgentParts(`[]`), guardUnsupported},
		{"malformed_text", reqAgentParts(`[{"type":"input_text","text":7}]`), guardUnsupported},
		{"malformed_image", reqAgentParts(`[{"type":"input_image","image_url":" ","detail":"high"}]`), guardUnsupported},
		{"bad_detail", reqAgentParts(`[{"type":"input_image","image_url":"https://example.invalid/a.png","detail":" high "}]`), guardUnsupported},
		{"duplicate_part_type", reqAgentParts(`[{"type":"input_text","type":"encrypted_content","text":"SYNTH","encrypted_content":"SYNTH"}]`), guardUnsupported},
		{"duplicate_input", `{"input":"SYNTH","input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"SYNTH"}]}]}`, guardMalformedInput},
		{"duplicate_item_type", `{"input":[{"type":"message","type":"agent_message","content":"SYNTH"}]}`, guardMalformedInput},
		{"unknown_item_metadata", `{"input":[{"type":"agent_message","producer_verified":true,"content":"SYNTH"}]}`, guardUnsupported},
		{"nonstring_author", `{"input":[{"type":"agent_message","author":99,"content":"SYNTH"}]}`, guardUnsupported},
		{"invalid_json", `{"input":[`, guardMalformedInput},
		{"object_input", `{"input":{"type":"agent_message","content":"SYNTH"}}`, guardMalformedInput},
		{"nonobject_array_item", `{"input":["SYNTH"]}`, guardMalformedInput},
		{"unpaired_surrogate", reqAgentParts(`[{"type":"input_text","text":"\uD800"}]`), guardUnsupported},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				req := k400KimiReq(c.body)
				req.Stream = stream
				wire, raw := strictRPC(t, req)
				if !wire.Terminate || wire.TerminateScope != "request" || wire.StatusCode != 422 || len(wire.Body) != 0 {
					t.Fatalf("must terminate request before body mutation: %#v", wire)
				}
				if wire.ResponseHeaders.Get("Content-Type") != "application/json" || wire.ResponseHeaders.Get("Cache-Control") != "no-store" {
					t.Fatalf("missing response headers")
				}
				if gjson.GetBytes(wire.ResponseBody, "error.code").String() != "kimi_agent_context_not_supported" || gjson.GetBytes(wire.ResponseBody, "error.reason").String() != string(c.reason) {
					t.Fatalf("wrong redacted diagnostic: %s", wire.ResponseBody)
				}
				for _, v := range []string{secretLooking, "SYNTH_PLAIN", "SYNTH_OPAQUE_SENTINEL", "am_synth", "worker", "lead", "example.invalid"} {
					if bytes.Contains(raw, []byte(v)) || bytes.Contains(wire.ResponseBody, []byte(v)) {
						t.Fatalf("diagnostic leaked synthetic payload identifier")
					}
				}
			}
		})
	}
}

func TestKimiSemanticGuardSafeParity(t *testing.T) {
	// Strict mode is independent of the legacy lossy flag B: on its own it
	// accepts explicitly typed schema-valid data, then uses the existing B transform.
	strictConfig(t, "kimi_agent_message_content_compat: false\n")
	cases := []string{
		reqAgentParts(`"  valid plaintext 任務\nexact  "`),
		reqAgentParts(`[{"type":"input_text","text":"  a\n任務  "},{"type":"output_text","text":"result"}]`),
		reqAgentParts(`[{"type":"input_image","image_url":"https://example.invalid/a.png","detail":"original"}]`),
		reqAgentParts(`[{"type":"input_text","text":""}]`),
		// Valid surrogate pair is a legitimate string; escaped backslash is literal.
		reqAgentParts(`[{"type":"input_text","text":"\uD83D\uDE80 \\uD800"}]`),
		`{"model":"kimi-k3.1-pro(max)","input":[{"type":"message","role":"user","content":"plain ordinary input"},{"type":"function_call","call_id":"syn1","name":"echo","arguments":"{}"},{"type":"function_call_output","call_id":"syn1","output":"paired output"}]}`,
		`{"model":"kimi-k3.1-pro(max)","input":"ordinary string"}`,
		`{"model":"kimi-k3.1-pro(max)","input":[{"type":"reasoning","encrypted_content":"SYNTH_OPAQUE_NOT_READ","summary":[]},{"type":"message","role":"user","content":"ordinary"}]}`,
	}
	strictOutputs := make([][]byte, len(cases))
	for i, body := range cases {
		wire, _ := strictRPC(t, k400KimiReq(body))
		if wire.Terminate {
			t.Fatalf("safe input %d terminated", i)
		}
		if wire.Body == nil {
			strictOutputs[i] = []byte(body)
		} else {
			strictOutputs[i] = wire.Body
		}
	}
	if gjson.GetBytes(strictOutputs[0], "input.0.content.1.text").String() != "  valid plaintext 任務\nexact  " {
		t.Fatalf("plain text not byte-preserved logically")
	}
	if gjson.GetBytes(strictOutputs[1], "input.0.content.2.type").String() != "input_text" || gjson.GetBytes(strictOutputs[1], "input.0.content.2.text").String() != "result" {
		t.Fatalf("supported output text not preserved")
	}
	if gjson.GetBytes(strictOutputs[2], "input.0.content.1.image_url").String() != "https://example.invalid/a.png" {
		t.Fatalf("image reference not preserved")
	}
	if !bytes.Equal(strictOutputs[5], []byte(cases[5])) || !bytes.Equal(strictOutputs[6], []byte(cases[6])) || !bytes.Equal(strictOutputs[7], []byte(cases[7])) {
		t.Fatalf("non-agent or reasoning input changed")
	}
	configureOrphanYAML(t, "enabled: true\nbackend_kimi: true\nmodels: [\"*\"]\ntools: [\"apply_patch\", \"exec\"]\nkimi_agent_message_content_compat: true\n")
	for i, body := range cases {
		old := k400EffectiveBody(t, k400KimiReq(body))
		if !bytes.Equal(strictOutputs[i], old) {
			t.Fatalf("safe path %d differs from existing B behavior", i)
		}
	}
}

func TestKimiSemanticGuardScope(t *testing.T) {
	const unsafe = `{"model":"kimi-k3.1-pro(max)","input":[{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"SYNTH"}]}]}`
	cases := []struct {
		name, cfg string
		mutate    func(*pluginapi.RequestInterceptRequest)
	}{
		{"non_kimi", "", func(r *pluginapi.RequestInterceptRequest) {
			r.Model = "gpt-6.1-sol"
			r.RequestedModel = "gpt-6.1-sol"
			r.Body = []byte(strings.ReplaceAll(unsafe, "kimi-k3.1-pro(max)", "gpt-6.1-sol"))
		}},
		{"backend_disabled", "backend_kimi: false\n", nil},
		{"global_disabled", "enabled: false\n", nil},
		{"model_excluded", "models: [\"never-match*\"]\n", nil},
		{"wrong_source", "", func(r *pluginapi.RequestInterceptRequest) { r.SourceFormat = "openai" }},
		{"wrong_destination", "", func(r *pluginapi.RequestInterceptRequest) { r.ToFormat = "claude" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := "backend_kimi: true\nmodels: [\"*\"]\n"
			// Start with defaults and then only one explicit override.
			switch c.name {
			case "backend_disabled":
				base = "backend_kimi: false\n"
			case "global_disabled":
				base = "enabled: false\n"
			case "model_excluded":
				base = "models: [\"never-match*\"]\n"
			}
			req := k400KimiReq(unsafe)
			if c.mutate != nil {
				c.mutate(&req)
			}
			configureOrphanYAML(t, base+"kimi_agent_message_content_compat: true\n")
			old, _ := strictRPC(t, req)
			if _, err := strictKimiConfig(t, base+"kimi_agent_message_content_compat: true\nkimi_agent_message_reject_lossy: true\n", 16); err != nil {
				t.Fatal(err)
			}
			got, _ := strictRPC(t, req)
			if got.Terminate || old.Terminate || !bytes.Equal(got.Body, old.Body) {
				t.Fatalf("non-target scope changed")
			}
			t.Cleanup(func() { configureOrphanYAML(t, "enabled: true\n") })
		})
	}
}

func TestKimiSemanticGuardNoSyntheticDispatch(t *testing.T) {
	strictConfig(t, "")
	// In-process fake dispatcher representing the contract only: real host
	// pluginhost, conductor and New API retry tests remain separately required.
	dispatched := 0
	dispatch := func(req pluginapi.RequestInterceptRequest) int {
		wire, _ := strictRPC(t, req)
		if wire.Terminate {
			return wire.StatusCode
		}
		dispatched++
		return 200
	}
	if got := dispatch(k400KimiReq(reqAgentParts(`[{"type":"encrypted_content","encrypted_content":"SYNTH_PLAIN"}]`))); got != 422 || dispatched != 0 {
		t.Fatal("ambiguous request dispatched")
	}
	if got := dispatch(k400KimiReq(reqAgentParts(`[{"type":"input_text","text":"SYNTH_SAFE"}]`))); got != 200 || dispatched != 1 {
		t.Fatal("safe request did not dispatch exactly once")
	}
}
