# Experimental Kimi agent-message semantic guard (source-only, offline)

This is a fail-closed experimental alternative to the v0.4.4-kimi.7 lossy flag B
behavior, layered on the local v0.4.4-kimi.8 parity candidate. It does not restore
encrypted delegation, fix the OpenAI previous_response_id/Rustponses protocol,
change default behavior or authorize a release. Do not install it or enable its
flag on production until the separate gates below pass. The development build
retains .8 metadata for local tests only; assign a distinct release version if
approved.

## Deterministic policy

Set experimental `kimi_agent_message_reject_lossy: true` only on a qualified
host. The default false and all existing scope/credential/model filters remain
unchanged. On selected Kimi Responses after-auth requests, inspect the explicit
agent_message content schema before the previous allowlist transform. Supported
string content, valid input_text/output_text strings and valid input_image
reference parts use the existing B transform even when B was false. This keeps
text values exactly and leaves ordinary/paired tool and reasoning items to the
existing path. It doesn't authenticate the author/recipient metadata and the
existing transform still flattens structured identity. Never interpret or
decode ciphertext. Any encrypted_content is rejected regardless of whether
its value looks like readable text, opaque data or carries a claimed verified
producer. Unsupported files/audio/future fields, contradictory or malformed
parts, duplicate keys and lone surrogate escapes are also rejected rather than
silently dropped. No raw payload or identifiers appear in diagnostics.

The rejection is intended as a request-scope direct 422
`kimi_agent_context_not_supported`, with fixed reason, no changed request body
and no-store JSON response. In the source contract a request-scope termination
stops the selected CPA request rather than retrying another CPA credential.
This is **not** proven for the real host adapter until the next gate; nor does
it imply downstream New API will suppress channel failover.

## Negotiation and ABI

- Existing plugin imports v7.2.101 SDK, whose RequestInterceptResponse lacks
  termination fields (types.go:998-1005); its RPC schema is 1.
- Exact production host v8.1.37-0 source commit
  3e39a77c9fd2a018febe9c37abcf090ad4735dad defines Terminate,
  TerminateScope, StatusCode, ResponseHeaders, ResponseBody and documents
  schema version 2 introduced active request termination. It sends schema
  version in lifecycle registration. The opt-in candidate refuses an
  unsupported negotiation, and advertises schema 2 only when enabled.
- The experimental mirror uses exact field names/types and the existing
  native C ABI/Go JSON envelope. Cache-only Mac tests validate actual exported
  c-shared call, response bytes and mock decode with standard JSON. The host
  decoder is moego/json, not stdlib; the actual version-specific pluginhost
  integration test below remains mandatory. An older host which ignores
  unknown termination fields must never be treated as qualified.

## Local receipts

Reproduce in a scratch checkout with cached dependencies (no network):

    GOTOOLCHAIN=local GOPROXY=off go test -race -count=1 -v ./...
    GOTOOLCHAIN=local GOPROXY=off go vet ./...
    GOTOOLCHAIN=local GOPROXY=off CGO_ENABLED=1 go build -buildmode=c-shared -trimpath -o /tmp/kimi-semantic-guard-macos-only.dylib .
    python3 scripts/semantic-guard-abi-smoke.py /tmp/kimi-semantic-guard-macos-only.dylib

Tests cover blocked synthetic plaintext/opaque, misleading provenance, mixed
header/payload, file/audio/future/malformed parts, duplicate keys, Unicode,
both stream modes, supported plaintext/image and paired tool byte parity,
scope exclusion and old SDK negotiation. The in-process dispatch counter is
only a contract simulation, not an actual upstream or host runtime test.

## Mandatory next exact host gate (UNRUN)

Stage `ci/fakewire/kimi_semantic_guard_host_test.go.txt` as a test in a
disposable checkout of exact host 3e39a77c...`internal/pluginhost/`. Build
matching-platform plugin; run with Go 1.26.10 and complete pinned cached host
modules in a network-denied test environment:

    CPA_KIMI_SEMANTIC_GUARD_ARTIFACT=/abs/matching-platform-artifact GOTOOLCHAIN=local GOPROXY=off CGO_ENABLED=1 go test -tags=cpa_fakewire_harness -count=1 -run '^TestKimiSemanticGuardActualHost$' ./internal/pluginhost/

This new unrun fixture is intended to validate the real native loader,
moego decoder, host interceptors and conductor through two synthetic eligible
credentials and a counting fake Kimi executor. Require blocked stream and
nonstream direct 422, one after-auth invocation per request, zero executor
invocations, no secret in diagnostic, safe input exactly one invocation.
Do not reuse the old direct fake-wire helper alone: it feeds the rewritten
body to KimiExecutor even if Terminate is returned and cannot prove termination.
Add large-stream/large-message performance guard, malformed config negotiation,
hot reload/rollback and full existing fake-wire suite before release.

The cache-only exact-host preflight on Mac was blocked by required Go 1.26.10
versus installed 1.26.0, and moego/host modules were not present in cache. No
toolchain downloaded, host build attempted with missing prerequisites, CI
dispatched, real request or service changed.

## Gateway and source ownership (independent gates)

New API historically retries some 400/422 responses; a CPA request-scoped
reject does not prove no cross-channel fallback. Prodops should design a scoped
synthetic New API integration check that correlates one request, all selected
channels and zero Kimi upstream calls for blocked content, including any
alternate Kimi channel, and exact one safe fake upstream call. Do not change
global retry policy or an unrelated route. The Codex/producer owner should
add a provenance contract or explicit typed plaintext at source; without
trusted producer semantics no plugin can reconstruct missing delegation.
Do not relabel encrypted_content to user text or infer plaintext by prefix.
No Project Lead thread continuation or Rustponses state replay is involved.
