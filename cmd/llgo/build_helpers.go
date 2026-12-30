package main

import (
	"context"
	"fmt"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/cgo"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/packages"
)

// tryBuildNonMainPackages handles `llgo build` on non-main library packages
// (matching `go build ./libpkg` and `go build -o out.a file.go`) without
// attempting to link a main executable.
func tryBuildNonMainPackages(
	ctx context.Context,
	drv *dag.Driver,
	cfg build.Config,
	fl *cliFlags,
	patterns []string,
	stderr io.Writer,
) (handled bool, exitCode int) {
	if cfg.Mode != build.ModeExe {
		return false, 0
	}
	graph, err := drv.LoadPackageGraph(cfg, patterns...)
	if err != nil || graph == nil || len(graph.Roots) == 0 {
		return false, 0
	}
	for _, root := range graph.Roots {
		if root != nil && root.Name == "main" {
			return false, 0
		}
	}
	emitObj := cfg.OutputPath != "" && len(graph.Roots) == 1
	arts, metrics, err := drv.InspectPackages(ctx, cfg, emitObj, patterns...)
	if err != nil {
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return true, 1
	}
	if emitObj {
		root := graph.Roots[0]
		if art := arts[root.PkgPath]; art != nil && len(art.Object) > 0 {
			if info, statErr := os.Stat(cfg.OutputPath); statErr != nil || !info.IsDir() {
				if err := writeFileAtomic(cfg.OutputPath, art.Object, 0o644); err != nil {
					fmt.Fprintf(stderr, "llgo build: write %s: %v\n", cfg.OutputPath, err)
					return true, 1
				}
			}
		}
	}
	if fl.verbose {
		printMetrics(stderr, metrics)
	}
	return true, 0
}

// writeCExportHeaderIfNeeded writes the companion `<stem>.h` C header next to
// `-buildmode=c-shared` or `-buildmode=c-archive` outputs whenever the root
// package defines `//export` functions.
func writeCExportHeaderIfNeeded(
	ctx context.Context,
	drv *dag.Driver,
	cfg build.Config,
	outPath string,
	patterns []string,
) error {
	if outPath == "" || (cfg.Mode != build.ModeCShared && cfg.Mode != build.ModeCArchive) {
		return nil
	}
	graph, err := drv.LoadPackageGraph(cfg, patterns...)
	if err != nil || graph == nil || len(graph.Roots) == 0 {
		return nil
	}
	var root *packages.GraphNode
	for _, r := range graph.Roots {
		if r != nil {
			root = r
			break
		}
	}
	if root == nil || len(root.GoFiles) == 0 {
		return nil
	}
	spec := cfg.Target
	if spec == nil {
		return nil
	}
	fset := token.NewFileSet()
	parsed := make([]*parser.ParsedFile, 0, len(root.GoFiles))
	for _, gf := range root.GoFiles {
		src, readErr := os.ReadFile(gf)
		if readErr != nil {
			return readErr
		}
		pf, parseErr := parser.ParseFile(fset, gf, src, spec.GOOS, spec.GOARCH, root.Scope())
		if parseErr != nil {
			return parseErr
		}
		parsed = append(parsed, pf)
	}
	pa, _ := cgo.Analyze(ctx, parsed, cgo.AnalyzeOptions{
		Target: spec,
		Fset:   fset,
	})
	hdr := cgo.EmitExportHeader(spec, pa)
	if len(hdr) == 0 {
		return nil
	}
	ext := filepath.Ext(outPath)
	hdrPath := strings.TrimSuffix(outPath, ext) + ".h"
	return writeFileAtomic(hdrPath, hdr, 0o644)
}
