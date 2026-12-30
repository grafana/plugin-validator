package coderules

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/sourcecode"
	"github.com/grafana/plugin-validator/pkg/logme"
	"github.com/grafana/plugin-validator/pkg/scanprocess"
	"gopkg.in/yaml.v3"
)

//go:embed semgrep-rules.yaml
var semgrepRules string

const semgrepJobsEnv = "PLUGIN_VALIDATOR_SEMGREP_JOBS"

var (
	codeRulesViolationError = &analysis.Rule{
		Name:     "code-rules-violation-error",
		Severity: analysis.Error,
	}
	codeRulesViolationWarning = &analysis.Rule{
		Name:     "code-rules-violation-warning",
		Severity: analysis.Warning,
	}
	codeRulesUnparsedSource = &analysis.Rule{
		Name:     "code-rules-unparsed-source",
		Severity: analysis.Warning,
	}
	noCodeRulesViolations = &analysis.Rule{
		Name:     "no-code-rules-violations",
		Severity: analysis.OK,
	}
)

// semgrepRulesMap is populated at init() time by parsing the embedded semgrep-rules.yaml.
// It maps rule name (e.g. "code-rules-no-direct-css-imports") to its pre-registered *analysis.Rule
// so that initAnalyzers() can apply config overrides (severity, disabled, exceptions) before run().
var semgrepRulesMap = map[string]*analysis.Rule{}

var Analyzer = &analysis.Analyzer{
	Name:     "code-rules",
	Requires: []*analysis.Analyzer{sourcecode.Analyzer},
	Run:      run,
	Rules: []*analysis.Rule{
		codeRulesViolationError,
		codeRulesViolationWarning,
		codeRulesUnparsedSource,
		noCodeRulesViolations,
	},
	ReadmeInfo: analysis.ReadmeInfo{
		Name:         "Code Rules",
		Description:  "Checks for forbidden access to environment variables, file system or use of syscall module.",
		Dependencies: "[semgrep](https://github.com/returntocorp/semgrep), `sourceCodeUri`",
	},
}

type semgrepRuleEntry struct {
	ID       string `yaml:"id"`
	Severity string `yaml:"severity"`
	Metadata struct {
		PluginValidator struct {
			DisabledByDefault bool `yaml:"disabled-by-default"`
		} `yaml:"plugin-validator"`
	} `yaml:"metadata"`
}

type semgrepRulesFile struct {
	Rules []semgrepRuleEntry `yaml:"rules"`
}

func init() {
	var rulesFile semgrepRulesFile
	if err := yaml.Unmarshal([]byte(semgrepRules), &rulesFile); err != nil {
		panic(fmt.Sprintf("coderules: failed to parse embedded semgrep-rules.yaml: %v", err))
	}
	for _, entry := range rulesFile.Rules {
		var severity analysis.Severity
		switch strings.ToLower(entry.Severity) {
		case "error":
			severity = analysis.Error
		default:
			severity = analysis.Warning
		}
		ruleName := fmt.Sprintf("code-rules-%s", entry.ID)
		rule := &analysis.Rule{
			Name:              ruleName,
			Severity:          severity,
			DisabledByDefault: entry.Metadata.PluginValidator.DisabledByDefault,
		}
		semgrepRulesMap[ruleName] = rule
		Analyzer.Rules = append(Analyzer.Rules, rule)
	}
}

func run(pass *analysis.Pass) (any, error) {
	sourceCodeDir, ok := pass.ResultOf[sourcecode.Analyzer].(string)
	if !ok {
		// no source code for the validator
		return nil, nil
	}

	// check if there's a pkg folder inside the source code
	sourceCodePkgDir := filepath.Clean(fmt.Sprintf("%s/pkg/", sourceCodeDir))
	info, err := os.Stat(sourceCodePkgDir)
	// if there's a pkg folder, use it as the source code dir
	if err == nil && info.IsDir() {
		sourceCodeDir = sourceCodePkgDir
	}

	logme.DebugFln("source code dir: %s", sourceCodeDir)

	semgrepPath, err := getSemgrepPath()
	if err != nil {
		return nil, nil
	}

	logme.DebugFln("semgrep path: %s", semgrepPath)

	jobsArgs, err := semgrepJobsArgs()
	if err != nil {
		pass.ReportIncomplete("Invalid Semgrep configuration: " + err.Error())
		return nil, nil
	}

	semgrepRulesPath, cleanup, err := getSemgrepRulesPath()
	if err != nil {
		pass.ReportIncomplete("Could not prepare Semgrep rules: " + err.Error())
		return nil, nil
	}
	if cleanup != nil {
		defer cleanup()
	}
	logme.DebugFln("semgrep rules path: %s", semgrepRulesPath)

	// run semgrep against the source code
	semGrepArgs := []string{
		"--json",
		"--quiet",
		"--metrics",
		"off",
		"--disable-nosem",
		"--config",
		semgrepRulesPath,
	}
	semGrepArgs = append(semGrepArgs, jobsArgs...)
	semGrepArgs = append(semGrepArgs, sourceCodeDir)
	logme.DebugFln("semgrep args: %v", semGrepArgs)
	cmd := exec.Command(semgrepPath, semGrepArgs...)
	out, err := scanprocess.Output(cmd)
	if err != nil {
		pass.ReportIncomplete("Semgrep execution failed: " + err.Error())
		return nil, nil
	}
	// unmarshal semgrep output
	var semgrepResults SemgrepResults
	err = json.Unmarshal(out, &semgrepResults)
	if err != nil {
		pass.ReportIncomplete("Could not decode Semgrep output: " + err.Error())
		return nil, nil
	}
	if semgrepResults.Results == nil {
		pass.ReportIncomplete("Semgrep output is missing scan results")
		return nil, nil
	}
	// Semgrep can't parse some valid code. It skips that code and scans the rest, so
	// these errors are reported per file. Any other error (for example OOM) means the
	// scan is incomplete. Findings are separate entries in Results and are reported below.
	var scanErrors []SemgrepError
	var unparsedFiles []string
	for _, semgrepError := range semgrepResults.Errors {
		if semgrepError.Path == "" || !semgrepError.isParseError() {
			scanErrors = append(scanErrors, semgrepError)
			continue
		}
		file := semgrepError.Path
		if rel, err := filepath.Rel(sourceCodeDir, file); err == nil {
			file = rel
		}
		if !slices.Contains(unparsedFiles, file) {
			unparsedFiles = append(unparsedFiles, file)
		}
	}
	for _, file := range unparsedFiles {
		pass.ReportResult(
			pass.AnalyzerName,
			codeRulesUnparsedSource,
			fmt.Sprintf("Code rules could not check all of %s", file),
			"Semgrep could not parse some or all of this file, so that code was not checked. The code can still be valid.",
		)
	}
	if len(scanErrors) > 0 {
		detail := fmt.Sprintf("Semgrep reported %d scan errors: %s", len(scanErrors), scanErrors[0].Message)
		if len(detail) > 2048 {
			detail = detail[:2048]
		}
		pass.ReportIncomplete(detail)
	}

	violations := 0

	// report semgrep results
	for _, result := range semgrepResults.Results {
		var rule *analysis.Rule

		// Use CheckID to look up the pre-registered rule so that config overrides
		// (severity, disabled, exceptions) applied by initAnalyzers() are respected.
		if result.CheckID != "" {
			// Strip any namespace prefix from CheckID (e.g., "tmp.detect-console-logs" -> "detect-console-logs")
			// The prefix comes from semgrep's internal namespacing based on the rules file path/name
			checkID := result.CheckID
			if idx := strings.LastIndex(checkID, "."); idx != -1 {
				checkID = checkID[idx+1:]
			}
			ruleName := fmt.Sprintf("code-rules-%s", checkID)
			if r, ok := semgrepRulesMap[ruleName]; ok {
				rule = r
			} else {
				// Unknown rule not in semgrep-rules.yaml — fall back to a generic rule
				severity := strings.ToLower(result.Extra.Severity)
				var ruleSeverity analysis.Severity
				switch severity {
				case "error":
					ruleSeverity = analysis.Error
				default:
					ruleSeverity = analysis.Warning
				}
				rule = &analysis.Rule{Name: ruleName, Severity: ruleSeverity}
			}
		} else {
			// Fallback to generic rules if CheckID is missing
			// this shouldn't happen
			severity := strings.ToLower(result.Extra.Severity)
			switch severity {
			case "error":
				rule = codeRulesViolationError
			case "warning":
				rule = codeRulesViolationWarning
			default:
				rule = codeRulesViolationWarning
			}
		}

		pass.ReportResult(
			pass.AnalyzerName,
			rule,
			result.Extra.Message,
			fmt.Sprintf(
				"Code rule violation found in %s at line %d",
				result.Path,
				result.Start.Line,
			),
		)
		violations++
	}

	if violations == 0 && len(semgrepResults.Errors) == 0 && noCodeRulesViolations.ReportAll {
		noCodeRulesViolations.Severity = analysis.OK
		pass.ReportResult(
			pass.AnalyzerName,
			noCodeRulesViolations,
			"no code rules violations found",
			"semgrep didn't find any code rules violations",
		)
	}

	// no need to return anything
	return nil, nil

}

func semgrepJobsArgs() ([]string, error) {
	value := os.Getenv(semgrepJobsEnv)
	if value == "" {
		return nil, nil
	}

	jobs, err := strconv.Atoi(value)
	if err != nil || jobs < 1 {
		return nil, fmt.Errorf("%s must be a positive integer, got %q", semgrepJobsEnv, value)
	}

	return []string{"--jobs", strconv.Itoa(jobs)}, nil
}

func getSemgrepPath() (string, error) {
	path, err := exec.LookPath("semgrep")
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("semgrep not found in PATH")
	}
	return path, nil
}

func getSemgrepRulesPath() (string, func(), error) {
	if semgrepRules == "" {
		return "", nil, fmt.Errorf("semgrep rules not found")
	}
	// write semgrep rules to a temp file
	tmpFile, err := os.CreateTemp(os.TempDir(), "*semgrep-rules.yaml")
	if err != nil {
		return "", nil, err
	}
	_, err = tmpFile.WriteString(semgrepRules)
	if err != nil {
		return "", nil, err
	}
	return tmpFile.Name(), func() { os.Remove(tmpFile.Name()) }, nil

}
