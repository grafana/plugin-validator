package govulncheck

import (
	"bytes"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/archive"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/nestedmetadata"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/sourcecode"
	"github.com/grafana/plugin-validator/pkg/logme"
	"github.com/grafana/plugin-validator/pkg/scanprocess"
)

var (
	goRequirementRE = regexp.MustCompile(`requires go >= (?:go)?([0-9]+(?:\.[0-9]+){1,2})`)
	goVersionRE     = regexp.MustCompile(`go([0-9]+(?:\.[0-9]+){1,2})`)

	govulncheckNotInstalled  = &analysis.Rule{Name: "govulncheck-not-installed", Severity: analysis.Warning}
	govulncheckScanFailed    = &analysis.Rule{Name: "govulncheck-scan-failed", Severity: analysis.Error}
	govulncheckIssueFound    = &analysis.Rule{Name: "govulncheck-issue-found", Severity: analysis.Warning}
	govulncheckNoIssuesFound = &analysis.Rule{Name: "govulncheck-no-issues-found", Severity: analysis.OK}

	// The source scan runs on the validator's own Go toolchain, so its stdlib
	// findings and Go version requirements describe the validator, not the
	// plugin. The binary scan checks the Go the plugin was actually built with.
	govulncheckValidatorToolchainOutdated = &analysis.Rule{Name: "govulncheck-validator-toolchain-outdated", Severity: analysis.Warning}
	govulncheckToolchainUnsupported       = &analysis.Rule{Name: "govulncheck-toolchain-unsupported", Severity: analysis.Warning}
)

var Analyzer = &analysis.Analyzer{
	Name:     "govulncheck",
	Requires: []*analysis.Analyzer{archive.Analyzer, nestedmetadata.Analyzer, sourcecode.Analyzer},
	Run:      run,
	Rules: []*analysis.Rule{
		govulncheckNotInstalled,
		govulncheckScanFailed,
		govulncheckIssueFound,
		govulncheckNoIssuesFound,
		govulncheckValidatorToolchainOutdated,
		govulncheckToolchainUnsupported,
	},
	ReadmeInfo: analysis.ReadmeInfo{
		Name:         "Go Vulnerability Checker",
		Description:  "Scans Go backend source and plugin backend binaries for known vulnerabilities (govulncheck).",
		Dependencies: "[govulncheck](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck), `sourceCodeUri` for source scans",
	},
}

type scanFailure struct {
	detail string
	stderr string
}

// One advisory can affect several modules, each with its own fix version, such
// as stdlib and golang.org/x/net.
type vulnKey struct {
	id     string
	module string
}

type vulnInfo struct {
	id           string
	module       string
	fixedVersion string
}

func run(pass *analysis.Pass) (interface{}, error) {
	govulncheckBin, err := exec.LookPath("govulncheck")
	if err != nil {
		logme.Debugln("govulncheck not installed, skipping govulncheck analysis")
		if govulncheckNotInstalled.ReportAll {
			pass.ReportResult(
				pass.AnalyzerName,
				govulncheckNotInstalled,
				"govulncheck not installed",
				"Skipping govulncheck analysis",
			)
		}
		return nil, nil
	}

	scansPerformed := 0
	scanFailures := 0
	findingsReported := 0

	// Source scan: mirrors gosec's pattern of silently skipping when source
	// isn't provided. Scans whatever go.mod modules exist under the source
	// tree without gating on backend status.
	sourceCodeDir, ok := pass.ResultOf[sourcecode.Analyzer].(string)
	if ok && sourceCodeDir != "" {
		moduleDirs, err := goModuleDirs(sourceCodeDir)
		if err != nil {
			// Report as a diagnostic instead of returning an error: returning
			// an error here aborts the whole validator and skips every other
			// analyzer. Skip the source scan and continue with binary scans.
			scanFailures++
			pass.ReportResult(
				pass.AnalyzerName,
				govulncheckScanFailed,
				"govulncheck source scan failed",
				scanFailureDetail(sourceCodeDir, "", err),
			)
			moduleDirs = nil
		}
		sourceFindings := make(map[vulnKey]*vulnInfo)
		for _, moduleDir := range moduleDirs {
			stdout, failure, err := runGovulncheckJSON(govulncheckBin, moduleDir, moduleDir, "-json", "./...")
			if err != nil {
				scanFailures++
				pass.ReportResult(
					pass.AnalyzerName,
					govulncheckScanFailed,
					"govulncheck source scan failed",
					scanFailureDetail(moduleDir, "", err),
				)
				continue
			}
			if failure != nil {
				scanFailures++
				// Only the source scan loads the plugin's module with the
				// validator's toolchain, so only it can need a newer Go.
				if detail := goRequirementDetail(failure.stderr, localGoVersion()); detail != "" {
					pass.ReportResult(
						pass.AnalyzerName,
						govulncheckToolchainUnsupported,
						"govulncheck source scan skipped",
						detail,
					)
					continue
				}
				pass.ReportResult(
					pass.AnalyzerName,
					govulncheckScanFailed,
					"govulncheck source scan failed",
					failure.detail,
				)
				continue
			}
			scansPerformed++
			vulns, err := parseCalledFindings(bytes.NewReader(stdout))
			if err != nil {
				logme.Errorln("Error parsing govulncheck source output", "error", err)
				scanFailures++
				pass.ReportResult(
					pass.AnalyzerName,
					govulncheckScanFailed,
					"govulncheck source scan failed",
					scanFailureDetail(moduleDir, "", err),
				)
				continue
			}
			for key, info := range vulns {
				if sourceFindings[key] == nil || semver.Compare(info.fixedVersion, sourceFindings[key].fixedVersion) > 0 {
					sourceFindings[key] = info
				}
			}
		}
		findingsReported += len(sourceFindings)
		reportSourceFindings(pass, sourceFindings)
	}

	binaryFindings := make(map[vulnKey]*vulnInfo)
	binaryPaths, err := getBackendBinaries(pass)
	if err != nil {
		pass.ReportResult(
			pass.AnalyzerName,
			govulncheckScanFailed,
			"govulncheck binary scan failed",
			err.Error(),
		)
		return nil, nil
	}
	for _, binaryPath := range binaryPaths {
		stdout, failure, err := runGovulncheckJSON(govulncheckBin, "", filepath.Base(binaryPath), "-mode=binary", "-json", binaryPath)
		if err != nil {
			scanFailures++
			pass.ReportResult(
				pass.AnalyzerName,
				govulncheckScanFailed,
				fmt.Sprintf("govulncheck binary scan failed for %s", filepath.Base(binaryPath)),
				scanFailureDetail(filepath.Base(binaryPath), "", err),
			)
			continue
		}
		if failure != nil {
			scanFailures++
			pass.ReportResult(
				pass.AnalyzerName,
				govulncheckScanFailed,
				fmt.Sprintf("govulncheck binary scan failed for %s", filepath.Base(binaryPath)),
				failure.detail,
			)
			continue
		}
		scansPerformed++
		vulns, err := parseAllFindings(bytes.NewReader(stdout))
		if err != nil {
			logme.Errorln("Error parsing govulncheck binary output", "error", err)
			scanFailures++
			pass.ReportResult(
				pass.AnalyzerName,
				govulncheckScanFailed,
				fmt.Sprintf("govulncheck binary scan failed for %s", filepath.Base(binaryPath)),
				scanFailureDetail(filepath.Base(binaryPath), "", err),
			)
			continue
		}
		for key, info := range vulns {
			if binaryFindings[key] == nil {
				binaryFindings[key] = info
			}
		}
	}
	findingsReported += len(binaryFindings)
	reportBinaryFindings(pass, binaryFindings)

	if scansPerformed > 0 && scanFailures == 0 && findingsReported == 0 && govulncheckNoIssuesFound.ReportAll {
		pass.ReportResult(
			pass.AnalyzerName,
			govulncheckNoIssuesFound,
			"govulncheck reports no vulnerabilities",
			"",
		)
	}

	return nil, nil
}

func runGovulncheckJSON(govulncheckBin, dir, target string, args ...string) ([]byte, *scanFailure, error) {
	cmd := exec.Command(govulncheckBin, args...)
	cmd.Dir = dir
	cmd.Env = withLocalToolchain(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := scanprocess.Run(cmd)
	if err != nil {
		// Some govulncheck versions exit 3 when vulnerabilities are found.
		// Other non-zero exits are scanner failures, such as package loading
		// errors or unsupported binary formats.
		exitErr, isExit := err.(*exec.ExitError)
		if !isExit {
			logme.ErrorF("Error running govulncheck for %s: %v (stderr: %s)", target, err, stderr.String())
			return nil, nil, err
		}
		if exitErr.ExitCode() != 3 {
			logme.DebugFln("govulncheck scan failed for %s: %v (stderr: %s)", target, err, stderr.String())
			return nil, &scanFailure{detail: scanFailureDetail(target, stderr.String(), err), stderr: stderr.String()}, nil
		}
	}
	return stdout.Bytes(), nil, nil
}

// parseCalledFindings decodes the govulncheck `-json` NDJSON stream and
// returns vulns whose Finding contains a call-site frame (i.e. the vulnerable
// symbol is reachable from user code, not merely present in a transitive dep).
func parseCalledFindings(r io.Reader) (map[vulnKey]*vulnInfo, error) {
	dec := json.NewDecoder(r)
	called := make(map[vulnKey]*vulnInfo)
	for {
		var msg Message
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		if msg.Finding == nil || msg.Finding.OSV == "" {
			continue
		}
		if isCalled(msg.Finding) {
			key := vulnKey{id: msg.Finding.OSV, module: firstModule(msg.Finding.Trace)}
			if called[key] == nil {
				called[key] = &vulnInfo{id: key.id, module: key.module}
			}
			if semver.Compare(msg.Finding.FixedVersion, called[key].fixedVersion) > 0 {
				called[key].fixedVersion = msg.Finding.FixedVersion
			}
		}
	}
	return called, nil
}

func parseAllFindings(r io.Reader) (map[vulnKey]*vulnInfo, error) {
	dec := json.NewDecoder(r)
	found := make(map[vulnKey]*vulnInfo)
	for {
		var msg Message
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		if msg.Finding == nil || msg.Finding.OSV == "" {
			continue
		}
		key := vulnKey{id: msg.Finding.OSV, module: firstModule(msg.Finding.Trace)}
		if found[key] == nil {
			found[key] = &vulnInfo{id: key.id, module: key.module}
		}
		if semver.Compare(msg.Finding.FixedVersion, found[key].fixedVersion) > 0 {
			found[key].fixedVersion = msg.Finding.FixedVersion
		}
	}
	return found, nil
}

// isCalled returns true if the Finding's call trace includes a concrete
// call-site frame. govulncheck emits findings at three levels: module,
// package, and symbol/called; only symbol/called findings have a Position.
func isCalled(f *Finding) bool {
	for _, frame := range f.Trace {
		if frame.Position != nil && frame.Position.Filename != "" {
			return true
		}
	}
	return false
}

func pluralY(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}

func withLocalToolchain(env []string) []string {
	for i, value := range env {
		if strings.HasPrefix(value, "GOTOOLCHAIN=") {
			env[i] = "GOTOOLCHAIN=local"
			return env
		}
	}
	return append(env, "GOTOOLCHAIN=local")
}

func localGoVersion() string {
	cmd := exec.Command("go", "version")
	cmd.Env = withLocalToolchain(os.Environ())
	output, err := cmd.Output()
	if err != nil {
		return ""
	}
	matches := goVersionRE.FindStringSubmatch(string(output))
	if len(matches) == 0 {
		return ""
	}
	return "go" + matches[1]
}

func goRequirementDetail(stderr, supportedVersion string) string {
	matches := goRequirementRE.FindStringSubmatch(stderr)
	if len(matches) == 0 {
		return ""
	}

	required := "v" + matches[1]
	supported := strings.TrimPrefix(supportedVersion, "go")
	if supported == "" || semver.Compare("v"+supported, required) >= 0 {
		return ""
	}
	return fmt.Sprintf("Plugin source requires Go %s or later; this validator supports Go %s. The source scan was skipped until the validator is updated. Backend binary scans use the Go version the plugin was built with and are not affected.", matches[1], supported)
}

func scanFailureDetail(target, stderr string, err error) string {
	detail := strings.TrimSpace(stderr)
	if detail == "" && err != nil {
		detail = err.Error()
	}
	if detail == "" {
		detail = "govulncheck exited unsuccessfully without details."
	}
	if target != "" {
		detail = fmt.Sprintf("%s: %s", target, detail)
	}
	const maxDetailLen = 1000
	if len(detail) > maxDetailLen {
		return detail[:maxDetailLen] + "..."
	}
	return detail
}

func goModuleDirs(sourceCodeDir string) ([]string, error) {
	var moduleDirs []string
	err := filepath.WalkDir(sourceCodeDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "dist", "node_modules", "vendor":
				if path != sourceCodeDir {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if d.Name() == "go.mod" {
			moduleDirs = append(moduleDirs, filepath.Dir(path))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("error finding Go modules in %s: %w", sourceCodeDir, err)
	}
	sort.Strings(moduleDirs)
	return moduleDirs, nil
}

func getBackendBinaries(pass *analysis.Pass) ([]string, error) {
	archiveDir, ok := pass.ResultOf[archive.Analyzer].(string)
	if !ok || archiveDir == "" {
		return nil, nil
	}
	metadatamap, ok := pass.ResultOf[nestedmetadata.Analyzer].(nestedmetadata.Metadatamap)
	if !ok {
		return nil, nil
	}

	var binaries []string
	for pluginJSONPath, data := range metadatamap {
		if data.Executable == "" {
			continue
		}
		relativeTo := filepath.Join(archiveDir, filepath.Dir(pluginJSONPath))
		executable := data.Executable
		executableParentDir := filepath.Join(relativeTo, filepath.Dir(executable))
		executableName := filepath.Base(executable)

		entries, err := os.ReadDir(executableParentDir)
		if err != nil {
			return nil, fmt.Errorf("error reading backend binaries for %s: %w", pluginJSONPath, err)
		}
		var candidateErrors []string
		validForExecutable := 0
		for _, entry := range entries {
			if entry.IsDir() || !entry.Type().IsRegular() {
				continue
			}
			if !strings.HasPrefix(entry.Name(), executableName) {
				continue
			}
			path := filepath.Join(executableParentDir, entry.Name())
			ok, err := isGoBinaryCandidate(path)
			if err != nil {
				candidateErrors = append(candidateErrors, err.Error())
				continue
			}
			if !ok {
				continue
			}
			validForExecutable++
			binaries = append(binaries, path)
		}
		if validForExecutable == 0 && len(candidateErrors) > 0 {
			return nil, fmt.Errorf("no scannable Go backend binary found for %s: %s", pluginJSONPath, strings.Join(candidateErrors, "; "))
		}
	}
	sort.Strings(binaries)
	return binaries, nil
}

func isGoBinaryCandidate(path string) (bool, error) {
	_, err := buildinfo.ReadFile(path)
	if err == nil {
		return true, nil
	}
	return false, fmt.Errorf("%s is not a Go binary: %w", path, err)
}

func reportSourceFindings(pass *analysis.Pass, findings map[vulnKey]*vulnInfo) {
	if len(findings) == 0 {
		return
	}
	modGroups, stdlibGroup := splitGroups(groupByDep(findings))
	if stdlibGroup != nil {
		reportValidatorToolchainFindings(pass, stdlibGroup)
	}
	if len(modGroups) == 0 {
		return
	}
	lines := []string{"Update the following dependencies:"}
	for _, g := range modGroups {
		lines = append(lines, "• "+depVersion(g)+" ("+strings.Join(g.ids, ", ")+")")
	}
	vulnCount := countAdvisories(modGroups)
	lines = append(lines, "", "Run `govulncheck ./...` in your plugin source for full details.")
	pass.ReportResult(
		pass.AnalyzerName,
		govulncheckIssueFound,
		fmt.Sprintf("govulncheck source scan reports %d reachable vulnerabilit%s", vulnCount, pluralY(vulnCount)),
		strings.Join(lines, "\n"),
	)
}

// reportValidatorToolchainFindings reports stdlib findings from the source
// scan. They come from the Go toolchain inside the validator, so the plugin
// author cannot fix them. Stdlib vulnerabilities in the plugin's own build are
// caught by the binary scan, which reads the Go version from the binary.
func reportValidatorToolchainFindings(pass *analysis.Pass, stdlib *depGroup) {
	toolchain := "its Go toolchain"
	if v := localGoVersion(); v != "" {
		toolchain = v
	}
	pass.ReportResult(
		pass.AnalyzerName,
		govulncheckValidatorToolchainOutdated,
		fmt.Sprintf("The validator's Go toolchain has %d known stdlib vulnerabilit%s", len(stdlib.ids), pluralY(len(stdlib.ids))),
		fmt.Sprintf(
			"The source scan ran with the validator's %s, which is fixed in Go %s (%s). This is not a problem in your plugin and goes away when the validator is updated. Backend binary scans use the Go version the plugin was built with.",
			toolchain, goToolchainVersion(stdlib.fixedVersion), strings.Join(stdlib.ids, ", "),
		),
	)
}

func reportBinaryFindings(pass *analysis.Pass, findings map[vulnKey]*vulnInfo) {
	if len(findings) == 0 {
		return
	}
	groups := groupByDep(findings)
	vulnCount := countAdvisories(groups)
	modGroups, stdlibGroup := splitGroups(groups)
	var lines []string
	if stdlibGroup != nil {
		lines = append(lines, "Update Go toolchain to "+goToolchainVersion(stdlibGroup.fixedVersion)+" or later ("+strings.Join(stdlibGroup.ids, ", ")+")")
	}
	if len(modGroups) > 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, "Update the following dependencies:")
		for _, g := range modGroups {
			lines = append(lines, "• "+depVersion(g)+" ("+strings.Join(g.ids, ", ")+")")
		}
	}
	pass.ReportResult(
		pass.AnalyzerName,
		govulncheckIssueFound,
		fmt.Sprintf("govulncheck binary scan reports %d vulnerabilit%s", vulnCount, pluralY(vulnCount)),
		strings.Join(lines, "\n"),
	)
}

type depGroup struct {
	module       string
	fixedVersion string
	ids          []string
}

// groupByDep groups vulns by their vulnerable module, taking the maximum fix
// version per module so the user sees one upgrade target per dependency.
func groupByDep(findings map[vulnKey]*vulnInfo) []depGroup {
	byModule := make(map[string]*depGroup)
	for _, info := range findings {
		mod := info.module
		switch mod {
		case "std":
			mod = "stdlib"
		case "":
			// Not stdlib: an unattributed finding must stay a plugin issue
			// rather than be filed under the validator's toolchain.
			mod = "unknown module"
		}
		g, ok := byModule[mod]
		if !ok {
			byModule[mod] = &depGroup{module: mod, fixedVersion: info.fixedVersion, ids: []string{info.id}}
			continue
		}
		if semver.Compare(info.fixedVersion, g.fixedVersion) > 0 {
			g.fixedVersion = info.fixedVersion
		}
		g.ids = append(g.ids, info.id)
	}
	groups := make([]depGroup, 0, len(byModule))
	for _, g := range byModule {
		sort.Strings(g.ids)
		groups = append(groups, *g)
	}
	// Non-stdlib modules alphabetically first, stdlib last.
	sort.Slice(groups, func(i, j int) bool {
		if groups[i].module == "stdlib" {
			return false
		}
		if groups[j].module == "stdlib" {
			return true
		}
		return groups[i].module < groups[j].module
	})
	return groups
}

func countAdvisories(groups []depGroup) int {
	ids := make(map[string]struct{})
	for _, g := range groups {
		for _, id := range g.ids {
			ids[id] = struct{}{}
		}
	}
	return len(ids)
}

// goToolchainVersion strips the "v" prefix from a Go stdlib fix version for
// go.mod-compatible display (e.g. "v1.26.4" → "1.26.4"). Returns
// "unknown" when no fixed version is available so the output is never blank.
func goToolchainVersion(fixedVersion string) string {
	v := strings.TrimPrefix(fixedVersion, "v")
	if v == "" {
		return "unknown"
	}
	return v
}

// depVersion formats a module dep group for display, e.g. "golang.org/x/net v0.55.0".
// Falls back to "<module> (no fixed version)" when fixedVersion is absent.
func depVersion(g depGroup) string {
	if g.fixedVersion == "" {
		return g.module + " (no fixed version available)"
	}
	return g.module + " " + g.fixedVersion
}

// splitGroups separates module dep groups from the stdlib group.
func splitGroups(groups []depGroup) (modGroups []depGroup, stdlib *depGroup) {
	for i := range groups {
		if groups[i].module == "stdlib" {
			stdlib = &groups[i]
		} else {
			modGroups = append(modGroups, groups[i])
		}
	}
	return
}

// firstModule returns the first non-empty module in the trace. The govulncheck
// trace is ordered vulnerable-symbol-first → entry-point-last, so the first
// frame's module is the vulnerable dependency.
func firstModule(trace []Frame) string {
	for _, f := range trace {
		if f.Module != "" {
			return f.Module
		}
	}
	return ""
}
