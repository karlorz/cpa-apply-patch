package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// kimi_tool_dedup.go implements two-stage Kimi Responses duplicate tool
// declaration protection on k400Scope only:
//   Stage 1 preflight runs AFTER strict .9 422 guard and BEFORE agent-message
//   compat / rewriteRequestBody bridge. It never rewrites history or tools. It
//   validates identity-bearing original containers/wrappers/leaves and requires
//   all leaves sharing one exact uncapped host-emitted collision name to have
//   identical canonical ORIGINAL full objects. Original evidence is carried as
//   immutable canonical bytes into Stage 2.
//   Stage 2 dedup runs AFTER bridge/orphan/reasoning and BEFORE manifest. Winner
//   selection uses host semantic precedence (SourcePriority asc, direct before
//   namespace child within equal priority, then host leaf encounter order) on
//   immutable leaves and precomputes keep masks before any bottom-up array
//   rewrite. It drops only non-surviving leaves whose post-rewrite canonical
//   bytes equal the chosen survivor AND whose emitted name and original bytes
//   match preflight original evidence, preserving survivor raw post-rewrite
//   bytes and array order.
//
// Host source priorities match pinned host 451fa226 internal/util/responses_tools.go
// (responsesToolSourcesFromGetter lines 86-126, responsesToolDescriptorPrecedes
// lines 319-327): root tools priority 0; input additional_tools in input order
// then root additional_tools priority 1; client tool_search_output sources in
// input order priority 2 (never interleaved with declared additional_tools).
// Bare input namespace items are NOT collected as a source by host
// responsesToolSourcesFromGetter; this plugin covers them as a plugin-only
// superset at priority 3 (below all host sources) without claiming host parity
// for that source.
//
// Collision key is ONLY the exact uncapped host-emitted name (host
// responses_tools.go:64-79,143-149,251-294): direct leaves use direct name and
// ignore any root namespace field; namespace children use host
// QualifyResponsesNamespaceToolName. Namespace path/local metadata are never part
// of the collision key. Namespace wrappers are never merged or dropped.
// Nested namespace wrappers inside namespace wrappers are rejected (host
// appendNamespaceChildren at responses_tools.go:251-274 has no nested namespace
// case), never normalized by invention.
//
// Equivalence requires identical canonical bytes decoded with UseNumber (exact
// number spelling so 1 != 1.0), duplicate keys rejected at every depth, lone
// surrogates rejected, trailing data rejected, compared via bytes.Equal (never
// hash-only). Every preflight/dedup/manifest traversal shares explicit depth,
// node, byte, array-element and name-size budgets per pass (each pass allocates a fresh ktdBudget; no cumulative
// request-wide budget is shared or claimed). Conflict or budget failure in
// preflight/dedup returns request-scoped 400 kimi_tool_declaration_conflict with
// constant redacted body via explicit Terminate and nil Go error (never partial
// output). The after-auth manifest hook uses its own bounded diagnostic path
// (never the unbounded legacy walker) and truncates metadata-only output rather
// than blocking a redacted conflict response. Whole-manifest privacy guarantees
// apply structurally to the redacted tool_dedup subobject; the inherited
// top-level top_field_bytes map exposes only schema-shaped root key names
// matching k400SafeKeyRe (at most 64 keys, byte lengths only, never values) and
// is omitted entirely on oversize bodies.

const ktdConflictCode = "kimi_tool_declaration_conflict"

const ktdMaxDepth = 64

const ktdManifestLimit = 256

const ktdMaxBodyBytes = 32 << 20

const ktdMaxCanonicalBytes = 32 << 20

const ktdMaxCanonicalNodes = 300000

const ktdMaxArrayElements = 4096

const ktdMaxTotalArrayElements = 32768

const ktdMaxNameBytes = 2048

const ktdMaxInputItems = 16384

const ktdMaxNameRawBytes = 16384

// Bounded complete diagnostic limits for the after-auth hook emitter.
// Bodies larger than ktdDiagMaxBodyBytes skip every body scan and emit a reduced
// fixed-key diagnostic.
const (
	ktdDiagMaxBodyBytes       = 4 << 20
	ktdDiagMaxInputItems      = 2048
	ktdDiagMaxPartsPerItem    = 128
	ktdDiagMaxTotalParts      = 8192
	ktdDiagMaxIncludeItems    = 256
	ktdDiagMaxTopKeys         = 128
	ktdDiagMaxTopFieldEntries = 64
	ktdDiagMaxTopKeyRawBytes  = 128
	ktdDiagMaxPairHashes      = 512
	ktdDiagMaxPairHashBytes   = 1 << 20
	ktdDiagMaxCallIDRawBytes  = 4096
	ktdDiagMaxTagRawBytes     = 4096
)

var ktdDiagKnownRoles = map[string]bool{
	"user":      true,
	"assistant": true,
	"developer": true,
	"system":    true,
}

// Constant redacted conflict body: no tool names, prompts, arguments, paths,
// hashes, indices or secrets are ever interpolated.
const ktdConflictBody = `{"error":{"message":"Kimi tool declarations contain conflicting or ambiguous definitions for the same tool name.","type":"invalid_request_error","code":"kimi_tool_declaration_conflict","param":"tools"}}`

type ktdToolDedupStats struct {
	Ran     bool
	Changed bool

	Kept     int
	Dropped  int
	Conflict int

	PreflightRan             bool
	PreflightLeaves          int
	PreflightUniqueKeys      int
	PreflightExactDuplicates int
	BudgetExceeded           bool
}

type ktdSeenEntry struct {
	canonPost []byte
	canonOrig []byte
}

type ktdLimitError struct {
	budget bool
	msg    string
}

func (e *ktdLimitError) Error() string { return e.msg }

func ktdBudgetErr(msg string) error { return &ktdLimitError{budget: true, msg: msg} }

func ktdRuleErr(msg string) error { return &ktdLimitError{budget: false, msg: msg} }

func ktdIsBudgetErr(err error) bool {
	var le *ktdLimitError
	if errors.As(err, &le) {
		return le.budget
	}
	return false
}

// ktdBudget bounds one traversal pass. bytes charges raw input object lengths
// (len(raw) passed to ktdCanonicalDecodeBudgeted); canonBytes separately charges
// canonical output bytes produced by ktdAppendCanonical (len(canon)). maxBodyBytes,
// maxInputItems and maxArrElems bound whole-body bytes, input items per pass and
// elements per tool array respectively. Each pass constructs a fresh budget via
// newKtdBudget; budgets are never shared across preflight/dedup/manifest passes,
// so no cumulative request budget is claimed.
type ktdBudget struct {
	maxDepth      int
	maxNodes      int
	maxBytes      int
	maxCanonBytes int
	maxBodyBytes  int
	maxInputItems int
	maxArrElems   int
	maxTotalElem  int
	maxNameBytes  int

	nodes      int
	bytes      int
	canonBytes int
	inputItems int
	arrElems   int
}

func newKtdBudget() *ktdBudget {
	return &ktdBudget{
		maxDepth:      ktdMaxDepth,
		maxNodes:      ktdMaxCanonicalNodes,
		maxBytes:      ktdMaxCanonicalBytes,
		maxCanonBytes: ktdMaxCanonicalBytes,
		maxBodyBytes:  ktdMaxBodyBytes,
		maxInputItems: ktdMaxInputItems,
		maxArrElems:   ktdMaxArrayElements,
		maxTotalElem:  ktdMaxTotalArrayElements,
		maxNameBytes:  ktdMaxNameBytes,
	}
}

func (b *ktdBudget) effectiveMaxBodyBytes() int {
	if b != nil && b.maxBodyBytes > 0 {
		return b.maxBodyBytes
	}
	return ktdMaxBodyBytes
}

func (b *ktdBudget) effectiveMaxInputItems() int {
	if b != nil && b.maxInputItems > 0 {
		return b.maxInputItems
	}
	return ktdMaxInputItems
}

func (b *ktdBudget) effectiveMaxArrElems() int {
	if b != nil && b.maxArrElems > 0 {
		return b.maxArrElems
	}
	return ktdMaxArrayElements
}

func (b *ktdBudget) effectiveMaxTotalElem() int {
	if b != nil && b.maxTotalElem > 0 {
		return b.maxTotalElem
	}
	return ktdMaxTotalArrayElements
}

func ktdConflictTermination() kimiTerminationResponse {
	return kimiTerminationResponse{
		Terminate:       true,
		TerminateScope:  "request",
		StatusCode:      http.StatusBadRequest,
		ResponseHeaders: http.Header{"Content-Type": []string{"application/json"}, "Cache-Control": []string{"no-store"}},
		ResponseBody:    []byte(ktdConflictBody),
	}
}

// safeEmitKimi400Manifest emits the bounded complete hook diagnostic via
// emitKtdBoundedManifest and never calls the unbounded legacy emitter.
// recover() below only recovers a panic on the calling goroutine; it does NOT
// bound CPU time, memory allocations, forward progress, or synchronous stderr
// write completion (a blocked OS pipe consumer can still block write(2)).
// CPU/allocation/retention bounds come from the explicit structural traversal,
// depth, item, node, byte and output-entry limits in emitKtdBoundedManifest and
// ktdToolDedupManifestWithLimit.
func safeEmitKimi400Manifest(req pluginapi.RequestInterceptRequest, preBody, postBody []byte, stats ktdToolDedupStats) {
	defer func() {
		_ = recover()
	}()
	emitKtdBoundedManifest(req, preBody, postBody, stats)
}

func ktdDiagFormatTag(v string) string {
	s := strings.ToLower(strings.TrimSpace(v))
	if s == "" {
		return "__absent__"
	}
	if len(s) > 32 {
		return "__other__"
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return "__other__"
		}
	}
	return s
}

func ktdDiagTagValue(v gjson.Result, allowed map[string]bool) string {
	if v.Type != gjson.String || len(v.Raw) > ktdDiagMaxTagRawBytes {
		if v.Type == gjson.String {
			return "__other__"
		}
		return "__absent__"
	}
	return k400TagOrOther(v.String(), allowed)
}

// emitKtdBoundedManifest builds a complete after-auth diagnostic containing only
// fixed structural keys, allowlisted tag values, counts, booleans, byte sizes and
// SHA256-16 digests. Every JSON walk uses ForEach with explicit visited-element,
// item, part, node/byte and output-entry caps; only bounded values are passed to
// gjson .String() or strings.TrimSpace. Bodies larger than ktdDiagMaxBodyBytes
// (or empty bodies) skip every body traversal and leave only fixed zero/empty
// summaries plus fixed-key tool_dedup metadata.
//
// Privacy boundary: the tool_dedup subobject is structurally redacted (no raw
// names, descriptions, arguments, outputs, call IDs or free-form key names).
// Inherited top-level top_field_bytes intentionally retains schema-shaped root
// key names matching k400SafeKeyRe (at most 64 keys, raw value byte lengths
// only, never values); non-matching key names are counted only in
// top_other_key_count and never emitted as strings. On the oversize/empty skip
// path top_field_bytes is empty, so no user key name is emitted there.
func emitKtdBoundedManifest(req pluginapi.RequestInterceptRequest, preBody, postBody []byte, stats ktdToolDedupStats) {
	preSkip := len(preBody) == 0 || len(preBody) > ktdDiagMaxBodyBytes
	postSkip := len(postBody) == 0 || len(postBody) > ktdDiagMaxBodyBytes

	// Exposed processed counters (topKeysScanned, includeScanned, inputItems and manifest leaf total)
	// plus internal preInSeen scan counter check caps before incrementing; partIdx, itemPartsTotal, arrSeen,
	// inputSeen and ktdBudget fields are internal traversal/budget counters, not exposed counts.
	topFields := map[string]int{}
	otherTopKeys := 0
	topKeysScanned := 0
	topKeysTrunc := false
	topFieldCapHit := false
	includePresent := false
	includeScanned := 0
	includeTrunc := false
	includeHasREnc := false
	maxTokensPresent := false
	inputIsArray := false
	inputItems := 0
	inputItemsTrunc := false
	itemTypeCounts := map[string]int{}
	roleCounts := map[string]int{}
	contentPartCounts := map[string]int{}
	outputPartCounts := map[string]int{}
	partsTrunc := false
	callIDStates := map[string]int{}
	reasoningEncStates := map[string]int{}
	agentMsgPreCount := 0
	agentMsgPreTrunc := false

	callHashes := map[string]bool{}
	outHashes := map[string]bool{}
	pairHashBytes := 0
	pairTrunc := false
	seqHasher := sha256.New()
	itemPartsTotal := 0

	if !postSkip && json.Valid(postBody) {
		postRoot := gjson.ParseBytes(postBody)
		if postRoot.IsObject() {
			postRoot.ForEach(func(key, value gjson.Result) bool {
				if topKeysScanned >= ktdDiagMaxTopKeys {
					topKeysTrunc = true
					return false
				}
				topKeysScanned++
				if len(key.Raw) > ktdDiagMaxTopKeyRawBytes {
					otherTopKeys++
					return true
				}
				ks := key.String()
				if k400SafeKeyRe.MatchString(ks) {
					if _, exists := topFields[ks]; exists {
						return true
					}
					if len(topFields) < ktdDiagMaxTopFieldEntries {
						topFields[ks] = len(value.Raw)
					} else {
						topFieldCapHit = true
					}
				} else {
					otherTopKeys++
				}
				return true
			})

			inc := postRoot.Get("include")
			includePresent = inc.Exists() && inc.Raw != ""
			if inc.IsArray() {
				inc.ForEach(func(_, el gjson.Result) bool {
					if includeScanned >= ktdDiagMaxIncludeItems {
						includeTrunc = true
						return false
					}
					includeScanned++
					if el.Type == gjson.String && len(el.Raw) <= 256 && el.String() == "reasoning.encrypted_content" {
						includeHasREnc = true
					}
					return true
				})
			}
			mt := postRoot.Get("max_output_tokens")
			maxTokensPresent = mt.Exists() && mt.Raw != ""

			inArr := postRoot.Get("input")
			inputIsArray = inArr.IsArray()
			if inArr.IsArray() {
				inArr.ForEach(func(_, item gjson.Result) bool {
					if inputItems >= ktdDiagMaxInputItems {
						inputItemsTrunc = true
						return false
					}
					inputItems++
					itTag := ktdDiagTagValue(item.Get("type"), k400KnownItemTypes)
					itemTypeCounts[itTag]++
					roleTag := ktdDiagTagValue(item.Get("role"), ktdDiagKnownRoles)
					roleCounts[roleTag]++

					if cArr := item.Get("content"); cArr.IsArray() {
						partIdx := 0
						cArr.ForEach(func(_, p gjson.Result) bool {
							partIdx++
							if partIdx > ktdDiagMaxPartsPerItem || itemPartsTotal >= ktdDiagMaxTotalParts {
								partsTrunc = true
								return false
							}
							itemPartsTotal++
							pt := "__nonobject__"
							if p.IsObject() {
								pt = ktdDiagTagValue(p.Get("type"), k400KnownPartTypes)
							}
							contentPartCounts[itTag+"/"+pt]++
							return true
						})
					}
					if oArr := item.Get("output"); oArr.IsArray() {
						partIdx := 0
						oArr.ForEach(func(_, p gjson.Result) bool {
							partIdx++
							if partIdx > ktdDiagMaxPartsPerItem || itemPartsTotal >= ktdDiagMaxTotalParts {
								partsTrunc = true
								return false
							}
							itemPartsTotal++
							pt := "__nonobject__"
							if p.IsObject() {
								pt = ktdDiagTagValue(p.Get("type"), k400KnownPartTypes)
							}
							outputPartCounts[itTag+"/"+pt]++
							return true
						})
					}

					isCall := itTag == "function_call" || itTag == "custom_tool_call"
					isOut := itTag == "function_call_output" || itTag == "custom_tool_call_output"
					if isCall || isOut {
						rawCid := item.Get("call_id")
						cid := ""
						switch {
						case rawCid.Type != gjson.String:
							if rawCid.Raw == "" {
								callIDStates["missing"]++
							} else {
								callIDStates["nonstring"]++
							}
						case len(rawCid.Raw) > ktdDiagMaxCallIDRawBytes:
							callIDStates["oversize"]++
							pairTrunc = true
						default:
							cid = strings.TrimSpace(rawCid.String())
							if cid == "" {
								callIDStates["empty"]++
							} else {
								callIDStates["nonempty"]++
							}
						}
						if cid != "" {
							if pairHashBytes+len(rawCid.Raw) <= ktdDiagMaxPairHashBytes {
								pairHashBytes += len(rawCid.Raw)
								h := k400SumHex([]byte(cid), 16)
								if isCall {
									if _, ok := callHashes[h]; !ok {
										if len(callHashes) < ktdDiagMaxPairHashes {
											callHashes[h] = true
										} else {
											pairTrunc = true
										}
									}
								} else {
									if _, ok := outHashes[h]; !ok {
										if len(outHashes) < ktdDiagMaxPairHashes {
											outHashes[h] = true
										} else {
											pairTrunc = true
										}
									}
								}
								seqHasher.Write([]byte(itTag))
								seqHasher.Write([]byte{0})
								seqHasher.Write([]byte(h))
								seqHasher.Write([]byte{0})
							} else {
								pairTrunc = true
							}
						}
					}
					if itTag == "reasoning" {
						enc := item.Get("encrypted_content")
						switch {
						case !enc.Exists() || enc.Raw == "":
							reasoningEncStates["absent"]++
						case enc.Type == gjson.Null:
							reasoningEncStates["null"]++
						case enc.Type == gjson.String:
							reasoningEncStates["string"]++
						default:
							reasoningEncStates["other"]++
						}
					}
					return true
				})
			}
		}
	}

	if !preSkip && json.Valid(preBody) {
		preRoot := gjson.ParseBytes(preBody)
		if preRoot.IsObject() {
			preIn := preRoot.Get("input")
			if preIn.IsArray() {
				// preInSeen is internal processed pre-input scan count; check cap before counting.
				preInSeen := 0
				preIn.ForEach(func(_, item gjson.Result) bool {
					if preInSeen >= ktdDiagMaxInputItems {
						agentMsgPreTrunc = true
						return false
					}
					preInSeen++
					if item.IsObject() && ktdDiagTagValue(item.Get("type"), k400KnownItemTypes) == "agent_message" {
						agentMsgPreCount++
					}
					return true
				})
			}
		}
	}

	unmatchedOut := 0
	for h := range outHashes {
		if !callHashes[h] {
			unmatchedOut++
		}
	}
	callsWithoutOut := 0
	for h := range callHashes {
		if !outHashes[h] {
			callsWithoutOut++
		}
	}

	tdObj := ktdToolDedupManifestWithLimit(preBody, postBody, []ktdToolDedupStats{stats}, ktdDiagMaxBodyBytes)
	pairingObj := map[string]any{
		"calls_distinct":    len(callHashes),
		"outputs_distinct":  len(outHashes),
		"unmatched_outputs": unmatchedOut,
		"calls_without_out": callsWithoutOut,
		"seq_sha256_16":     hex.EncodeToString(seqHasher.Sum(nil))[:16],
		"pair_truncated":    pairTrunc,
	}
	m := map[string]any{
		"v":                                       1,
		"version":                                 pluginVersion,
		"stage":                                   "after_auth_post_plugin",
		"diagnostic_contract":                     "ktd_bounded_hook_v1",
		"source_format":                           ktdDiagFormatTag(req.SourceFormat),
		"to_format":                               ktdDiagFormatTag(req.ToFormat),
		"stream":                                  req.Stream,
		"pre_bytes":                               len(preBody),
		"post_bytes":                              len(postBody),
		"diag_max_body_bytes":                     ktdDiagMaxBodyBytes,
		"pre_body_scan_skipped":                   preSkip,
		"post_body_scan_skipped":                  postSkip,
		"top_field_bytes":                         topFields,
		"top_other_key_count":                     otherTopKeys,
		"top_keys_scanned":                        topKeysScanned,
		"top_keys_scan_truncated":                 topKeysTrunc,
		"top_field_bytes_capped":                  topFieldCapHit,
		"include_present":                         includePresent,
		"include_scanned":                         includeScanned,
		"include_truncated":                       includeTrunc,
		"include_has_reasoning_encrypted_content": includeHasREnc,
		"max_output_tokens_present":               maxTokensPresent,
		"input_is_array":                          inputIsArray,
		"input_items":                             inputItems,
		"input_items_truncated":                   inputItemsTrunc,
		"item_type_counts":                        itemTypeCounts,
		"role_counts":                             roleCounts,
		"content_part_counts":                     contentPartCounts,
		"output_part_counts":                      outputPartCounts,
		"parts_truncated":                         partsTrunc,
		"call_id_states":                          callIDStates,
		"reasoning_enc_states":                    reasoningEncStates,
		"pairing":                                 pairingObj,
		"agent_message_pre_count":                 agentMsgPreCount,
		"agent_message_pre_truncated":             agentMsgPreTrunc,
		"tool_dedup":                              tdObj,
	}
	if raw, err := json.Marshal(m); err == nil {
		fmt.Fprintf(os.Stderr, "[cpa-apply-patch] kimi400_manifest %s\n", raw)
	}
}

func ktdHexNibble(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	default:
		return -1
	}
}

func ktdHex4(b []byte) (uint32, bool) {
	if len(b) != 4 {
		return 0, false
	}
	var v uint32
	for i := 0; i < 4; i++ {
		n := ktdHexNibble(b[i])
		if n < 0 {
			return 0, false
		}
		v = (v << 4) | uint32(n)
	}
	return v, true
}

// ktdHasLoneSurrogate scans raw JSON string literals for unpaired \uD800-\uDFFF
// escapes that encoding/json would otherwise silently replace with U+FFFD.
// Malformed \u escapes also return true so callers fail closed.
func ktdHasLoneSurrogate(raw []byte) bool {
	i := 0
	for i < len(raw) {
		if raw[i] != '"' {
			i++
			continue
		}
		i++
		for i < len(raw) {
			c := raw[i]
			if c == '"' {
				i++
				break
			}
			if c != '\\' {
				i++
				continue
			}
			if i+1 >= len(raw) {
				return true
			}
			if raw[i+1] != 'u' {
				i += 2
				continue
			}
			if i+6 > len(raw) {
				return true
			}
			code, ok := ktdHex4(raw[i+2 : i+6])
			if !ok {
				return true
			}
			if code >= 0xD800 && code <= 0xDBFF {
				if i+12 > len(raw) || raw[i+6] != '\\' || raw[i+7] != 'u' {
					return true
				}
				low, okLow := ktdHex4(raw[i+8 : i+12])
				if !okLow || low < 0xDC00 || low > 0xDFFF {
					return true
				}
				i += 12
				continue
			}
			if code >= 0xDC00 && code <= 0xDFFF {
				return true
			}
			i += 6
		}
	}
	return false
}

func ktdNextToken(dec *json.Decoder, b *ktdBudget) (json.Token, error) {
	b.nodes++
	if b.nodes > b.maxNodes {
		return nil, ktdBudgetErr("canonical node budget exceeded")
	}
	return dec.Token()
}

func ktdDecodeCanonicalValue(dec *json.Decoder, depth int, b *ktdBudget) (any, error) {
	if depth > b.maxDepth {
		return nil, ktdBudgetErr("canonical depth budget exceeded")
	}
	tok, err := ktdNextToken(dec, b)
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			obj := make(map[string]any)
			for dec.More() {
				kt, errKey := ktdNextToken(dec, b)
				if errKey != nil {
					return nil, errKey
				}
				ks, okKey := kt.(string)
				if !okKey {
					return nil, ktdRuleErr("non-string object key")
				}
				if _, dup := obj[ks]; dup {
					return nil, ktdRuleErr("duplicate object key")
				}
				val, errVal := ktdDecodeCanonicalValue(dec, depth+1, b)
				if errVal != nil {
					return nil, errVal
				}
				obj[ks] = val
			}
			endTok, errEnd := ktdNextToken(dec, b)
			endDelim, okEnd := endTok.(json.Delim)
			if errEnd != nil || !okEnd || endDelim != '}' {
				return nil, ktdRuleErr("invalid object close")
			}
			return obj, nil
		case '[':
			arr := make([]any, 0)
			for dec.More() {
				val, errVal := ktdDecodeCanonicalValue(dec, depth+1, b)
				if errVal != nil {
					return nil, errVal
				}
				arr = append(arr, val)
			}
			endTok, errEnd := ktdNextToken(dec, b)
			endDelim, okEnd := endTok.(json.Delim)
			if errEnd != nil || !okEnd || endDelim != ']' {
				return nil, ktdRuleErr("invalid array close")
			}
			return arr, nil
		default:
			return nil, ktdRuleErr("unexpected delimiter")
		}
	case string:
		if !utf8.ValidString(v) {
			return nil, ktdRuleErr("invalid utf8 string")
		}
		return v, nil
	case json.Number:
		if v.String() == "" {
			return nil, ktdRuleErr("empty number literal")
		}
		return v, nil
	case bool:
		return v, nil
	case nil:
		return nil, nil
	default:
		return nil, ktdRuleErr("unsupported JSON token")
	}
}

// ktdAppendCanonical emits compact sorted-key JSON. json.Number literals are
// emitted verbatim (no float conversion), so 1 and 1.0 never become equal.
func ktdAppendCanonical(dst []byte, v any) ([]byte, error) {
	switch val := v.(type) {
	case nil:
		return append(dst, "null"...), nil
	case bool:
		if val {
			return append(dst, "true"...), nil
		}
		return append(dst, "false"...), nil
	case json.Number:
		s := val.String()
		if s == "" {
			return nil, errors.New("empty number literal")
		}
		return append(dst, s...), nil
	case string:
		b, err := json.Marshal(val)
		if err != nil {
			return nil, err
		}
		return append(dst, b...), nil
	case []any:
		dst = append(dst, '[')
		for i, elem := range val {
			if i > 0 {
				dst = append(dst, ',')
			}
			next, err := ktdAppendCanonical(dst, elem)
			if err != nil {
				return nil, err
			}
			dst = next
		}
		return append(dst, ']'), nil
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		dst = append(dst, '{')
		for i, k := range keys {
			if i > 0 {
				dst = append(dst, ',')
			}
			kb, errKey := json.Marshal(k)
			if errKey != nil {
				return nil, errKey
			}
			dst = append(dst, kb...)
			dst = append(dst, ':')
			next, errVal := ktdAppendCanonical(dst, val[k])
			if errVal != nil {
				return nil, errVal
			}
			dst = next
		}
		return append(dst, '}'), nil
	default:
		return nil, errors.New("unsupported canonical value")
	}
}

// ktdCanonicalDecodeBudgeted strictly decodes one JSON object with UseNumber,
// rejecting duplicate keys at every depth, lone surrogates and trailing data,
// and returns both decoded map and sorted canonical full-object bytes.
func ktdCanonicalDecodeBudgeted(raw []byte, b *ktdBudget) (map[string]any, []byte, error) {
	b.bytes += len(raw)
	if b.bytes > b.maxBytes {
		return nil, nil, ktdBudgetErr("canonical byte budget exceeded")
	}
	if len(raw) == 0 || !utf8.Valid(raw) {
		return nil, nil, ktdRuleErr("invalid utf8 json")
	}
	if ktdHasLoneSurrogate(raw) {
		return nil, nil, ktdRuleErr("lone surrogate escape")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := ktdDecodeCanonicalValue(dec, 0, b)
	if err != nil {
		return nil, nil, err
	}
	if _, errTrail := dec.Token(); errTrail != io.EOF {
		return nil, nil, ktdRuleErr("trailing data after object")
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, nil, ktdRuleErr("value is not an object")
	}
	canon, errCanon := ktdAppendCanonical(make([]byte, 0, len(raw)), v)
	if errCanon != nil {
		return nil, nil, ktdRuleErr("canonical encode failed")
	}
	b.canonBytes += len(canon)
	if b.maxCanonBytes > 0 && b.canonBytes > b.maxCanonBytes {
		return nil, nil, ktdBudgetErr("canonical output byte budget exceeded")
	}
	return m, canon, nil
}

func ktdCanonicalObject(raw []byte) ([]byte, error) {
	_, canon, err := ktdCanonicalDecodeBudgeted(raw, newKtdBudget())
	return canon, err
}

// ktdQualifyNamespaceToolName mirrors host451fa226 internal/util/responses_tools.go
// QualifyResponsesNamespaceToolName (lines 64-79, uncapped, never 64-char chat naming).
func ktdQualifyNamespaceToolName(namespaceName, childName string) string {
	childName = strings.TrimSpace(childName)
	namespaceName = strings.TrimSpace(namespaceName)
	if childName == "" || namespaceName == "" || strings.HasPrefix(childName, "mcp__") {
		return childName
	}
	if childName == namespaceName || strings.HasPrefix(childName, namespaceName+"__") {
		return childName
	}
	if strings.HasSuffix(namespaceName, "__") {
		return namespaceName + childName
	}
	return namespaceName + "__" + childName
}

func ktdIsLeafToolType(tType string) bool {
	return tType == "" || tType == "function" || tType == "custom"
}

func ktdOptionalStringField(m map[string]any, key string) (string, error) {
	v, ok := m[key]
	if !ok || v == nil {
		return "", nil
	}
	s, isStr := v.(string)
	if !isStr {
		return "", ktdRuleErr("identity field is not a string")
	}
	return s, nil
}

func ktdValidateLeafFields(m map[string]any, b *ktdBudget) (string, error) {
	nameStr, err := ktdOptionalStringField(m, "name")
	if err != nil {
		return "", err
	}
	if len(nameStr) > b.maxNameBytes {
		return "", ktdBudgetErr("tool name size budget exceeded")
	}
	if _, err := ktdOptionalStringField(m, "namespace"); err != nil {
		return "", err
	}
	fnNameStr := ""
	if fv, ok := m["function"]; ok && fv != nil {
		fm, isMap := fv.(map[string]any)
		if !isMap {
			return "", ktdRuleErr("function field is not an object")
		}
		fnNameStr, err = ktdOptionalStringField(fm, "name")
		if err != nil {
			return "", err
		}
		if len(fnNameStr) > b.maxNameBytes {
			return "", ktdBudgetErr("function name size budget exceeded")
		}
	}
	localName := strings.TrimSpace(nameStr)
	if localName == "" {
		localName = strings.TrimSpace(fnNameStr)
	}
	if sv, ok := m["strict"]; ok && sv != nil {
		if _, isBool := sv.(bool); !isBool {
			return "", ktdRuleErr("strict field is not a boolean")
		}
	}
	if fv, ok := m["format"]; ok && fv != nil {
		fm, isMap := fv.(map[string]any)
		if !isMap {
			return "", ktdRuleErr("format field is not an object")
		}
		if _, err := ktdOptionalStringField(fm, "type"); err != nil {
			return "", err
		}
	}
	if pv, ok := m["parameters"]; ok && pv != nil {
		if _, isMap := pv.(map[string]any); !isMap {
			return "", ktdRuleErr("parameters field is not an object")
		}
	}
	return localName, nil
}

// ktdValidateNamespaceWrapperMap validates wrapper name, child-array container
// types and child selection (host responses_tools.go:252-258 tools-first else
// children), and bounds namespace name size.
func ktdValidateNamespaceWrapperMap(m map[string]any, b *ktdBudget) (string, string, error) {
	nsRaw, err := ktdOptionalStringField(m, "name")
	if err != nil {
		return "", "", err
	}
	nsName := strings.TrimSpace(nsRaw)
	if nsName == "" {
		return "", "", ktdRuleErr("namespace wrapper missing name")
	}
	if len(nsRaw) > b.maxNameBytes || len(nsName) > b.maxNameBytes {
		return "", "", ktdBudgetErr("namespace name size budget exceeded")
	}
	if tv, ok := m["tools"]; ok && tv != nil {
		if _, isArr := tv.([]any); !isArr {
			return "", "", ktdRuleErr("namespace tools field is not an array")
		}
	}
	if cv, ok := m["children"]; ok && cv != nil {
		if _, isArr := cv.([]any); !isArr {
			return "", "", ktdRuleErr("namespace children field is not an array")
		}
	}
	childKey := ""
	if tv, ok := m["tools"]; ok && tv != nil {
		childKey = "tools"
	} else if cv, ok := m["children"]; ok && cv != nil {
		childKey = "children"
	}
	return nsName, childKey, nil
}

func ktdValidateRootToolContainers(body []byte, b *ktdBudget) (gjson.Result, error) {
	if len(body) > b.effectiveMaxBodyBytes() {
		return gjson.Result{}, ktdBudgetErr("request body size budget exceeded")
	}
	if len(body) == 0 || !utf8.Valid(body) || !json.Valid(body) {
		return gjson.Result{}, ktdRuleErr("invalid request JSON")
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return gjson.Result{}, ktdRuleErr("request root is not an object")
	}
	counts := map[string]int{}
	var containerErr error
	root.ForEach(func(key, value gjson.Result) bool {
		k := key.String()
		switch k {
		case "tools", "additional_tools", "input":
			counts[k]++
			if counts[k] > 1 {
				containerErr = ktdRuleErr("duplicate root tool container key")
				return false
			}
		}
		if k == "tools" || k == "additional_tools" {
			if value.Exists() && value.Type != gjson.Null && !value.IsArray() {
				containerErr = ktdRuleErr("root tool container is not an array")
				return false
			}
		}
		return true
	})
	if containerErr != nil {
		return gjson.Result{}, containerErr
	}
	return root, nil
}

type ktdScannedElem struct {
	index       int
	isLeaf      bool
	direct      bool
	srcPriority int
	order       int
	localName   string
	emittedName string
	canon       []byte
}

type ktdArrayJob struct {
	path  string
	elems []ktdScannedElem
}

type ktdSourceSpec struct {
	arr     gjson.Result
	path    string
	nsChain []string
	pri     int
}

// ktdScanToolArrays validates all covered identity-bearing containers,
// namespace wrappers and leaves. Element order / encounter rank (order) is
// assigned in semantic source pre-order (matching host Order assignment at
// responses_tools.go:247) and is independent of the returned job order.
// Returned jobs remain in bottom-up post-order per array (child arrays before
// parent arrays) so sjson array rewrites never invalidate parent indices.
//
// Source ranking (host responsesToolSourcesFromGetter :86-126):
//   priority 0: root tools
//   priority 1: input additional_tools in input order, then root additional_tools
//   priority 2: client tool_search_output .tools in input order (never interleaved
//               with declared additional_tools)
//   priority 3: plugin-only superset of bare input namespace wrappers. Host
//               responsesToolSourcesFromGetter does NOT collect input namespace
//               items as a source; this plugin covers them below host sources.
func ktdScanToolArrays(body []byte, b *ktdBudget) ([]ktdArrayJob, error) {
	if b == nil {
		b = newKtdBudget()
	}
	root, err := ktdValidateRootToolContainers(body, b)
	if err != nil {
		return nil, err
	}

	maxArrElems := b.effectiveMaxArrElems()
	maxTotalElem := b.effectiveMaxTotalElem()
	maxInputItems := b.effectiveMaxInputItems()
	encounterSeq := 0

	var visitArray func(arr gjson.Result, path string, nsChain []string, pri int) ([]ktdArrayJob, error)
	visitArray = func(arr gjson.Result, path string, nsChain []string, pri int) ([]ktdArrayJob, error) {
		if !arr.Exists() || arr.Type == gjson.Null {
			return nil, nil
		}
		if !arr.IsArray() {
			return nil, ktdRuleErr("covered tool array is not an array")
		}
		elements := make([]gjson.Result, 0)
		arrSeen := 0
		arrTooBig := false
		arr.ForEach(func(_, el gjson.Result) bool {
			arrSeen++
			if arrSeen > maxArrElems {
				arrTooBig = true
				return false
			}
			elements = append(elements, el)
			return true
		})
		if arrTooBig {
			return nil, ktdBudgetErr("tool array element budget exceeded")
		}
		b.arrElems += len(elements)
		if b.arrElems > maxTotalElem {
			return nil, ktdBudgetErr("total tool array element budget exceeded")
		}

		ownJob := ktdArrayJob{path: path, elems: make([]ktdScannedElem, 0, len(elements))}
		subJobs := make([]ktdArrayJob, 0)

		for i, el := range elements {
			elRaw := el.Raw
			trimmed := strings.TrimLeft(elRaw, " \t\r\n")
			if trimmed == "" || trimmed[0] != '{' {
				return nil, ktdRuleErr("tool array element is not an object")
			}
			m, canon, errDec := ktdCanonicalDecodeBudgeted([]byte(elRaw), b)
			if errDec != nil {
				return nil, errDec
			}
			tType, errType := ktdOptionalStringField(m, "type")
			if errType != nil {
				return nil, errType
			}
			tType = strings.TrimSpace(tType)

			switch {
			case tType == "namespace":
				if len(nsChain) > 0 {
					return nil, ktdRuleErr("nested namespace wrapper exceeds host semantics")
				}
				nsName, childKey, errWrap := ktdValidateNamespaceWrapperMap(m, b)
				if errWrap != nil {
					return nil, errWrap
				}
				ownJob.elems = append(ownJob.elems, ktdScannedElem{index: i, isLeaf: false, srcPriority: pri})
				if childKey != "" {
					subPath := path + "." + strconv.Itoa(i) + "." + childKey
					sub, errSub := visitArray(el.Get(childKey), subPath, []string{nsName}, pri)
					if errSub != nil {
						return nil, errSub
					}
					subJobs = append(subJobs, sub...)
				}
			case ktdIsLeafToolType(tType):
				localName, errLeaf := ktdValidateLeafFields(m, b)
				if errLeaf != nil {
					return nil, errLeaf
				}
				emittedName := localName
				if len(nsChain) == 1 {
					emittedName = ktdQualifyNamespaceToolName(nsChain[0], localName)
				}
				if len(emittedName) > b.maxNameBytes {
					return nil, ktdBudgetErr("emitted tool name size budget exceeded")
				}
				isLeaf := localName != ""
				ord := 0
				if isLeaf {
					ord = encounterSeq
					encounterSeq++
				}
				ownJob.elems = append(ownJob.elems, ktdScannedElem{
					index:       i,
					isLeaf:      isLeaf,
					direct:      isLeaf && len(nsChain) == 0,
					srcPriority: pri,
					order:       ord,
					localName:   localName,
					emittedName: emittedName,
					canon:       canon,
				})
			default:
				// Non-leaf non-namespace tools (web_search, tool_search, etc.) are
				// validated structurally and never merged or dropped.
				if _, errName := ktdOptionalStringField(m, "name"); errName != nil {
					return nil, errName
				}
				ownJob.elems = append(ownJob.elems, ktdScannedElem{index: i, isLeaf: false, srcPriority: pri})
			}
		}

		out := make([]ktdArrayJob, 0, len(subJobs)+1)
		out = append(out, subJobs...)
		out = append(out, ownJob)
		return out, nil
	}

	inAddSources := make([]ktdSourceSpec, 0)
	inSearchSources := make([]ktdSourceSpec, 0)
	inNamespaceSources := make([]ktdSourceSpec, 0)

	input := root.Get("input")
	if input.Exists() && input.IsArray() {
		inputSeen := 0
		inputTooBig := false
		var inputScanErr error
		input.ForEach(func(_, item gjson.Result) bool {
			inputSeen++
			b.inputItems++
			if inputSeen > maxInputItems || b.inputItems > maxInputItems {
				inputTooBig = true
				return false
			}
			if !item.IsObject() {
				return true
			}
			tField := item.Get("type")
			if tField.Type != gjson.String {
				return true
			}
			if len(tField.Raw) > ktdMaxNameRawBytes {
				inputScanErr = ktdBudgetErr("input item type size budget exceeded")
				return false
			}
			base := "input." + strconv.Itoa(inputSeen-1)
			switch tField.String() {
			case "additional_tools":
				if _, _, errItem := ktdCanonicalDecodeBudgeted([]byte(item.Raw), b); errItem != nil {
					inputScanErr = errItem
					return false
				}
				inAddSources = append(inAddSources, ktdSourceSpec{arr: item.Get("tools"), path: base + ".tools", pri: 1})
			case "namespace":
				m, _, errItem := ktdCanonicalDecodeBudgeted([]byte(item.Raw), b)
				if errItem != nil {
					inputScanErr = errItem
					return false
				}
				nsName, childKey, errWrap := ktdValidateNamespaceWrapperMap(m, b)
				if errWrap != nil {
					inputScanErr = errWrap
					return false
				}
				if childKey != "" {
					inNamespaceSources = append(inNamespaceSources, ktdSourceSpec{
						arr:     item.Get(childKey),
						path:    base + "." + childKey,
						nsChain: []string{nsName},
						pri:     3,
					})
				}
			case "tool_search_output":
				m, _, errItem := ktdCanonicalDecodeBudgeted([]byte(item.Raw), b)
				if errItem != nil {
					inputScanErr = errItem
					return false
				}
				execField, errExec := ktdOptionalStringField(m, "execution")
				if errExec != nil {
					inputScanErr = errExec
					return false
				}
				execTrim := strings.TrimSpace(execField)
				if execTrim != "" && execTrim != "client" {
					return true
				}
				inSearchSources = append(inSearchSources, ktdSourceSpec{arr: item.Get("tools"), path: base + ".tools", pri: 2})
			}
			return true
		})
		if inputTooBig {
			return nil, ktdBudgetErr("input item budget exceeded")
		}
		if inputScanErr != nil {
			return nil, inputScanErr
		}
	}

	sources := make([]ktdSourceSpec, 0, 3+len(inAddSources)+len(inSearchSources)+len(inNamespaceSources))
	sources = append(sources, ktdSourceSpec{arr: root.Get("tools"), path: "tools", pri: 0})
	sources = append(sources, inAddSources...)
	sources = append(sources, ktdSourceSpec{arr: root.Get("additional_tools"), path: "additional_tools", pri: 1})
	sources = append(sources, inSearchSources...)
	sources = append(sources, inNamespaceSources...)

	jobs := make([]ktdArrayJob, 0)
	for _, s := range sources {
		sub, errSub := visitArray(s.arr, s.path, s.nsChain, s.pri)
		if errSub != nil {
			return nil, errSub
		}
		jobs = append(jobs, sub...)
	}
	return jobs, nil
}

// preflightKimiToolDeclarations runs Stage 1 on original body before any bridge
// or history rewrite. Returns immutable original canonical evidence keyed ONLY
// by exact uncapped host-emitted collision name.
func preflightKimiToolDeclarations(origBody []byte) (map[string][]byte, ktdToolDedupStats, *kimiTerminationResponse) {
	return preflightKimiToolDeclarationsWithBudget(origBody, newKtdBudget())
}

func preflightKimiToolDeclarationsWithBudget(origBody []byte, b *ktdBudget) (map[string][]byte, ktdToolDedupStats, *kimiTerminationResponse) {
	var stats ktdToolDedupStats
	stats.PreflightRan = true
	stats.Ran = true

	jobs, err := ktdScanToolArrays(origBody, b)
	if err != nil {
		stats.Conflict = 1
		stats.BudgetExceeded = ktdIsBudgetErr(err)
		t := ktdConflictTermination()
		return nil, stats, &t
	}

	origMap := make(map[string][]byte)
	for _, job := range jobs {
		for _, el := range job.elems {
			if !el.isLeaf {
				continue
			}
			stats.PreflightLeaves++
			if prevCanon, exists := origMap[el.emittedName]; exists {
				if !bytes.Equal(prevCanon, el.canon) {
					stats.Conflict = 1
					stats.Changed = false
					stats.Kept = 0
					stats.Dropped = 0
					t := ktdConflictTermination()
					return nil, stats, &t
				}
				stats.PreflightExactDuplicates++
				continue
			}
			origMap[el.emittedName] = el.canon
		}
	}
	stats.PreflightUniqueKeys = len(origMap)
	return origMap, stats, nil
}

// dedupKimiToolDeclarations runs Stage 2 on post-bridge/post-rewrite body before
// manifest. When origMap is non-nil (production path passes preflight evidence),
// every leaf emitted name must exist in original evidence and duplicate pairs
// must match both post-rewrite and original canonical bytes. Nil origMap is used
// only by standalone Stage 2 unit helpers.
func dedupKimiToolDeclarations(body []byte, origEvidence ...map[string][]byte) ([]byte, bool, *kimiTerminationResponse, ktdToolDedupStats) {
	var origMap map[string][]byte
	if len(origEvidence) > 0 {
		origMap = origEvidence[0]
	}
	return dedupKimiToolDeclarationsWithBudget(body, origMap, newKtdBudget())
}

func dedupKimiToolDeclarationsWithBudget(body []byte, origMap map[string][]byte, b *ktdBudget) ([]byte, bool, *kimiTerminationResponse, ktdToolDedupStats) {
	var stats ktdToolDedupStats
	stats.Ran = true

	jobs, err := ktdScanToolArrays(body, b)
	if err != nil {
		stats.Conflict = 1
		stats.BudgetExceeded = ktdIsBudgetErr(err)
		t := ktdConflictTermination()
		return body, false, &t, stats
	}

	failConflict := func(budgetFail bool) ([]byte, bool, *kimiTerminationResponse, ktdToolDedupStats) {
		stats.Conflict = 1
		stats.Changed = false
		stats.Kept = 0
		stats.Dropped = 0
		stats.BudgetExceeded = stats.BudgetExceeded || budgetFail
		t := ktdConflictTermination()
		return body, false, &t, stats
	}

	// Pass 1: semantic winner selection and original/postflight equivalence checks
	// over immutable leaves using host precedence (SourcePriority, Direct, Order).
	// No array mutation happens here.
	type ktdLeafRef struct {
		jobIdx      int
		elemIdx     int
		srcPriority int
		direct      bool
		order       int
	}
	keepMask := make([][]bool, len(jobs))
	leaves := make([]ktdLeafRef, 0)
	for ji, job := range jobs {
		keepMask[ji] = make([]bool, len(job.elems))
		for ei := range keepMask[ji] {
			keepMask[ji][ei] = true
		}
		for ei, el := range job.elems {
			if el.isLeaf {
				leaves = append(leaves, ktdLeafRef{
					jobIdx:      ji,
					elemIdx:     ei,
					srcPriority: el.srcPriority,
					direct:      el.direct,
					order:       el.order,
				})
			}
		}
	}
	sort.Slice(leaves, func(i, j int) bool {
		a, c := leaves[i], leaves[j]
		if a.srcPriority != c.srcPriority {
			return a.srcPriority < c.srcPriority
		}
		if a.direct != c.direct {
			return a.direct
		}
		return a.order < c.order
	})

	seen := make(map[string]ktdSeenEntry)
	keptCount := 0
	droppedCount := 0
	for _, lr := range leaves {
		ji, ei := lr.jobIdx, lr.elemIdx
		ce := jobs[ji].elems[ei]
		var origForKey []byte
		if origMap != nil {
			oc, okOrig := origMap[ce.emittedName]
			if !okOrig {
				return failConflict(false)
			}
			origForKey = oc
		}
		prev, exists := seen[ce.emittedName]
		if !exists {
			seen[ce.emittedName] = ktdSeenEntry{canonPost: ce.canon, canonOrig: origForKey}
			keptCount++
			continue
		}
		if !bytes.Equal(prev.canonPost, ce.canon) {
			return failConflict(false)
		}
		if origMap != nil && !bytes.Equal(prev.canonOrig, origForKey) {
			return failConflict(false)
		}
		keepMask[ji][ei] = false
		droppedCount++
	}
	if keptCount+droppedCount != len(leaves) {
		return failConflict(false)
	}

	// Pass 2: bottom-up array mutation only. Parent jobs are rewritten after
	// child jobs, so curElems indices match the pre-rewrite scanned indices.
	work := body
	changed := false
	for ji, job := range jobs {
		droppedHere := 0
		for _, keep := range keepMask[ji] {
			if !keep {
				droppedHere++
			}
		}
		if droppedHere == 0 {
			continue
		}
		curArr := gjson.GetBytes(work, job.path)
		if !curArr.Exists() || !curArr.IsArray() {
			return failConflict(false)
		}
		curElems := curArr.Array()
		if len(curElems) != len(job.elems) {
			return failConflict(false)
		}
		survivorRaws := make([][]byte, 0, len(curElems))
		for i, keep := range keepMask[ji] {
			if keep {
				survivorRaws = append(survivorRaws, []byte(curElems[i].Raw))
			}
		}
		if len(survivorRaws) != len(curElems)-droppedHere {
			return failConflict(false)
		}
		nextWork, errSet := sjson.SetRawBytes(work, job.path, ktdJoinRawArray(survivorRaws))
		if errSet != nil {
			return failConflict(false)
		}
		work = nextWork
		changed = true
	}

	stats.Kept = keptCount
	stats.Dropped = droppedCount
	stats.Changed = changed
	return work, changed, nil, stats
}

func ktdJoinRawArray(items [][]byte) []byte {
	if len(items) == 0 {
		return []byte("[]")
	}
	out := make([]byte, 0, 2+len(items)*16)
	out = append(out, '[')
	for i, raw := range items {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, raw...)
	}
	return append(out, ']')
}

// ktdCollectManifestLeavesBudgeted walks tool leaves with explicit budgets and
// records only fixed-literal paths, numeric indices, canonical_ok and digests.
// Every array walk uses ForEach with explicit element, input-item, node and byte
// caps so neither traversal work nor retained slices can grow unbounded. Never
// returns raw names/descriptions/args and never blocks conflict responses.
func ktdCollectManifestLeavesBudgeted(body []byte, budgets ...*ktdBudget) (entries []map[string]any, total int, truncated bool, budgetExceeded bool) {
	entries = make([]map[string]any, 0)
	mb := newKtdBudget()
	if len(budgets) > 0 && budgets[0] != nil {
		mb = budgets[0]
	}
	maxBody := mb.effectiveMaxBodyBytes()
	if len(body) == 0 || len(body) > maxBody || !utf8.Valid(body) || !json.Valid(body) {
		return entries, 0, len(body) > maxBody, len(body) > maxBody
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return entries, 0, false, false
	}

	maxWalkNodes := mb.maxNodes
	if maxWalkNodes <= 0 {
		maxWalkNodes = ktdMaxCanonicalNodes
	}
	maxWalkBytes := mb.maxBytes
	if maxWalkBytes <= 0 {
		maxWalkBytes = ktdMaxCanonicalBytes
	}
	maxInputItems := mb.effectiveMaxInputItems()
	maxArrElems := mb.effectiveMaxArrElems()
	maxTotalElem := mb.effectiveMaxTotalElem()
	maxNameBytes := mb.maxNameBytes
	if maxNameBytes <= 0 {
		maxNameBytes = ktdMaxNameBytes
	}

	decodeB := *mb
	if decodeB.maxNodes <= 0 {
		decodeB.maxNodes = ktdMaxCanonicalNodes
	}
	if decodeB.maxBytes <= 0 {
		decodeB.maxBytes = ktdMaxCanonicalBytes
	}
	if decodeB.maxCanonBytes <= 0 {
		decodeB.maxCanonBytes = ktdMaxCanonicalBytes
	}
	if decodeB.maxDepth <= 0 {
		decodeB.maxDepth = ktdMaxDepth
	}
	if decodeB.maxNameBytes <= 0 {
		decodeB.maxNameBytes = ktdMaxNameBytes
	}

	walkNodes := 0
	walkRawBytes := 0
	stopBudget := func() bool {
		budgetExceeded = true
		truncated = true
		return false
	}

	var walkArray func(arr gjson.Result, path string, nsChain []string, depth int)
	walkArray = func(arr gjson.Result, path string, nsChain []string, depth int) {
		if budgetExceeded || !arr.Exists() || !arr.IsArray() {
			return
		}
		if depth > 4 {
			stopBudget()
			return
		}
		arrSeen := 0
		arr.ForEach(func(_, el gjson.Result) bool {
			i := arrSeen
			arrSeen++
			if arrSeen > maxArrElems {
				return stopBudget()
			}
			walkNodes++
			walkRawBytes += len(el.Raw)
			if walkNodes > maxWalkNodes || walkRawBytes > maxWalkBytes {
				return stopBudget()
			}
			trimmed := strings.TrimLeft(el.Raw, " \t\r\n")
			if trimmed == "" || trimmed[0] != '{' {
				return true
			}
			tRaw := el.Get("type")
			tType := ""
			if tRaw.Type == gjson.String {
				if len(tRaw.Raw) > ktdMaxNameRawBytes {
					return stopBudget()
				}
				tType = strings.TrimSpace(tRaw.String())
			}
			if tType == "namespace" {
				if len(nsChain) > 0 {
					// Nested namespace wrappers are outside host descriptor semantics.
					return true
				}
				nsRaw := el.Get("name")
				nsName := ""
				if nsRaw.Type == gjson.String {
					if len(nsRaw.Raw) > ktdMaxNameRawBytes {
						return stopBudget()
					}
					nsName = strings.TrimSpace(nsRaw.String())
				}
				childArr := el.Get("tools")
				childKey := "tools"
				if !childArr.IsArray() {
					childArr = el.Get("children")
					childKey = "children"
				}
				base := path + "." + strconv.Itoa(i)
				walkArray(childArr, base+"."+childKey, []string{nsName}, depth+1)
				return !budgetExceeded
			}
			if !ktdIsLeafToolType(tType) {
				return true
			}
			nameVal := el.Get("name")
			fnNameVal := el.Get("function.name")
			if (nameVal.Type == gjson.String && len(nameVal.Raw) > ktdMaxNameRawBytes) ||
				(fnNameVal.Type == gjson.String && len(fnNameVal.Raw) > ktdMaxNameRawBytes) {
				return stopBudget()
			}
			nameStr := ""
			if nameVal.Type == gjson.String {
				nameStr = strings.TrimSpace(nameVal.String())
			}
			if nameStr == "" && fnNameVal.Type == gjson.String {
				nameStr = strings.TrimSpace(fnNameVal.String())
			}
			if nameStr == "" {
				return true
			}
			emittedName := nameStr
			if len(nsChain) == 1 {
				emittedName = ktdQualifyNamespaceToolName(nsChain[0], nameStr)
			}
			if len(emittedName) > maxNameBytes {
				return stopBudget()
			}
			// Leaf total counts accepted leaves only; lookahead at maxTotalElem flags budget without counting.
			if total >= maxTotalElem {
				return stopBudget()
			}
			total++
			if len(entries) >= ktdManifestLimit {
				truncated = true
				return true
			}
			_, bCanon, errB := ktdCanonicalDecodeBudgeted([]byte(el.Raw), &decodeB)
			if errB != nil && ktdIsBudgetErr(errB) {
				return stopBudget()
			}
			canonicalOK := errB == nil
			digestSrc := []byte(el.Raw)
			if canonicalOK {
				digestSrc = bCanon
			}
			entries = append(entries, map[string]any{
				"path":                     path,
				"index":                    i,
				"canonical_ok":             canonicalOK,
				"qualified_name_sha256_16": k400SumHex([]byte(emittedName), 16),
				"definition_sha256_16":     k400SumHex(digestSrc, 16),
			})
			return true
		})
	}

	walkArray(root.Get("tools"), "tools", nil, 1)
	walkArray(root.Get("additional_tools"), "additional_tools", nil, 1)
	input := root.Get("input")
	if !budgetExceeded && input.Exists() && input.IsArray() {
		inputSeen := 0
		input.ForEach(func(_, item gjson.Result) bool {
			inputSeen++
			walkNodes++
			walkRawBytes += len(item.Raw)
			if inputSeen > maxInputItems || walkNodes > maxWalkNodes || walkRawBytes > maxWalkBytes {
				return stopBudget()
			}
			if !item.IsObject() {
				return true
			}
			tRaw := item.Get("type")
			if tRaw.Type != gjson.String {
				return true
			}
			if len(tRaw.Raw) > ktdMaxNameRawBytes {
				return stopBudget()
			}
			base := "input." + strconv.Itoa(inputSeen-1)
			switch tRaw.String() {
			case "additional_tools":
				walkArray(item.Get("tools"), base+".tools", nil, 1)
			case "namespace":
				nsRaw := item.Get("name")
				nsName := ""
				if nsRaw.Type == gjson.String {
					if len(nsRaw.Raw) > ktdMaxNameRawBytes {
						return stopBudget()
					}
					nsName = strings.TrimSpace(nsRaw.String())
				}
				childArr := item.Get("tools")
				childKey := "tools"
				if !childArr.IsArray() {
					childArr = item.Get("children")
					childKey = "children"
				}
				walkArray(childArr, base+"."+childKey, []string{nsName}, 1)
			case "tool_search_output":
				walkArray(item.Get("tools"), base+".tools", nil, 1)
			}
			return !budgetExceeded
		})
	}
	return entries, total, truncated || len(entries) < total, budgetExceeded
}

func ktdToolDedupManifest(preOriginalBody, postBody []byte, extra []ktdToolDedupStats) map[string]any {
	return ktdToolDedupManifestWithLimit(preOriginalBody, postBody, extra, ktdMaxBodyBytes)
}

// ktdToolDedupManifestWithLimit builds the exact 19-key tool_dedup subobject.
// preOriginalBody and postBody each receive an independent fresh manifest
// budget bounded by maxBodyBytes (plus node/byte/element caps from newKtdBudget);
// per-side budgets are not shared or pooled. recover() only handles panics on
// this goroutine and falls back to an empty 19-key object; budget guarantees
// come from ktdCollectManifestLeavesBudgeted limits, not recover.
func ktdToolDedupManifestWithLimit(preOriginalBody, postBody []byte, extra []ktdToolDedupStats, maxBodyBytes int) (m map[string]any) {
	var stats ktdToolDedupStats
	if len(extra) > 0 {
		stats = extra[0]
	}
	preEntries := []map[string]any{}
	postEntries := []map[string]any{}
	preTotal, postTotal := 0, 0
	preTrunc, postTrunc := true, true
	preBudget, postBudget := true, true

	defer func() {
		if r := recover(); r != nil {
			preEntries = []map[string]any{}
			postEntries = []map[string]any{}
			preTotal, postTotal = 0, 0
			preTrunc, postTrunc = true, true
			preBudget, postBudget = true, true
		}
		m = map[string]any{
			"ran":                                 stats.Ran,
			"preflight_ran":                       stats.PreflightRan,
			"preflight_leaves":                    stats.PreflightLeaves,
			"preflight_unique_emitted":            stats.PreflightUniqueKeys,
			"preflight_exact_duplicates":          stats.PreflightExactDuplicates,
			"kept":                                stats.Kept,
			"dropped":                             stats.Dropped,
			"conflict":                            stats.Conflict,
			"changed":                             stats.Changed,
			"budget_exceeded":                     stats.BudgetExceeded,
			"digest_basis":                        "sha256_16_of_host_emitted_name_and_canonical_full_definition",
			"original_pre_plugin":                 preEntries,
			"post_plugin":                         postEntries,
			"original_pre_plugin_total":           preTotal,
			"post_plugin_total":                   postTotal,
			"original_pre_plugin_truncated":       preTrunc,
			"post_plugin_truncated":               postTrunc,
			"original_pre_plugin_budget_exceeded": preBudget,
			"post_plugin_budget_exceeded":         postBudget,
		}
	}()

	bPre := newKtdBudget()
	bPost := newKtdBudget()
	if maxBodyBytes > 0 {
		bPre.maxBodyBytes = maxBodyBytes
		bPost.maxBodyBytes = maxBodyBytes
	}
	preEntries, preTotal, preTrunc, preBudget = ktdCollectManifestLeavesBudgeted(preOriginalBody, bPre)
	postEntries, postTotal, postTrunc, postBudget = ktdCollectManifestLeavesBudgeted(postBody, bPost)
	return
}
