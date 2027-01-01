package dag

import (
	"context"
	"fmt"
	"go/token"
	"os"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/cgo"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/packages"
)

// EmitCExportHeader generates the C export header declaring all //export
// functions in the root package for -buildmode=c-shared and -buildmode=c-archive
// builds. Returns nil if the root package declares no C exports.
func (d *Driver) EmitCExportHeader(ctx context.Context, cfg build.Config, patterns ...string) ([]byte, error) {
	if cfg.Mode != build.ModeCShared && cfg.Mode != build.ModeCArchive {
		return nil, nil
	}
	spec, err := d.resolveTarget(cfg.Target)
	if err != nil || spec == nil {
		return nil, err
	}
	userOverlay, err := effectiveUserOverlay(cfg)
	if err != nil {
		return nil, err
	}
	graph, err := d.LoadPackageGraph(cfg, patterns...)
	if err != nil || graph == nil || len(graph.Roots) == 0 {
		return nil, err
	}
	var root *packages.GraphNode
	for _, r := range graph.Roots {
		if r != nil {
			root = r
			break
		}
	}
	if root == nil || len(root.GoFiles) == 0 {
		return nil, nil
	}

	fset := token.NewFileSet()
	parsed := make([]*parser.ParsedFile, 0, len(root.GoFiles))
	hasGoExport := false
	for _, gf := range root.GoFiles {
		var src []byte
		if data, ok := lookupOverlay(gf, root, userOverlay); ok {
			if data == nil {
				continue
			}
			src = data
		} else {
			var readErr error
			src, readErr = os.ReadFile(gf)
			if readErr != nil {
				return nil, readErr
			}
		}
		pf, parseErr := parser.ParseFile(fset, gf, src, spec.GOOS, spec.GOARCH, root.Scope())
		if parseErr != nil {
			return nil, parseErr
		}
		if !hasGoExport && pf.Directives != nil {
			for _, dir := range pf.Directives.All() {
				if dir.Kind == directive.KindGoExport {
					hasGoExport = true
					break
				}
			}
		}
		parsed = append(parsed, pf)
	}
	if !hasGoExport {
		return nil, nil
	}

	analyzeOpts := cgo.AnalyzeOptions{
		Target: spec,
		Fset:   fset,
	}
	isFullCgo := cgo.Classify(parsed) == cgo.ModeFull
	if isFullCgo {
		cacheDir := strings.TrimSpace(cfg.CacheDir)
		if cacheDir == "" && d.diskCache != nil {
			cacheDir = d.diskCache.Dir()
		}
		nativeTC, tcErr := d.resolveNativeToolchain(cfg, spec, cacheDir)
		if tcErr != nil {
			return nil, fmt.Errorf("dag: resolve native toolchain for export header %s: %w", root.PkgPath, tcErr)
		}
		flags, flagDiags := cgo.ResolveFlags(ctx, parsed, cgo.FlagOptions{
			PkgDir: root.Dir,
			Target: spec,
			Native: nativeTC,
			Fset:   fset,
		})
		for _, item := range flagDiags {
			if item.IsError() {
				return nil, fmt.Errorf("dag: export header flags %s: %s", root.PkgPath, item.Error())
			}
		}
		analyzeOpts.Flags = flags
		analyzeOpts.HeaderProbe = &pkgDirHeaderProbe{
			inner: &cgo.ClangHeaderProbe{Native: nativeTC, Dir: root.Dir},
			dir:   root.Dir,
		}
	}

	pa, diags := cgo.Analyze(ctx, parsed, analyzeOpts)
	if isFullCgo {
		for _, item := range diags {
			if item.IsError() {
				return nil, fmt.Errorf("dag: export header %s: %s", root.PkgPath, item.Error())
			}
		}
	}
	return cgo.EmitExportHeader(spec, pa), nil
}
