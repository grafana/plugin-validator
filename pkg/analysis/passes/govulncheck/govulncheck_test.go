package govulncheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/archive"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/metadata"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/nestedmetadata"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/sourcecode"
)

// Sample drawn from real `govulncheck -json` output. NDJSON: one Message per line.
// Two distinct findings: GO-2024-AAAA is "called" — its trace is ordered
// vulnerable-symbol-first (example.com/foo) → plugin entry point last
// (example.com/plugin), matching govulncheck's frame ordering, with the
// user-code Position on the entry frame. The two frames use distinct modules
// so the test pins firstModule to trace[0] (the dependency). GO-2024-BBBB is
// module-level only (no Position). Only the first should be counted.
const sampleNDJSON = `
{"config":{"protocol_version":"v1.0.0","scanner_name":"govulncheck","scanner_version":"v1.1.4","db":"https://vuln.go.dev","go_version":"go1.26.3","scan_level":"symbol"}}
{"progress":{"message":"Scanning your code and 42 packages across 3 dependent modules for known vulnerabilities..."}}
{"osv":{"id":"GO-2024-AAAA","summary":"Some vuln in pkg/foo"}}
{"osv":{"id":"GO-2024-BBBB","summary":"Module-only finding"}}
{"finding":{"osv":"GO-2024-AAAA","fixed_version":"v1.2.3","trace":[{"module":"example.com/foo","version":"v1.2.0","package":"example.com/foo","function":"Vulnerable"},{"module":"example.com/plugin","package":"example.com/plugin","function":"main","position":{"filename":"/src/plugin/main.go","line":42}}]}}
{"finding":{"osv":"GO-2024-BBBB","fixed_version":"v2.0.0","trace":[{"module":"example.com/bar","version":"v0.1.0"}]}}
`

func TestParseCalledFindings_OnlyCounts_Reachable(t *testing.T) {
	got, err := parseCalledFindings(strings.NewReader(sampleNDJSON))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 called finding, got %d (%v)", len(got), got)
	}
	if _, ok := got[vulnKey{id: "GO-2024-AAAA", module: "example.com/foo"}]; !ok {
		t.Fatalf("expected GO-2024-AAAA in called set, got %v", got)
	}
	if _, ok := got[vulnKey{id: "GO-2024-BBBB", module: "example.com/bar"}]; ok {
		t.Fatalf("GO-2024-BBBB is module-only and should not be counted")
	}
}

func TestParseCalledFindings_EmptyStream(t *testing.T) {
	got, err := parseCalledFindings(strings.NewReader(""))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected 0 findings on empty input, got %d", len(got))
	}
}

func TestGoRequirementDetail_ReportsHigherRequirement(t *testing.T) {
	stderr := "go: module example.com/dependency requires go >= 1.28 (running go 1.27.1; GOTOOLCHAIN=local)"
	got := goRequirementDetail(stderr, "go1.27.1")
	want := "Plugin source requires Go 1.28 or later; this validator supports Go 1.27.1. The source scan was skipped until the validator is updated. Backend binary scans use the Go version the plugin was built with and are not affected."
	if got != want {
		t.Fatalf("goRequirementDetail() = %q, want %q", got, want)
	}
}

func TestGoRequirementDetail_IgnoresSupportedRequirement(t *testing.T) {
	stderr := "go: module example.com/dependency requires go >= 1.27"
	if got := goRequirementDetail(stderr, "go1.27.1"); got != "" {
		t.Fatalf("goRequirementDetail() = %q, want empty", got)
	}
}

func TestWithLocalToolchain_ReplacesExistingValue(t *testing.T) {
	got := withLocalToolchain([]string{"PATH=/bin", "GOTOOLCHAIN=auto"})
	if strings.Join(got, "\x00") != "PATH=/bin\x00GOTOOLCHAIN=local" {
		t.Fatalf("withLocalToolchain() = %q", got)
	}
}

func TestRunGovulncheckJSON_UsesLocalToolchainForFutureGoDirective(t *testing.T) {
	const futureGoVersion = "99.0.0"

	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	envFile := filepath.Join(t.TempDir(), "toolchain")
	script := "#!/bin/sh\nprintf '%s' \"$GOTOOLCHAIN\" > \"$GOTOOLCHAIN_FILE\"\nexec go list ./...\n"
	if err := os.WriteFile(fakeGovulncheck, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}

	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, "go.mod"), []byte("module example.com/future\n\ngo " + futureGoVersion + "\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "main.go"), []byte("package future\n"), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	t.Setenv("GOTOOLCHAIN", "auto")
	t.Setenv("GOTOOLCHAIN_FILE", envFile)
	_, failure, err := runGovulncheckJSON(fakeGovulncheck, sourceDir, sourceDir, "-json", "./...")
	if err != nil {
		t.Fatalf("runGovulncheckJSON() error = %v", err)
	}
	if failure == nil {
		t.Fatal("runGovulncheckJSON() reported success for an unsupported Go directive")
	}
	detail := goRequirementDetail(failure.stderr, localGoVersion())
	if !strings.Contains(detail, "Plugin source requires Go "+futureGoVersion+" or later") {
		t.Fatalf("runGovulncheckJSON() detail = %q", detail)
	}
	if !strings.Contains(detail, "this validator supports Go "+strings.TrimPrefix(localGoVersion(), "go")) {
		t.Fatalf("runGovulncheckJSON() reported the wrong running Go version: %q", detail)
	}
	toolchain, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read toolchain marker: %v", err)
	}
	if string(toolchain) != "local" {
		t.Fatalf("scanner received GOTOOLCHAIN=%q, want local", toolchain)
	}
}

func TestParseCalledFindings_DedupesSameOSV(t *testing.T) {
	// Two findings for the same OSV (different call sites) should collapse
	// into a single entry in the result set.
	const dup = `
{"finding":{"osv":"GO-2024-XXXX","trace":[{"package":"p","function":"A","position":{"filename":"a.go","line":1}}]}}
{"finding":{"osv":"GO-2024-XXXX","trace":[{"package":"p","function":"B","position":{"filename":"b.go","line":2}}]}}
`
	got, err := parseCalledFindings(strings.NewReader(dup))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 deduped OSV, got %d", len(got))
	}
}

func TestParseCalledFindings_CountsPositionInAnyTraceFrame(t *testing.T) {
	const positionInSecondFrame = `
{"finding":{"osv":"GO-2024-ORDER","trace":[{"package":"p","function":"Vulnerable"},{"package":"p","function":"main","position":{"filename":"main.go","line":12}}]}}
`
	got, err := parseCalledFindings(strings.NewReader(positionInSecondFrame))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if _, ok := got[vulnKey{id: "GO-2024-ORDER"}]; !ok {
		t.Fatalf("expected GO-2024-ORDER in called set, got %v", got)
	}
}

func TestParseCalledFindings_CapturesFixedVersionAndModule(t *testing.T) {
	got, err := parseCalledFindings(strings.NewReader(sampleNDJSON))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	info, ok := got[vulnKey{id: "GO-2024-AAAA", module: "example.com/foo"}]
	if !ok {
		t.Fatalf("expected GO-2024-AAAA in result")
	}
	if info.fixedVersion != "v1.2.3" {
		t.Errorf("expected fixedVersion %q, got %q", "v1.2.3", info.fixedVersion)
	}
	// firstModule returns trace[0].Module — the vulnerable dependency
	// (example.com/foo), not the plugin's own entry-point module
	// (example.com/plugin) which appears last in the trace.
	if info.module != "example.com/foo" {
		t.Errorf("expected module %q, got %q", "example.com/foo", info.module)
	}
}

func TestRun_BinaryDetailContainsSummaryAndFixHint(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf '{"osv":{"id":"GO-2024-BIN","summary":"dangerous syscall usage"}}\n'
printf '{"finding":{"osv":"GO-2024-BIN","fixed_version":"v2.0.0","trace":[{"module":"example.com/mod","version":"v1.2.3"}]}}\n'
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	archiveDir := t.TempDir()
	writeCurrentTestBinary(t, filepath.Join(archiveDir, "test-plugin_linux_amd64"))

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			archive.Analyzer: archiveDir,
			nestedmetadata.Analyzer: nestedmetadata.Metadatamap{
				nestedmetadata.MainPluginJson: metadata.Metadata{Executable: "test-plugin"},
			},
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err = Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d", len(diagnostics))
	}
	detail := diagnostics[0].Detail
	if !strings.Contains(detail, "GO-2024-BIN") {
		t.Errorf("expected OSV ID in detail, got %q", detail)
	}
	if !strings.Contains(detail, "example.com/mod") {
		t.Errorf("expected module path in detail, got %q", detail)
	}
	if !strings.Contains(detail, "v2.0.0") {
		t.Errorf("expected fixed version in detail, got %q", detail)
	}
	if !strings.Contains(detail, "Update the following dependencies") {
		t.Errorf("expected dependencies section in detail, got %q", detail)
	}
}

func TestRun_BinaryAdvisoryInTwoModulesKeepsEachFixVersion(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf '{"finding":{"osv":"GO-2026-BOTH","fixed_version":"v0.64.0","trace":[{"module":"golang.org/x/net","version":"v0.62.0"}]}}\n'
printf '{"finding":{"osv":"GO-2026-BOTH","fixed_version":"v1.26.12","trace":[{"module":"stdlib","version":"v1.26.11"}]}}\n'
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	archiveDir := t.TempDir()
	writeCurrentTestBinary(t, filepath.Join(archiveDir, "test-plugin_linux_amd64"))

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			archive.Analyzer: archiveDir,
			nestedmetadata.Analyzer: nestedmetadata.Metadatamap{
				nestedmetadata.MainPluginJson: metadata.Metadata{Executable: "test-plugin"},
			},
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	if _, err := Analyzer.Run(pass); err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	if want := "govulncheck binary scan reports 1 vulnerability"; diagnostics[0].Title != want {
		t.Errorf("expected title %q, got %q", want, diagnostics[0].Title)
	}
	want := "Update Go toolchain to 1.26.12 or later (GO-2026-BOTH)\n\nUpdate the following dependencies:\n• golang.org/x/net v0.64.0 (GO-2026-BOTH)"
	if diagnostics[0].Detail != want {
		t.Errorf("expected detail %q, got %q", want, diagnostics[0].Detail)
	}
}

func TestRun_SourceAdvisoryInStdlibAndDependencyReportsBoth(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf '{"finding":{"osv":"GO-2026-BOTH","fixed_version":"v1.27.5","trace":[{"module":"stdlib","version":"v1.27.4","package":"net/http","function":"Get","position":{"filename":"/src/main.go","line":10}}]}}\n'
printf '{"finding":{"osv":"GO-2026-BOTH","fixed_version":"v0.64.0","trace":[{"module":"golang.org/x/net","version":"v0.62.0","package":"golang.org/x/net/idna","function":"ToASCII","position":{"filename":"/src/main.go","line":20}}]}}\n'
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, "go.mod"), []byte("module example.com/plugin\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			sourcecode.Analyzer: sourceDir,
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	if _, err := Analyzer.Run(pass); err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 2 {
		t.Fatalf("expected 2 diagnostics, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckValidatorToolchainOutdated.Name || !strings.Contains(diagnostics[0].Detail, "fixed in Go 1.27.5 (GO-2026-BOTH)") {
		t.Errorf("expected validator toolchain diagnostic with the stdlib fix, got %v", diagnostics[0])
	}
	if diagnostics[1].Name != govulncheckIssueFound.Name || !strings.Contains(diagnostics[1].Detail, "• golang.org/x/net v0.64.0 (GO-2026-BOTH)") {
		t.Errorf("expected plugin issue with the x/net fix, got %v", diagnostics[1])
	}
}

func TestRun_SkipsSilentlyWhenGovulncheckNotInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf:     map[*analysis.Analyzer]any{},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err := Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 0 {
		t.Fatalf("expected no diagnostics, got %d (%v)", len(diagnostics), diagnostics)
	}
}

func TestRun_ReportsWhenGovulncheckNotInstalledWithReportAll(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	govulncheckNotInstalled.ReportAll = true
	defer func() {
		govulncheckNotInstalled.ReportAll = false
	}()

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf:     map[*analysis.Analyzer]any{},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err := Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckNotInstalled.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckNotInstalled.Name, diagnostics[0].Name)
	}
	if diagnostics[0].Severity != analysis.Warning {
		t.Fatalf("expected severity %q, got %q", analysis.Warning, diagnostics[0].Severity)
	}
}

func TestRun_ReportsScanFailureOnNonVulnerabilityExit(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf '{"config":{"protocol_version":"v1.0.0","scanner_name":"govulncheck"}}\n'
printf 'loading packages failed\n' >&2
exit 1
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, "go.mod"), []byte("module example.com/plugin\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			sourcecode.Analyzer: sourceDir,
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err = Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckScanFailed.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckScanFailed.Name, diagnostics[0].Name)
	}
	if !strings.Contains(diagnostics[0].Detail, "loading packages failed") {
		t.Fatalf("expected stderr in detail, got %q", diagnostics[0].Detail)
	}
}

func TestRun_ScansBackendBinaries(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf '{"finding":{"osv":"GO-2024-BIN","trace":[{"module":"example.com/mod","version":"v1.2.3"}]}}\n'
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	archiveDir := t.TempDir()
	binaryName := "test-plugin_linux_amd64"
	binaryPath := filepath.Join(archiveDir, binaryName)
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatalf("find test binary: %v", err)
	}
	testBinaryData, err := os.ReadFile(testBinary)
	if err != nil {
		t.Fatalf("read test binary: %v", err)
	}
	if err := os.WriteFile(binaryPath, testBinaryData, 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			archive.Analyzer: archiveDir,
			nestedmetadata.Analyzer: nestedmetadata.Metadatamap{
				nestedmetadata.MainPluginJson: metadata.Metadata{Executable: "test-plugin"},
			},
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err = Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckIssueFound.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckIssueFound.Name, diagnostics[0].Name)
	}
	if !strings.Contains(diagnostics[0].Title, "binary scan reports 1") {
		t.Fatalf("expected binary scan title, got %q", diagnostics[0].Title)
	}
	if !strings.Contains(diagnostics[0].Detail, "GO-2024-BIN") {
		t.Fatalf("expected OSV ID in detail, got %q", diagnostics[0].Detail)
	}
}

func TestRun_ScansBackendBinaryWithoutPlatformSuffix(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf '{"finding":{"osv":"GO-2024-EXACT","trace":[{"module":"example.com/mod","version":"v1.2.3"}]}}\n'
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	archiveDir := t.TempDir()
	binaryName := "test-plugin"
	writeCurrentTestBinary(t, filepath.Join(archiveDir, binaryName))

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			archive.Analyzer: archiveDir,
			nestedmetadata.Analyzer: nestedmetadata.Metadatamap{
				nestedmetadata.MainPluginJson: metadata.Metadata{Executable: "test-plugin"},
			},
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err = Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckIssueFound.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckIssueFound.Name, diagnostics[0].Name)
	}
	if !strings.Contains(diagnostics[0].Detail, "GO-2024-EXACT") {
		t.Fatalf("expected OSV ID in detail, got %q", diagnostics[0].Detail)
	}
}

func TestRun_ScansValidBackendBinaryWhenNonGoSiblingMatchesPrefix(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf '{"finding":{"osv":"GO-2024-DECOY","trace":[{"module":"example.com/mod","version":"v1.2.3"}]}}\n'
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	archiveDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(archiveDir, "test-plugin.sha256"), []byte("not a Go binary"), 0o644); err != nil {
		t.Fatalf("write decoy binary sibling: %v", err)
	}
	binaryName := "test-plugin_linux_amd64"
	writeCurrentTestBinary(t, filepath.Join(archiveDir, binaryName))

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			archive.Analyzer: archiveDir,
			nestedmetadata.Analyzer: nestedmetadata.Metadatamap{
				nestedmetadata.MainPluginJson: metadata.Metadata{Executable: "test-plugin"},
			},
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err = Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckIssueFound.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckIssueFound.Name, diagnostics[0].Name)
	}
	if !strings.Contains(diagnostics[0].Detail, "GO-2024-DECOY") {
		t.Fatalf("expected OSV ID in detail, got %q", diagnostics[0].Detail)
	}
}

func TestRun_SilentlySkipsSourceScanWhenSourceNotProvided(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			nestedmetadata.Analyzer: nestedmetadata.Metadatamap{
				nestedmetadata.MainPluginJson: metadata.Metadata{Backend: true, Executable: "test-plugin"},
			},
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err = Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 0 {
		t.Fatalf("expected no diagnostics when source not provided, got %d (%v)", len(diagnostics), diagnostics)
	}
}

func TestRun_ScansNestedGoModuleInSource(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf '{"finding":{"osv":"GO-2024-NESTED","trace":[{"package":"p","function":"A","position":{"filename":"main.go","line":1}}]}}\n'
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sourceDir := t.TempDir()
	moduleDir := filepath.Join(sourceDir, "backend")
	if err := os.Mkdir(moduleDir, 0o755); err != nil {
		t.Fatalf("create module dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(moduleDir, "go.mod"), []byte("module example.com/plugin\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			sourcecode.Analyzer: sourceDir,
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err = Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckIssueFound.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckIssueFound.Name, diagnostics[0].Name)
	}
	if !strings.Contains(diagnostics[0].Detail, "GO-2024-NESTED") {
		t.Fatalf("expected OSV in detail, got %q", diagnostics[0].Detail)
	}
}

func TestRun_SourceDetailFormatWithCalledVulns(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	// Three findings: two called (stdlib + third-party), one module-only.
	// Traces are vulnerable-symbol-first per the govulncheck spec: the dep
	// frame is first (with Position showing the call site in user code), and
	// the user entry point is last (no Position). The module-only finding has
	// no Position in any frame so isCalled() returns false — it must not
	// appear in the output.
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf '{"finding":{"osv":"GO-2024-SRC-STD","fixed_version":"v1.26.0","trace":[{"module":"stdlib","version":"v1.24.0","package":"net/http","function":"Handle","position":{"filename":"/src/main.go","line":10}},{"module":"example.com/plugin","function":"main"}]}}\n'
printf '{"finding":{"osv":"GO-2024-SRC-MOD","fixed_version":"v2.0.0","trace":[{"module":"example.com/vuln","version":"v1.0.0","package":"example.com/vuln","function":"Exec","position":{"filename":"/src/main.go","line":20}},{"module":"example.com/plugin","function":"run"}]}}\n'
printf '{"finding":{"osv":"GO-2024-SRC-SKIP","fixed_version":"v3.0.0","trace":[{"module":"example.com/other","version":"v2.0.0"}]}}\n'
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, "go.mod"), []byte("module example.com/plugin\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			sourcecode.Analyzer: sourceDir,
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err = Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 2 {
		t.Fatalf("expected 2 diagnostics, got %d (%v)", len(diagnostics), diagnostics)
	}
	toolchainDiag := diagnostics[0]
	if toolchainDiag.Name != govulncheckValidatorToolchainOutdated.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckValidatorToolchainOutdated.Name, toolchainDiag.Name)
	}
	if toolchainDiag.Severity != analysis.Warning {
		t.Errorf("expected validator toolchain finding to be a warning, got %q", toolchainDiag.Severity)
	}
	if !strings.Contains(toolchainDiag.Detail, "fixed in Go 1.26.0 (GO-2024-SRC-STD)") {
		t.Errorf("expected stdlib fix version and OSV in detail, got %q", toolchainDiag.Detail)
	}
	d := diagnostics[1]
	if d.Name != govulncheckIssueFound.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckIssueFound.Name, d.Name)
	}
	if !strings.Contains(d.Title, "source scan reports 1 reachable vulnerability") {
		t.Errorf("expected title to report 1 reachable vuln, got %q", d.Title)
	}
	if strings.Contains(d.Detail, "GO-2024-SRC-STD") || strings.Contains(d.Detail, "Update Go toolchain") {
		t.Errorf("stdlib finding must not be reported as a plugin issue, got %q", d.Detail)
	}
	if !strings.Contains(d.Detail, "Update the following dependencies:") {
		t.Errorf("expected dependencies section in detail, got %q", d.Detail)
	}
	if !strings.Contains(d.Detail, "example.com/vuln v2.0.0") {
		t.Errorf("expected module and version in detail, got %q", d.Detail)
	}
	if !strings.Contains(d.Detail, "GO-2024-SRC-MOD") {
		t.Errorf("expected module OSV in dependencies section, got %q", d.Detail)
	}
	if strings.Contains(d.Detail, "GO-2024-SRC-SKIP") {
		t.Errorf("module-only finding should be excluded, got %q", d.Detail)
	}
	if !strings.Contains(d.Detail, "Run `govulncheck ./...`") {
		t.Errorf("expected govulncheck hint in detail, got %q", d.Detail)
	}
}

func TestRun_StdlibOnlySourceFindingIsNotAPluginIssue(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf '{"finding":{"osv":"GO-2026-STD","fixed_version":"v1.27.5","trace":[{"module":"stdlib","version":"v1.27.4","package":"net/http","function":"Get","position":{"filename":"/src/main.go","line":10}},{"module":"example.com/plugin","function":"main"}]}}\n'
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, "go.mod"), []byte("module example.com/plugin\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			sourcecode.Analyzer: sourceDir,
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	if _, err := Analyzer.Run(pass); err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckValidatorToolchainOutdated.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckValidatorToolchainOutdated.Name, diagnostics[0].Name)
	}
	if !strings.Contains(diagnostics[0].Detail, "GO-2026-STD") {
		t.Fatalf("expected OSV in detail, got %q", diagnostics[0].Detail)
	}
}

func TestRun_NewerGoRequirementIsToolchainUnsupported(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf 'go: go.mod requires go >= 99.0.0 (running go 1.27.4; GOTOOLCHAIN=local)\n' >&2
exit 1
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, "go.mod"), []byte("module example.com/plugin\n\ngo 99.0.0\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			sourcecode.Analyzer: sourceDir,
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	if _, err := Analyzer.Run(pass); err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	d := diagnostics[0]
	if d.Name != govulncheckToolchainUnsupported.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckToolchainUnsupported.Name, d.Name)
	}
	if d.Severity != analysis.Warning {
		t.Errorf("expected warning severity, got %q", d.Severity)
	}
	if d.Title != "govulncheck source scan skipped" {
		t.Errorf("unexpected title %q", d.Title)
	}
	if !strings.Contains(d.Detail, "Plugin source requires Go 99.0.0 or later") {
		t.Errorf("unexpected detail %q", d.Detail)
	}
}

// The source scan is skipped because the plugin needs a newer Go, but the
// backend binary is still scanned and its findings still count as plugin issues.
func TestRun_SkippedSourceScanStillReportsVulnerableBinary(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
if [ "$1" = "-mode=binary" ]; then
  printf '{"finding":{"osv":"GO-2026-BINSTD","fixed_version":"v1.27.5","trace":[{"module":"stdlib","version":"v1.27.4","package":"net/http"}]}}\n'
  exit 0
fi
printf 'go: go.mod requires go >= 99.0.0 (running go 1.27.4; GOTOOLCHAIN=local)\n' >&2
exit 1
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sourceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(sourceDir, "go.mod"), []byte("module example.com/plugin\n\ngo 99.0.0\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	archiveDir := t.TempDir()
	writeCurrentTestBinary(t, filepath.Join(archiveDir, "test-plugin_linux_amd64"))

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			sourcecode.Analyzer: sourceDir,
			archive.Analyzer:    archiveDir,
			nestedmetadata.Analyzer: nestedmetadata.Metadatamap{
				nestedmetadata.MainPluginJson: metadata.Metadata{Executable: "test-plugin"},
			},
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	if _, err := Analyzer.Run(pass); err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 2 {
		t.Fatalf("expected 2 diagnostics, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckToolchainUnsupported.Name {
		t.Fatalf("expected %q first, got %q", govulncheckToolchainUnsupported.Name, diagnostics[0].Name)
	}
	bin := diagnostics[1]
	if bin.Name != govulncheckIssueFound.Name {
		t.Fatalf("expected %q for the binary, got %q", govulncheckIssueFound.Name, bin.Name)
	}
	if !strings.Contains(bin.Title, "binary scan reports 1") {
		t.Errorf("expected binary scan title, got %q", bin.Title)
	}
	if !strings.Contains(bin.Detail, "Update Go toolchain to 1.27.5 or later (GO-2026-BINSTD)") {
		t.Errorf("expected stdlib fix hint for the binary, got %q", bin.Detail)
	}
}

// A binary scan failure stays a scan failure even when its stderr matches the
// Go requirement pattern. Only the source scan can be skipped as unsupported.
func TestRun_BinaryScanGoRequirementFailureStaysError(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte(`#!/bin/sh
printf 'go: requires go >= 99.0.0 (running go 1.27.4; GOTOOLCHAIN=local)\n' >&2
exit 1
`), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	archiveDir := t.TempDir()
	writeCurrentTestBinary(t, filepath.Join(archiveDir, "test-plugin_linux_amd64"))

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			archive.Analyzer: archiveDir,
			nestedmetadata.Analyzer: nestedmetadata.Metadatamap{
				nestedmetadata.MainPluginJson: metadata.Metadata{Executable: "test-plugin"},
			},
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	if _, err := Analyzer.Run(pass); err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckScanFailed.Name {
		t.Fatalf("expected %q, got %q", govulncheckScanFailed.Name, diagnostics[0].Name)
	}
	if diagnostics[0].Severity != analysis.Error {
		t.Errorf("expected error severity, got %q", diagnostics[0].Severity)
	}
}

func TestRun_ReportsScanFailureForNonGoBackendBinary(t *testing.T) {
	binDir := t.TempDir()
	fakeGovulncheck := filepath.Join(binDir, "govulncheck")
	err := os.WriteFile(fakeGovulncheck, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	if err != nil {
		t.Fatalf("write fake govulncheck: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	archiveDir := t.TempDir()
	binaryName := "test-plugin_linux_amd64"
	binaryPath := filepath.Join(archiveDir, binaryName)
	if err := os.WriteFile(binaryPath, []byte{0x7f, 'E', 'L', 'F', 0x00}, 0o755); err != nil {
		t.Fatalf("write non-Go binary: %v", err)
	}

	var diagnostics []analysis.Diagnostic
	pass := &analysis.Pass{
		AnalyzerName: Analyzer.Name,
		ResultOf: map[*analysis.Analyzer]any{
			archive.Analyzer: archiveDir,
			nestedmetadata.Analyzer: nestedmetadata.Metadatamap{
				nestedmetadata.MainPluginJson: metadata.Metadata{Executable: "test-plugin"},
			},
		},
		Report: func(_ string, d analysis.Diagnostic) {
			diagnostics = append(diagnostics, d)
		},
	}

	_, err = Analyzer.Run(pass)
	if err != nil {
		t.Fatalf("run returned error: %v", err)
	}
	if len(diagnostics) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d (%v)", len(diagnostics), diagnostics)
	}
	if diagnostics[0].Name != govulncheckScanFailed.Name {
		t.Fatalf("expected %q diagnostic, got %q", govulncheckScanFailed.Name, diagnostics[0].Name)
	}
	if !strings.Contains(diagnostics[0].Detail, "is not a Go binary") {
		t.Fatalf("expected non-Go binary detail, got %q", diagnostics[0].Detail)
	}
}

func TestPluralY(t *testing.T) {
	if got := pluralY(1); got != "y" {
		t.Errorf("pluralY(1) = %q, want %q", got, "y")
	}
	if got := pluralY(2); got != "ies" {
		t.Errorf("pluralY(2) = %q, want %q", got, "ies")
	}
}

func writeCurrentTestBinary(t *testing.T, dst string) {
	t.Helper()

	testBinary, err := os.Executable()
	if err != nil {
		t.Fatalf("find test binary: %v", err)
	}
	testBinaryData, err := os.ReadFile(testBinary)
	if err != nil {
		t.Fatalf("read test binary: %v", err)
	}
	if err := os.WriteFile(dst, testBinaryData, 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
}
