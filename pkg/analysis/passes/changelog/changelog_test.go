package changelog

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/archive"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/metadata"
	"github.com/grafana/plugin-validator/pkg/testpassinterceptor"
)

func TestChangelogNoChangelog(t *testing.T) {
	var interceptor testpassinterceptor.TestPassInterceptor
	pass := &analysis.Pass{
		RootDir: filepath.Join("./"),
		ResultOf: map[*analysis.Analyzer]interface{}{
			archive.Analyzer: filepath.Join("testdata", "no-changelog"),
		},
		Report: interceptor.ReportInterceptor(),
	}
	_, err := Analyzer.Run(pass)
	require.NoError(t, err)

	require.Len(t, interceptor.Diagnostics, 1)
	require.Equal(t, interceptor.Diagnostics[0].Severity, analysis.Warning)
	require.Equal(t, interceptor.Diagnostics[0].Title, "missing CHANGELOG.md")
}

func TestChangelogEmpty(t *testing.T) {
	var interceptor testpassinterceptor.TestPassInterceptor
	pass := &analysis.Pass{
		RootDir: filepath.Join("./"),
		ResultOf: map[*analysis.Analyzer]interface{}{
			archive.Analyzer: filepath.Join("testdata", "empty"),
		},
		Report: interceptor.ReportInterceptor(),
	}
	_, err := Analyzer.Run(pass)
	require.NoError(t, err)

	require.Len(t, interceptor.Diagnostics, 1)
	require.Equal(t, interceptor.Diagnostics[0].Severity, analysis.Warning)
	require.Equal(t, interceptor.Diagnostics[0].Title, "CHANGELOG.md is empty")
}

func TestChangelogValid(t *testing.T) {
	var interceptor testpassinterceptor.TestPassInterceptor
	pass := &analysis.Pass{
		RootDir: filepath.Join("./"),
		ResultOf: map[*analysis.Analyzer]interface{}{
			archive.Analyzer: filepath.Join("testdata", "valid"),
		},
		Report: interceptor.ReportInterceptor(),
	}
	_, err := Analyzer.Run(pass)
	require.NoError(t, err)

	require.Len(t, interceptor.Diagnostics, 0)
}

func TestChangelogVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		changelog string
		version   string
		missing   bool
	}{
		"heading":                {"# Changelog\n\n## 1.1.1\n\n- Fix", "1.1.1", false},
		"v prefix":               {"## v1.1.1 (2026-01-02)", "1.1.1", false},
		"link":                   {"## [1.1.1](https://example.com/releases/1.1.1)", "1.1.1", false},
		"end of a sentence":      {"Released as 1.1.1.", "1.1.1", false},
		"pre-release":            {"## 1.1.1-beta.2", "1.1.1-beta.2", false},
		"older versions only":    {"## 1.1.0\n\n## 0.5.2", "1.1.1", true},
		"only in a link target":  {"## [1.1.0]\n\n[1.1.1]: https://example.com/compare/v1.1.0...v1.1.1", "1.1.1", true},
		"heading and target":     {"## [1.1.1]\n\n[1.1.1]: https://example.com/releases/1.1.1", "1.1.1", false},
		"longer patch number":    {"## 1.1.10", "1.1.1", true},
		"longer major number":    {"## 11.1.1", "1.1.1", true},
		"unreplaced placeholder": {"## 1.1.0", "%VERSION%", false},
	} {
		t.Run(name, func(t *testing.T) {
			archiveDir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(archiveDir, "CHANGELOG.md"), []byte(tc.changelog), 0o600))

			var interceptor testpassinterceptor.TestPassInterceptor
			_, err := Analyzer.Run(&analysis.Pass{
				RootDir: archiveDir,
				ResultOf: map[*analysis.Analyzer]any{
					archive.Analyzer:  archiveDir,
					metadata.Analyzer: []byte(`{"id":"example-panel","info":{"version":"` + tc.version + `"}}`),
				},
				Report: interceptor.ReportInterceptor(),
			})
			require.NoError(t, err)

			if !tc.missing {
				require.Empty(t, interceptor.Diagnostics)
				return
			}
			require.Len(t, interceptor.Diagnostics, 1)
			require.Equal(t, "missing-changelog-version", interceptor.Diagnostics[0].Name)
			require.Equal(t, analysis.Warning, interceptor.Diagnostics[0].Severity)
			require.Equal(t, "CHANGELOG.md has no entry for version "+tc.version, interceptor.Diagnostics[0].Title)
		})
	}
}
