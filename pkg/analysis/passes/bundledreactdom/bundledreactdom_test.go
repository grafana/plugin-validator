package bundledreactdom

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

const (
	externalReact = `define(["@grafana/data","react","react-dom"],(e,t,n)=>{});`
	react19Client = "webpack://example-panel/../node_modules/react-dom/cjs/react-dom-client.production.js"
)

func runAnalyzer(t *testing.T, moduleJs string, sourceMaps map[string][]string) []*analysis.Diagnostic {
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
			modulejs.Analyzer: map[string][]byte{filepath.Join(archiveDir, "module.js"): []byte(moduleJs)},
		},
		Report: interceptor.ReportInterceptor(),
	})
	require.NoError(t, err)
	return interceptor.Diagnostics
}

func TestBundledReactDOMIsReported(t *testing.T) {
	for name, tc := range map[string]struct {
		moduleJs string
		mapFile  string
		source   string
	}{
		"react 19 client":   {externalReact, "module.js.map", react19Client},
		"react 18 renderer": {externalReact, "module.js.map", "webpack://example-panel/./node_modules/react-dom/cjs/react-dom.production.min.js"},
		"pnpm layout":       {externalReact, "module.js.map", "webpack://example-panel/./node_modules/.pnpm/react-dom@19.2.0_react@19.2.0/node_modules/react-dom/cjs/react-dom-client.development.js"},
		"lazy chunk":        {externalReact, "123.js.map", react19Client},
		"named define":      {`define("example-panel", ['react'], function(e){});`, "module.js.map", react19Client},
	} {
		t.Run(name, func(t *testing.T) {
			diagnostics := runAnalyzer(t, tc.moduleJs, map[string][]string{tc.mapFile: {"webpack://example-panel/./module.ts", tc.source}})
			require.Len(t, diagnostics, 1)
			require.Equal(t, "bundled-react-dom", diagnostics[0].Name)
			require.Equal(t, analysis.Warning, diagnostics[0].Severity)
			require.Equal(t, "The plugin bundles its own copy of React DOM", diagnostics[0].Title)
			require.Contains(t, diagnostics[0].Detail, tc.mapFile+" includes react-dom")
		})
	}
}

func TestReactDOMIsNotReported(t *testing.T) {
	for name, tc := range map[string]struct {
		moduleJs string
		source   string
	}{
		"react-dom is external":           {externalReact, `external amd "react-dom"`},
		"react 18 client wrapper":         {externalReact, "webpack://example-panel/./node_modules/react-dom/client.js"},
		"package with a similar name":     {externalReact, "webpack://example-panel/./node_modules/react-dom-factories/index.js"},
		"react is bundled as well":        {`define(["@grafana/data"],(e)=>{});`, react19Client},
		"only react/jsx-runtime external": {`define(["react/jsx-runtime"],(e)=>{});`, react19Client},
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, runAnalyzer(t, tc.moduleJs, map[string][]string{"module.js.map": {tc.source}}))
		})
	}
}

func TestMissingSourceMapIsNotReported(t *testing.T) {
	require.Empty(t, runAnalyzer(t, externalReact, nil))
}
