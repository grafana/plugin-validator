package bundledreactdom

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/archive"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/modulejs"
	"github.com/grafana/plugin-validator/pkg/logme"
)

var (
	bundledReactDOM = &analysis.Rule{Name: "bundled-react-dom", Severity: analysis.Warning}

	// amdDependencies captures the dependency list of the AMD define call.
	amdDependencies = regexp.MustCompile(`\bdefine\(\s*(?:["'][^"']*["']\s*,\s*)?\[([^\]]*)\]`)
	reactDependency = regexp.MustCompile(`["']react["']`)

	// reactDOMRenderer only matches the renderer itself. In React 18,
	// react-dom/client.js is a small wrapper around the external react-dom, so
	// bundling that file alone is fine.
	reactDOMRenderer = regexp.MustCompile(
		`node_modules/react-dom/cjs/react-dom(?:-client)?\.(?:production|development|profiling)\b`,
	)
)

var Analyzer = &analysis.Analyzer{
	Name:     "bundledreactdom",
	Requires: []*analysis.Analyzer{archive.Analyzer, modulejs.Analyzer},
	Run:      run,
	Rules:    []*analysis.Rule{bundledReactDOM},
	ReadmeInfo: analysis.ReadmeInfo{
		Name:        "Bundled React DOM",
		Description: "Detects plugins that bundle their own React DOM while using the React provided by Grafana.",
	},
}

func run(pass *analysis.Pass) (any, error) {
	archiveDir, ok := pass.ResultOf[archive.Analyzer].(string)
	if !ok || archiveDir == "" {
		return nil, nil
	}
	modules, ok := pass.ResultOf[modulejs.Analyzer].(map[string][]byte)
	if !ok {
		return nil, nil
	}

	for modulePath, content := range modules {
		if !usesGrafanaReact(content) {
			continue
		}

		// Lazy-loaded chunks are emitted next to module.js.
		sourceMaps, err := filepath.Glob(filepath.Join(filepath.Dir(modulePath), "*.js.map"))
		if err != nil {
			return nil, err
		}
		for _, sourceMap := range sourceMaps {
			if !bundlesReactDOM(sourceMap) {
				continue
			}
			relPath, err := filepath.Rel(archiveDir, sourceMap)
			if err != nil {
				return nil, err
			}
			pass.ReportResult(
				pass.AnalyzerName,
				bundledReactDOM,
				"The plugin bundles its own copy of React DOM",
				fmt.Sprintf(
					"%s includes react-dom, but the plugin uses the React version provided by Grafana. "+
						"React and React DOM must be the same version, so the plugin can fail to load on Grafana versions that ship a different React version. "+
						"Keep react-dom in the externals of your bundler configuration and remove the import that pulls it in, usually react-dom/client. "+
						"Grafana only provides react-dom/client from version 13.0.0, so mark it as external only if your grafanaDependency is >=13.0.0.",
					relPath,
				),
			)
			break
		}
	}

	return nil, nil
}

func usesGrafanaReact(moduleJs []byte) bool {
	match := amdDependencies.FindSubmatch(moduleJs)
	return match != nil && reactDependency.Match(match[1])
}

func bundlesReactDOM(sourceMapPath string) bool {
	content, err := os.ReadFile(sourceMapPath)
	if err != nil {
		logme.DebugFln("could not read source map %s: %v", sourceMapPath, err)
		return false
	}
	var sourceMap struct {
		Sources []string `json:"sources"`
	}
	if err := json.Unmarshal(content, &sourceMap); err != nil {
		logme.DebugFln("could not parse source map %s: %v", sourceMapPath, err)
		return false
	}
	return slices.ContainsFunc(sourceMap.Sources, reactDOMRenderer.MatchString)
}
