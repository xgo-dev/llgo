package dag

import (
	"context"
	"go/token"
	"os"

	"github.com/xgo-dev/llgo/build"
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
	graph, err := d.LoadPackageGraph(cfg, patterns...)
	if err != nil || graph == nil || len(graph.Roots) == 0 {
		return nil, nil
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
	for _, gf := range root.GoFiles {
		src, readErr := os.ReadFile(gf)
		if readErr != nil {
			return nil, readErr
		}
		pf, parseErr := parser.ParseFile(fset, gf, src, spec.GOOS, spec.GOARCH, root.Scope())
		if parseErr != nil {
			return nil, parseErr
		}
		parsed = append(parsed, pf)
	}
	pa, _ := cgo.Analyze(ctx, parsed, cgo.AnalyzeOptions{
		Target: spec,
		Fset:   fset,
	})
	return cgo.EmitExportHeader(spec, pa), nil
}
