package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
)

func executeBuildSession(
	ctx context.Context,
	drv *dag.Driver,
	sess *build.Session,
	cfg build.Config,
	fl *cliFlags,
	patterns []string,
	stdout, stderr io.Writer,
) int {
	if handled, exitCode := tryBuildNonMainPackages(ctx, drv, cfg, fl, patterns, stderr); handled {
		return exitCode
	}
	res, err := sess.Build(ctx, patterns...)
	if err != nil {
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return 1
	}
	if err := writeCExportHeaderIfNeeded(ctx, drv, cfg, res.OutputPath, patterns); err != nil {
		fmt.Fprintf(stderr, "llgo build: write C export header: %v\n", err)
		return 1
	}
	if fl.verbose {
		printMetrics(stderr, drv.LastMetrics())
	}
	if _, err := finalizePostLinkArtifacts(res.OutputPath, cfg.Target, cfg, fl, stderr, stdout, true); err != nil {
		fmt.Fprintf(stderr, "llgo build: %v\n", err)
		return 1
	}
	return 0
}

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
	hdr, err := drv.EmitCExportHeader(ctx, cfg, patterns...)
	if err != nil || len(hdr) == 0 {
		return err
	}
	ext := filepath.Ext(outPath)
	hdrPath := strings.TrimSuffix(outPath, ext) + ".h"
	return writeFileAtomic(hdrPath, hdr, 0o644)
}
