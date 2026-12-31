package bundledshareddeps

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/archive"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/modulejs"
	"github.com/grafana/plugin-validator/pkg/testpassinterceptor"
)

const react19Client = "webpack://example-panel/../node_modules/react-dom/cjs/react-dom-client.production.js"

func runAnalyzer(t *testing.T, sourceMaps map[string][]string) []*analysis.Diagnostic {
	t.Helper()
	archiveDir := t.TempDir()
	for name, sources := range sourceMaps {
		content, err := json.Marshal(map[string]any{"version": 3, "sources": sources})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(archiveDir, name), content, 0o600))
	}

	var interceptor testpassinterceptor.TestPassInterceptor
	_, err := Analyzer.Run(&analysis.Pass{
		AnalyzerName: Analyzer.Name,
		RootDir:      archiveDir,
		ResultOf: map[*analysis.Analyzer]any{
			archive.Analyzer:  archiveDir,
			modulejs.Analyzer: map[string][]byte{filepath.Join(archiveDir, "module.js"): nil},
		},
		Report: interceptor.ReportInterceptor(),
	})
	require.NoError(t, err)
	return interceptor.Diagnostics
}

func TestBundledSharedDependencyIsReported(t *testing.T) {
	for name, tc := range map[string]struct {
		mapFile string
		source  string
		dep     string
	}{
		"react 18":              {"module.js.map", "webpack://example-panel/./node_modules/react/cjs/react.production.min.js", "react"},
		"react 19":              {"module.js.map", "webpack://example-panel/./node_modules/react/cjs/react.production.js", "react"},
		"react-dom 18 renderer": {"module.js.map", "webpack://example-panel/./node_modules/react-dom/cjs/react-dom.production.min.js", "react-dom"},
		"react-dom 19 client":   {"module.js.map", react19Client, "react-dom"},
		"pnpm layout":           {"module.js.map", "webpack://example-panel/./node_modules/.pnpm/react-dom@19.2.0_react@19.2.0/node_modules/react-dom/cjs/react-dom-client.development.js", "react-dom"},
		"lazy chunk":            {"123.js.map", react19Client, "react-dom"},
		"@grafana/runtime":      {"module.js.map", "webpack://example-panel/./node_modules/@grafana/runtime/dist/esm/services/backendSrv.mjs", "@grafana/runtime"},
		"@grafana/data":         {"module.js.map", "webpack://example-panel/./node_modules/@grafana/data/dist/esm/index.mjs", "@grafana/data"},
	} {
		t.Run(name, func(t *testing.T) {
			diagnostics := runAnalyzer(t, map[string][]string{tc.mapFile: {"webpack://example-panel/./module.ts", tc.source}})
			require.Len(t, diagnostics, 1)
			require.Equal(t, "bundled-shared-dependency", diagnostics[0].Name)
			require.Equal(t, analysis.Warning, diagnostics[0].Severity)
			require.Equal(t, "The plugin bundles its own copy of "+tc.dep, diagnostics[0].Title)
			require.Contains(t, diagnostics[0].Detail, tc.mapFile+" includes "+tc.dep+", which Grafana provides at runtime.")
		})
	}
}

func TestEachDependencyIsReportedOnce(t *testing.T) {
	diagnostics := runAnalyzer(t, map[string][]string{
		"module.js.map": {react19Client, "webpack://example-panel/./node_modules/@grafana/data/dist/esm/index.mjs"},
		"123.js.map":    {react19Client},
	})
	titles := []string{}
	for _, d := range diagnostics {
		titles = append(titles, d.Title)
	}
	require.ElementsMatch(t, []string{
		"The plugin bundles its own copy of react-dom",
		"The plugin bundles its own copy of @grafana/data",
	}, titles)
}

func TestOtherSourcesAreNotReported(t *testing.T) {
	for name, source := range map[string]string{
		"external":                    `external amd "react-dom"`,
		"react-dom 18 client wrapper": "webpack://example-panel/./node_modules/react-dom/client.js",
		"react/jsx-runtime":           "webpack://example-panel/./node_modules/react/cjs/react-jsx-runtime.production.min.js",
		"similar package name":        "webpack://example-panel/./node_modules/react-dom-factories/index.js",
		"@grafana/ui":                 "webpack://example-panel/./node_modules/@grafana/ui/dist/esm/index.mjs",
		"harmless shared package":     "webpack://example-panel/./node_modules/lodash/lodash.js",
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, runAnalyzer(t, map[string][]string{"module.js.map": {source}}))
		})
	}
}

func TestMissingSourceMapIsNotReported(t *testing.T) {
	require.Empty(t, runAnalyzer(t, nil))
}
