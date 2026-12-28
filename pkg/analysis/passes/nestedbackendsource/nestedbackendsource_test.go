package nestedbackendsource

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/archive"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/metadata"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/nestedmetadata"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/sourcecode"
	"github.com/grafana/plugin-validator/pkg/testpassinterceptor"
)

// Both modules have the same name, like plugins created from the same template.
var (
	appSource = map[string]string{
		"go.mod":            "module example.com/my.plugin\n\ngo 1.25\n",
		"pkg/main.go":       "package main\n\nimport \"example.com/my.plugin/pkg/plugin\"\n\nfunc main() { plugin.Serve() }\n",
		"pkg/plugin/app.go": "package plugin\n\n//go:noinline\nfunc Serve() { println(\"app\") }\n",
	}
	datasourceSource = map[string]string{
		"go.mod":                   "module example.com/my.plugin\n\ngo 1.25\n",
		"pkg/main.go":              "package main\n\nimport \"example.com/my.plugin/pkg/plugin\"\n\nfunc main() { plugin.Serve() }\n",
		"pkg/plugin/datasource.go": "package plugin\n\n//go:noinline\nfunc Serve() { println(\"datasource\") }\n",
	}
)

func TestNestedBackendSource(t *testing.T) {
	archiveDir := t.TempDir()
	buildBackend(t, datasourceSource, filepath.Join(archiveDir, "datasource", "gpx_ds_linux_amd64"))

	tests := []struct {
		name    string
		modules map[string]map[string]string
		detail  string
	}{
		{
			name:    "source of the nested backend is missing",
			modules: map[string]map[string]string{".": appSource},
			detail:  "The backend declared in datasource/plugin.json was built from Go files that are not in the source code you provided: pkg/plugin/datasource.go. Make sure your source code URL covers every plugin in the archive.",
		},
		{
			name:    "no Go source at all",
			modules: nil,
			detail:  "The backend declared in datasource/plugin.json was built from Go files that are not in the source code you provided: pkg/main.go, pkg/plugin/datasource.go. Make sure your source code URL covers every plugin in the archive.",
		},
		{
			name:    "nested backend has its own module",
			modules: map[string]map[string]string{".": appSource, "datasource": datasourceSource},
		},
		{
			name:    "nested backend is built from the root module",
			modules: map[string]map[string]string{".": datasourceSource},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sourceDir := t.TempDir()
			for dir, files := range tc.modules {
				writeFiles(t, filepath.Join(sourceDir, dir), files)
			}

			diagnostics := runAnalyzer(t, archiveDir, sourceDir)

			if tc.detail == "" {
				require.Empty(t, diagnostics)
				return
			}
			require.Len(t, diagnostics, 1)
			require.Equal(t, "Missing source code for the backend of my-datasource", diagnostics[0].Title)
			require.Equal(t, tc.detail, diagnostics[0].Detail)
			require.Equal(t, analysis.Error, diagnostics[0].Severity)
		})
	}
}

func TestSummarize(t *testing.T) {
	require.Equal(t, "a, b, c, d, e", summarize([]string{"a", "b", "c", "d", "e"}))
	require.Equal(t, "a, b, c, d, e and 2 more", summarize([]string{"a", "b", "c", "d", "e", "f", "g"}))
}

func runAnalyzer(t *testing.T, archiveDir, sourceDir string) []*analysis.Diagnostic {
	t.Helper()
	var interceptor testpassinterceptor.TestPassInterceptor
	_, err := Analyzer.Run(&analysis.Pass{
		ResultOf: map[*analysis.Analyzer]any{
			archive.Analyzer:    archiveDir,
			sourcecode.Analyzer: sourceDir,
			nestedmetadata.Analyzer: nestedmetadata.Metadatamap{
				"plugin.json":            metadata.Metadata{ID: "my-app", Backend: true, Executable: "gpx_app"},
				"datasource/plugin.json": metadata.Metadata{ID: "my-datasource", Backend: true, Executable: "gpx_ds"},
			},
		},
		Report: interceptor.ReportInterceptor(),
	})
	require.NoError(t, err)
	return interceptor.Diagnostics
}

// buildBackend uses the same linker flags as the plugin SDK, which strip the symbols.
func buildBackend(t *testing.T, source map[string]string, output string) {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, source)
	cmd := exec.Command("go", "build", "-ldflags", "-s -w", "-o", output, "./pkg")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0", "GOWORK=off")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
}
