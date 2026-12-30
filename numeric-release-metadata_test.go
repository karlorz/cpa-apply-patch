package main

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestNumericReleaseMetadataAlignment(t *testing.T) {
	t.Parallel()

	numericTrainPattern := regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+-[0-9]+$`)
	if !numericTrainPattern.MatchString(pluginVersion) {
		t.Fatalf("pluginVersion = %q, want numeric suffix train M.m.p-N", pluginVersion)
	}
	const expectedVersion = "0.4.4-12"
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
	if tagName != "v0.4.4-12" || zipName != "cpa-apply-patch_0.4.4-12_linux_arm64.zip" || memberName != "cpa-apply-patch-v0.4.4-12.so" {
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
	gofmtLine := "out=\"$(gofmt -l main.go backend_test.go kimi400.go kimi_semantic_guard.go kimi_semantic_guard_test.go orphan_output_test.go kimi400_test.go kimi_tool_dedup.go kimi_tool_dedup_test.go numeric-release-metadata_test.go)\""
	if !strings.Contains(workflow, gofmtLine) {
		t.Fatalf("ci.yml gofmt check missing kimi_tool_dedup.go or kimi_tool_dedup_test.go")
	}
	ciNeedles := []string{"ci/fakewire/kimi_tool_dedup_fakewire_test.go.txt", "451fa226b3e6b1e7eb3def52e75604b898d5d44a", "ToolDedupConflictZeroUpstreamAndNoRetry", "ToolDedupStrictUnsafePrecedence", "CPA_KTD_CANDIDATE_SO"}
	for _, needle := range ciNeedles {
		if !strings.Contains(workflow, needle) {
			t.Fatalf("ci.yml missing candidate KTD fake-wire harness element %q", needle)
		}
	}

	var ciDoc map[string]any
	if errYAML := yaml.Unmarshal(workflowData, &ciDoc); errYAML != nil {
		t.Fatalf("yaml.Unmarshal(ci.yml) error = %v", errYAML)
	}
	ciJobs, jobsOK := ciDoc["jobs"].(map[string]any)
	if !jobsOK {
		t.Fatalf("ci.yml jobs = %T, want mapping", ciDoc["jobs"])
	}
	ktdJob, ktdJobOK := ciJobs["ktd-fake-wire"].(map[string]any)
	if !ktdJobOK {
		t.Fatal("ci.yml missing ktd-fake-wire job mapping")
	}
	if ktdJob["runs-on"] != "ubuntu-24.04-arm" {
		t.Fatalf("ktd-fake-wire runs-on = %v, want ubuntu-24.04-arm", ktdJob["runs-on"])
	}
	ktdSteps, stepsOK := ktdJob["steps"].([]any)
	if !stepsOK {
		t.Fatalf("ktd-fake-wire steps = %T, want sequence", ktdJob["steps"])
	}
	stagingRuns := []string{}
	runRuns := []string{}
	for _, rawStep := range ktdSteps {
		stepMap, stepOK := rawStep.(map[string]any)
		if !stepOK {
			continue
		}
		runText, _ := stepMap["run"].(string)
		if strings.Contains(runText, "cp ci/fakewire/kimi_tool_dedup_fakewire_test.go.txt ") {
			stagingRuns = append(stagingRuns, runText)
		}
		if strings.Contains(runText, "go test -tags cpa_fakewire_harness") && strings.Contains(runText, "dedup-fakewire.jsonl") {
			runRuns = append(runRuns, runText)
		}
	}
	if len(stagingRuns) != 1 {
		t.Fatalf("ktd-fake-wire staging steps = %d, want exactly 1", len(stagingRuns))
	}
	if len(runRuns) != 1 {
		t.Fatalf("ktd-fake-wire go test ledger steps = %d, want exactly 1", len(runRuns))
	}
	trimmedStageLines := []string{}
	for _, ln := range strings.Split(stagingRuns[0], "\n") {
		trimmedStageLines = append(trimmedStageLines, strings.TrimSpace(ln))
	}
	stageLineIdx := func(want string) int {
		for i, got := range trimmedStageLines {
			if got == want {
				return i
			}
		}
		return -1
	}
	stageNeedles := []string{
		`test "$(git -C cpa-host rev-parse HEAD)" = "451fa226b3e6b1e7eb3def52e75604b898d5d44a"`,
		`test "$(git -C cpa-host rev-parse 'HEAD^{tree}')" = "74e1e49023e1a3dc96a4872d0f58262c936e887f"`,
		"test ! -e cpa-host/internal/pluginhost/zz_kap_ktd_schema_probe_test.go",
		"test ! -e cpa-host/internal/pluginhost/zz_kap_ktd_dedup_fakewire_test.go",
		"cp ci/fakewire/kimi_tool_dedup_schema_probe_test.go.txt cpa-host/internal/pluginhost/zz_kap_ktd_schema_probe_test.go",
		"cp ci/fakewire/kimi_tool_dedup_fakewire_test.go.txt cpa-host/internal/pluginhost/zz_kap_ktd_dedup_fakewire_test.go",
		"cmp ci/fakewire/kimi_tool_dedup_schema_probe_test.go.txt cpa-host/internal/pluginhost/zz_kap_ktd_schema_probe_test.go",
		"cmp ci/fakewire/kimi_tool_dedup_fakewire_test.go.txt cpa-host/internal/pluginhost/zz_kap_ktd_dedup_fakewire_test.go",
	}
	for _, needle := range stageNeedles {
		if stageLineIdx(needle) < 0 {
			t.Fatalf("ktd-fake-wire staging step missing exact command line %q", needle)
		}
	}
	stageTriples := [][3]string{
		{
			"test ! -e cpa-host/internal/pluginhost/zz_kap_ktd_schema_probe_test.go",
			"cp ci/fakewire/kimi_tool_dedup_schema_probe_test.go.txt cpa-host/internal/pluginhost/zz_kap_ktd_schema_probe_test.go",
			"cmp ci/fakewire/kimi_tool_dedup_schema_probe_test.go.txt cpa-host/internal/pluginhost/zz_kap_ktd_schema_probe_test.go",
		},
		{
			"test ! -e cpa-host/internal/pluginhost/zz_kap_ktd_dedup_fakewire_test.go",
			"cp ci/fakewire/kimi_tool_dedup_fakewire_test.go.txt cpa-host/internal/pluginhost/zz_kap_ktd_dedup_fakewire_test.go",
			"cmp ci/fakewire/kimi_tool_dedup_fakewire_test.go.txt cpa-host/internal/pluginhost/zz_kap_ktd_dedup_fakewire_test.go",
		},
	}
	for _, triple := range stageTriples {
		iAbsent, iCopy, iCmp := stageLineIdx(triple[0]), stageLineIdx(triple[1]), stageLineIdx(triple[2])
		if !(iAbsent >= 0 && iAbsent < iCopy && iCopy < iCmp) {
			t.Fatalf("ktd-fake-wire staging order invalid: absent=%d cp=%d cmp=%d for %q", iAbsent, iCopy, iCmp, triple[1])
		}
	}
	if strings.Contains(stagingRuns[0], "cp ci/fakewire/kimi_tool_dedup_schema_probe_test.go.txt cpa-host/internal/pluginhost/zz_kap_ktd_dedup_fakewire_test.go") ||
		strings.Contains(stagingRuns[0], "cp ci/fakewire/kimi_tool_dedup_schema_probe_test.go.txt cpa-host/internal/pluginhost/zz_kimi_semantic_guard_host_test.go") {
		t.Fatal("schema probe companion must stage to distinct zz_kap_ktd_schema_probe_test.go without overwriting other fixtures")
	}
	runNeedles := []string{
		"go test -tags cpa_fakewire_harness",
		"CGO_ENABLED=1",
		"CPA_KTD_CANDIDATE_SO=",
		"candidate/dist/cpa-apply-patch-v0.4.4-12.so",
		"^TestKAPKTD(ToolDedupEquivalentFinalWire|ToolDedupStreamFinalWireAndRestore|ToolDedupConflictZeroUpstreamAndNoRetry|ToolDedupStrictUnsafePrecedence)$",
		"TestKAPKTDToolDedupEquivalentFinalWire",
		"TestKAPKTDToolDedupStreamFinalWireAndRestore",
		"TestKAPKTDToolDedupConflictZeroUpstreamAndNoRetry",
		"TestKAPKTDToolDedupStrictUnsafePrecedence",
		"go_rc == 0",
		"fail_or_skip_actions == 0",
		"build_fail_actions == 0",
	}
	for _, needle := range runNeedles {
		if !strings.Contains(runRuns[0], needle) {
			t.Fatalf("ktd-fake-wire ledger/candidate-binding step missing %q", needle)
		}
	}
}
