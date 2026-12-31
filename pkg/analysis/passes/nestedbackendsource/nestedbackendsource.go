package nestedbackendsource

import (
	"debug/buildinfo"
	"debug/elf"
	"debug/gosym"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"golang.org/x/mod/modfile"

	"github.com/grafana/plugin-validator/pkg/analysis"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/archive"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/nestedmetadata"
	"github.com/grafana/plugin-validator/pkg/analysis/passes/sourcecode"
	"github.com/grafana/plugin-validator/pkg/logme"
)

var nestedBackendSourceMissing = &analysis.Rule{
	Name:     "nested-backend-source-missing",
	Severity: analysis.Error,
}

var Analyzer = &analysis.Analyzer{
	Name: "nestedbackendsource",
	Requires: []*analysis.Analyzer{
		archive.Analyzer,
		nestedmetadata.Analyzer,
		sourcecode.Analyzer,
	},
	Run:   run,
	Rules: []*analysis.Rule{nestedBackendSourceMissing},
	ReadmeInfo: analysis.ReadmeInfo{
		Name:         "Nested Backend Source",
		Description:  "Checks that the source code includes the Go files compiled into the backends of nested plugins.",
		Dependencies: "`sourceCodeUri`",
	},
}

func run(pass *analysis.Pass) (any, error) {
	archiveDir, ok := pass.ResultOf[archive.Analyzer].(string)
	if !ok {
		return nil, nil
	}
	sourceCodeDir, ok := pass.ResultOf[sourcecode.Analyzer].(string)
	if !ok {
		return nil, nil
	}
	metadatamap, ok := pass.ResultOf[nestedmetadata.Analyzer].(nestedmetadata.Metadatamap)
	if !ok {
		return nil, nil
	}

	for pluginJSONPath, data := range metadatamap {
		// gomanifest covers the main plugin.
		if pluginJSONPath == nestedmetadata.MainPluginJson || !data.Backend || data.Executable == "" {
			continue
		}

		binary, err := readLinuxBinary(
			filepath.Join(archiveDir, filepath.Dir(pluginJSONPath), data.Executable),
		)
		if err != nil {
			logme.DebugFln("nestedbackendsource: %s: %s", pluginJSONPath, err)
			continue
		}

		missing, err := missingFiles(binary, sourceCodeDir)
		if err != nil {
			return nil, err
		}
		if len(missing) == 0 {
			continue
		}
		pass.ReportResult(
			pass.AnalyzerName,
			nestedBackendSourceMissing,
			fmt.Sprintf("Missing source code for the backend of %s", data.ID),
			fmt.Sprintf(
				"The backend declared in %s was built from Go files that are not in the source code you provided: %s. Make sure your source code URL covers every plugin in the archive.",
				pluginJSONPath,
				summarize(missing),
			),
		)
	}

	return nil, nil
}

func summarize(files []string) string {
	const shown = 5
	if len(files) <= shown {
		return strings.Join(files, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(files[:shown], ", "), len(files)-shown)
}

type goBinary struct {
	module string
	// files are the module's compiled Go files, relative to the module root.
	files []string
}

func readLinuxBinary(executable string) (*goBinary, error) {
	candidates, err := doublestar.FilepathGlob(executable + "*")
	if err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		f, err := elf.Open(candidate)
		if err != nil {
			continue
		}
		defer f.Close()
		return readGoBinary(candidate, f)
	}
	return nil, errors.New("no linux binary found")
}

func readGoBinary(binaryPath string, f *elf.File) (*goBinary, error) {
	info, err := buildinfo.ReadFile(binaryPath)
	if err != nil {
		return nil, err
	}
	module := info.Main.Path
	if module == "" {
		return nil, errors.New("no module in build info")
	}

	pclntab, text := f.Section(".gopclntab"), f.Section(".text")
	if pclntab == nil || text == nil {
		return nil, errors.New("no function table")
	}
	lines, err := pclntab.Data()
	if err != nil {
		return nil, err
	}
	// The function table stays in the binary when symbols are stripped with -ldflags "-s -w".
	table, err := gosym.NewTable(nil, gosym.NewLineTable(lines, text.Addr))
	if err != nil {
		return nil, err
	}

	var files []string
	for i := range table.Funcs {
		fn := &table.Funcs[i]
		// The linker escapes dots in the last element of an import path.
		pkg := strings.ReplaceAll(fn.PackageName(), "%2e", ".")
		if pkg == "main" {
			pkg = info.Path
		}
		if pkg != module && !strings.HasPrefix(pkg, module+"/") {
			continue
		}
		file, _, _ := table.PCToLine(fn.Entry)
		name := path.Base(strings.ReplaceAll(file, "\\", "/"))
		if !strings.HasSuffix(name, ".go") || name == "_cgo_gotypes.go" {
			continue
		}
		files = append(files, path.Join(strings.TrimPrefix(pkg, module), name))
	}
	for i := range files {
		files[i] = strings.TrimPrefix(files[i], "/")
	}
	slices.Sort(files)
	return &goBinary{module: module, files: slices.Compact(files)}, nil
}

// missingFiles returns the compiled files that are not in the source code. Plugins
// created from the same template can share a module name, so when several modules match,
// the one with the fewest missing files is the binary's source.
func missingFiles(binary *goBinary, sourceCodeDir string) ([]string, error) {
	goMods, err := doublestar.FilepathGlob(sourceCodeDir + "/**/go.mod")
	if err != nil {
		return nil, err
	}

	missing := binary.files
	for _, goMod := range goMods {
		content, err := os.ReadFile(goMod)
		if err != nil {
			return nil, err
		}
		if modfile.ModulePath(content) != binary.module {
			continue
		}
		var notFound []string
		for _, file := range binary.files {
			if _, err := os.Stat(filepath.Join(filepath.Dir(goMod), file)); err != nil {
				notFound = append(notFound, file)
			}
		}
		if len(notFound) < len(missing) {
			missing = notFound
		}
	}
	return missing, nil
}
