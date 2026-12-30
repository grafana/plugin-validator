package coderules

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/sourcecode"
	"github.com/grafana/plugin-validator/pkg/testpassinterceptor"
	"github.com/stretchr/testify/require"
)

func TestIncompleteScan(t *testing.T) {
	for _, tc := range []struct{ name, output, command string }{
		{"exit failure", `{"results":[],"errors":[]}`, "exit 2"},
		{"killed", "", "kill -KILL $$"},
		{"invalid report", `not JSON`, ""},
		{"missing results", `{}`, ""},
		{"partial scan", `{"results":[],"errors":[{"type":"OutOfMemory","message":"memory limit reached"}]}`, ""},
		{"timeout", `{"results":[],"errors":[{"type":"Timeout","path":"src/a.ts","message":"timed out"}]}`, ""},
		{"no error type", `{"results":[],"errors":[{"path":"src/a.ts","message":"unknown"}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			script := "#!/bin/sh\nprintf '%s\\n' '" + tc.output + "'\n" + tc.command + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(directory, "semgrep"), []byte(script), 0755))
			t.Setenv("PATH", directory)
			var interceptor testpassinterceptor.TestPassInterceptor
			pass := &analysis.Pass{AnalyzerName: Analyzer.Name, ResultOf: map[*analysis.Analyzer]any{sourcecode.Analyzer: directory}, Report: interceptor.ReportInterceptor()}
			_, err := run(pass)
			require.NoError(t, err)
			require.Len(t, interceptor.Diagnostics, 1)
			require.Equal(t, "scan-incomplete", interceptor.Diagnostics[0].Name)
			require.Equal(t, analysis.Error, interceptor.Diagnostics[0].Severity)
		})
	}
}

func TestUnparsedSource(t *testing.T) {
	directory := t.TempDir()
	partial := `{"type":["PartialParsing",[]],"path":"` + directory + `/src/a.tsx","message":"partial"}`
	syntax := `{"type":"Syntax error","path":"` + directory + `/src/b.tsx","message":"syntax"}`
	finding := `{"check_id":"detect-console-logs","path":"src/c.ts","extra":{"message":"found"}}`
	output := `{"results":[` + finding + `],"errors":[` + partial + `,` + partial + `,` + syntax + `]}`
	script := "#!/bin/sh\nprintf '%s\\n' '" + output + "'\n"
	require.NoError(t, os.WriteFile(filepath.Join(directory, "semgrep"), []byte(script), 0755))
	t.Setenv("PATH", directory)
	var interceptor testpassinterceptor.TestPassInterceptor
	pass := &analysis.Pass{AnalyzerName: Analyzer.Name, ResultOf: map[*analysis.Analyzer]any{sourcecode.Analyzer: directory}, Report: interceptor.ReportInterceptor()}
	_, err := run(pass)
	require.NoError(t, err)
	require.Equal(t, []string{
		"Code rules could not check all of src/a.tsx",
		"Code rules could not check all of src/b.tsx",
		"found",
	}, interceptor.GetTitles())
	require.Equal(t, analysis.Warning, interceptor.Diagnostics[0].Severity)
	require.Equal(t, "code-rules-unparsed-source", interceptor.Diagnostics[0].Name)
}
