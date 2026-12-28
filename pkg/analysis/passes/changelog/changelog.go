package changelog

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/archive"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/metadata"
)

var (
	missingChangelog        = &analysis.Rule{Name: "missing-changelog", Severity: analysis.Warning}
	missingChangelogVersion = &analysis.Rule{Name: "missing-changelog-version", Severity: analysis.Warning}
)

var Analyzer = &analysis.Analyzer{
	Name:     "changelog",
	Run:      run,
	Requires: []*analysis.Analyzer{archive.Analyzer, metadata.Analyzer},
	Rules:    []*analysis.Rule{missingChangelog, missingChangelogVersion},
	ReadmeInfo: analysis.ReadmeInfo{
		Name:        "Changelog",
		Description: "Ensures a `CHANGELOG.md` file exists within the zip file and mentions the plugin version.",
	},
}

func run(pass *analysis.Pass) (interface{}, error) {
	archiveDir, ok := pass.ResultOf[archive.Analyzer].(string)
	if !ok {
		return nil, nil
	}

	b, err := os.ReadFile(filepath.Join(archiveDir, "CHANGELOG.md"))
	if err != nil {
		if os.IsNotExist(err) {
			pass.ReportResult(pass.AnalyzerName, missingChangelog, "missing CHANGELOG.md", "A CHANGELOG.md is missing from the plugin archive.")
			return nil, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		pass.ReportResult(pass.AnalyzerName, missingChangelog, "CHANGELOG.md is empty", "A CHANGELOG.md file is empty.")
		return nil, nil
	}
	if missingChangelog.ReportAll {
		missingChangelog.Severity = analysis.OK
		pass.ReportResult(pass.AnalyzerName, missingChangelog, "CHANGELOG.md: exists and not empty", "")
	}

	if version := pluginVersion(pass); version != "" && !mentionsVersion(string(b), version) {
		pass.ReportResult(
			pass.AnalyzerName,
			missingChangelogVersion,
			fmt.Sprintf("CHANGELOG.md has no entry for version %s", version),
			"Users see the changelog in the plugin catalog. Add an entry that describes what changed in this version.",
		)
	}

	return b, nil
}

// pluginVersion returns an empty string when the version is unknown or is still
// the %VERSION% placeholder that the build replaces.
func pluginVersion(pass *analysis.Pass) string {
	metadataBody, ok := pass.ResultOf[metadata.Analyzer].([]byte)
	if !ok {
		return ""
	}
	var data metadata.Metadata
	if err := json.Unmarshal(metadataBody, &data); err != nil || strings.Contains(data.Info.Version, "%") {
		return ""
	}
	return data.Info.Version
}

// linkDefinition matches a Markdown link target line, such as "[1.1.1]: https://...".
var linkDefinition = regexp.MustCompile(`(?m)^ {0,3}\[[^\]]+\]:.*$`)

// mentionsVersion ignores link target lines, since they aren't shown to users.
// It only matches the whole version, so 1.1.1 isn't found in 1.1.10 or 11.1.1.
func mentionsVersion(changelog, version string) bool {
	pattern := `(?:^|[^0-9.])` + regexp.QuoteMeta(version) + `(?:$|[^0-9.]|\.(?:$|[^0-9]))`
	return regexp.MustCompile(pattern).MatchString(linkDefinition.ReplaceAllString(changelog, ""))
}
