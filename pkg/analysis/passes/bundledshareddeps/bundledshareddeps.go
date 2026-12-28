package bundledshareddeps

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/archive"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/modulejs"
	"github.com/grafana/plugin-validator/pkg/logme"
)

var bundledSharedDependency = &analysis.Rule{Name: "bundled-shared-dependency", Severity: analysis.Warning}

type sharedDependency struct {
	name   string
	source *regexp.Regexp
	reason string
	fix    string
}

// sharedDependencies only lists packages that can break the plugin when it
// ships its own copy. Grafana shares more packages, such as rxjs and lodash,
// but a second copy of those is harmless.
var sharedDependencies = []sharedDependency{
	{
		name:   "react",
		source: regexp.MustCompile(`node_modules/react/cjs/react\.(?:production|development)\b`),
		reason: "Grafana renders plugins with its own React, so hooks from a second copy can fail.",
		fix:    "Add react to the externals in your bundler configuration.",
	},
	{
		name: "react-dom",
		// Only match the renderer. In React 18, react-dom/client.js is a small
		// wrapper around the external react-dom, so bundling it alone is fine.
		source: regexp.MustCompile(`node_modules/react-dom/cjs/react-dom(?:-client)?\.(?:production|development|profiling)\b`),
		reason: "React and React DOM must be the same version, so the plugin can fail to load on Grafana versions that ship a different React version.",
		fix: "Keep react-dom in the externals of your bundler configuration and remove the import that pulls it in, usually react-dom/client. " +
			"Grafana only provides react-dom/client from version 13.0.0, so mark it as external only if your grafanaDependency is >=13.0.0.",
	},
	{
		name:   "@grafana/runtime",
		source: regexp.MustCompile(`node_modules/@grafana/runtime/dist/`),
		reason: "Grafana only sets up its own copy, so functions such as getBackendSrv() return undefined in the bundled one.",
		fix:    "Add @grafana/runtime to the externals in your bundler configuration.",
	},
	{
		name:   "@grafana/data",
		source: regexp.MustCompile(`node_modules/@grafana/data/dist/`),
		reason: "The bundled copy has its own registries, without the transformations and editors that Grafana registers in the shared one.",
		fix:    "Add @grafana/data to the externals in your bundler configuration.",
	},
}

var Analyzer = &analysis.Analyzer{
	Name:     "bundledshareddeps",
	Requires: []*analysis.Analyzer{archive.Analyzer, modulejs.Analyzer},
	Run:      run,
	Rules:    []*analysis.Rule{bundledSharedDependency},
	ReadmeInfo: analysis.ReadmeInfo{
		Name:        "Bundled Shared Dependencies",
		Description: "Detects plugins that bundle their own copy of `react`, `react-dom`, `@grafana/runtime` or `@grafana/data` instead of using the one provided by Grafana.",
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

	for _, modulePath := range slices.Sorted(maps.Keys(modules)) {
		// Lazy-loaded chunks are emitted next to module.js.
		sourceMaps, err := filepath.Glob(filepath.Join(filepath.Dir(modulePath), "*.js.map"))
		if err != nil {
			return nil, err
		}

		reported := map[string]bool{}
		for _, sourceMap := range sourceMaps {
			relPath, err := filepath.Rel(archiveDir, sourceMap)
			if err != nil {
				return nil, err
			}
			sources := readSources(sourceMap)
			for _, dep := range sharedDependencies {
				if reported[dep.name] || !slices.ContainsFunc(sources, dep.source.MatchString) {
					continue
				}
				reported[dep.name] = true
				pass.ReportResult(
					pass.AnalyzerName,
					bundledSharedDependency,
					fmt.Sprintf("The plugin bundles its own copy of %s", dep.name),
					fmt.Sprintf("%s includes %s, which Grafana provides at runtime. %s %s", relPath, dep.name, dep.reason, dep.fix),
				)
			}
		}
	}

	return nil, nil
}

func readSources(sourceMapPath string) []string {
	content, err := os.ReadFile(sourceMapPath)
	if err != nil {
		logme.DebugFln("could not read source map %s: %v", sourceMapPath, err)
		return nil
	}
	var sourceMap struct {
		Sources []string `json:"sources"`
	}
	if err := json.Unmarshal(content, &sourceMap); err != nil {
		logme.DebugFln("could not parse source map %s: %v", sourceMapPath, err)
		return nil
	}
	return sourceMap.Sources
}
