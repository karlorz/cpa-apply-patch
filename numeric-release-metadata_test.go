package main

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestNumericReleaseMetadataAlignment(t *testing.T) {
	t.Parallel()

	numericTrainPattern := regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+-[0-9]+$`)
	if !numericTrainPattern.MatchString(pluginVersion) {
		t.Fatalf("pluginVersion = %q, want numeric suffix train M.m.p-N", pluginVersion)
	}
	const expectedVersion = "0.4.4-11"
	if pluginVersion != expectedVersion {
		t.Fatalf("pluginVersion = %q, want %q", pluginVersion, expectedVersion)
	}

	registryData, errRead := os.ReadFile("registry.json")
	if errRead != nil {
		t.Fatalf("ReadFile(registry.json) error = %v", errRead)
	}
	var doc map[string]any
	if errJSON := json.Unmarshal(registryData, &doc); errJSON != nil {
		t.Fatalf("json.Unmarshal(registry.json) error = %v", errJSON)
	}
	rawPlugins, ok := doc["plugins"].([]any)
	if !ok || len(rawPlugins) != 1 {
		t.Fatalf("registry plugins = %#v, want single plugin entry", doc["plugins"])
	}
	entry, ok := rawPlugins[0].(map[string]any)
	if !ok {
		t.Fatalf("registry entry type = %T", rawPlugins[0])
	}
	if entry["id"] != "cpa-apply-patch" {
		t.Fatalf("registry id = %v, want cpa-apply-patch", entry["id"])
	}
	if entry["version"] != pluginVersion {
		t.Fatalf("registry version = %v, want pluginVersion %s", entry["version"], pluginVersion)
	}
	if entry["repository"] != "https://github.com/karlorz/cpa-apply-patch" {
		t.Fatalf("registry repository = %v, want karlorz/cpa-apply-patch", entry["repository"])
	}

	memberName := "cpa-apply-patch-v" + pluginVersion + ".so"
	zipName := "cpa-apply-patch_" + pluginVersion + "_linux_arm64.zip"
	tagName := "v" + pluginVersion
	if tagName != "v0.4.4-11" || zipName != "cpa-apply-patch_0.4.4-11_linux_arm64.zip" || memberName != "cpa-apply-patch-v0.4.4-11.so" {
		t.Fatalf("unexpected release names: tag=%s zip=%s member=%s", tagName, zipName, memberName)
	}

	makefileData, errMake := os.ReadFile("Makefile")
	if errMake != nil {
		t.Fatalf("ReadFile(Makefile) error = %v", errMake)
	}
	if !strings.Contains(string(makefileData), "OUT := dist/cpa-apply-patch-v$(VERSION).so") {
		t.Fatal("Makefile OUT template drifted from versioned .so naming")
	}

	workflowData, errCI := os.ReadFile(".github/workflows/ci.yml")
	if errCI != nil {
		t.Fatalf("ReadFile(ci.yml) error = %v", errCI)
	}
	workflow := string(workflowData)
	needles := []string{"make build VERSION=" + pluginVersion, "dist/" + memberName, zipName, "cpa-apply-patch-v" + pluginVersion + "-linux-arm64"}
	for _, needle := range needles {
		if !strings.Contains(workflow, needle) {
			t.Fatalf("ci.yml missing candidate metadata %q", needle)
		}
	}
	if strings.Contains(workflow, "cpa-apply-patch-v0.4.4-kimi.9.so") || strings.Contains(workflow, "VERSION=0.4.4-kimi.9") {
		t.Fatal("ci.yml still carries stale kimi.9 candidate artifact labels")
	}
	gofmtLine := "out=\"$(gofmt -l main.go kimi400.go kimi_semantic_guard.go kimi_semantic_guard_test.go orphan_output_test.go kimi400_test.go kimi_tool_dedup.go kimi_tool_dedup_test.go numeric-release-metadata_test.go)\""
	if !strings.Contains(workflow, gofmtLine) {
		t.Fatalf("ci.yml gofmt check missing kimi_tool_dedup.go or kimi_tool_dedup_test.go")
	}
	ciNeedles := []string{"ci/fakewire/kimi_tool_dedup_fakewire_test.go.txt", "451fa226b3e6b1e7eb3def52e75604b898d5d44a", "ToolDedupConflictZeroUpstreamAndNoRetry", "ToolDedupStrictUnsafePrecedence", "CPA_KTD_CANDIDATE_SO"}
	for _, needle := range ciNeedles {
		if !strings.Contains(workflow, needle) {
			t.Fatalf("ci.yml missing candidate KTD fake-wire harness element %q", needle)
		}
	}
}
