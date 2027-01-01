package toolcompile

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
)

// emitToolPackage reads the selected files and dependency exports once. The
// compiler receives exactly these inputs, with no module or source importer.
func emitToolPackage(ctx context.Context, opts Options, spec *target.Spec, version string, fieldtrack bool) (*Result, error) {
	if opts.Emit != "package" && opts.Emit != "export" {
		return nil, fmt.Errorf("compile: unsupported -emit=%s", opts.Emit)
	}
	pkgPath := strings.TrimSpace(opts.PkgPath)
	if pkgPath == "" || opts.OutputPath == "" {
		return nil, fmt.Errorf("compile: -emit=%s requires -p and -o", opts.Emit)
	}
	if len(opts.IncludeDirs) != 0 || opts.LocalImportDir != "" {
		return nil, fmt.Errorf("compile: -emit=%s does not support -I or -D, use explicit -importcfg packagefile entries", opts.Emit)
	}
	if opts.Complete || opts.ShowRawFilename {
		return nil, fmt.Errorf("compile: -emit=%s does not support -complete or -L", opts.Emit)
	}

	resolve := func(name string) string {
		if name == "" || filepath.IsAbs(name) {
			return name
		}
		return filepath.Join(opts.Dir, name)
	}
	req := &compiler.CompileRequest{
		PkgPath: pkgPath, Target: spec, GoVersion: version,
		ExportOnly:   opts.Emit == "export",
		SnapshotOnly: opts.Emit == "package",
		ToolChecks: &compiler.ToolCheckOptions{
			NoLocalImports: opts.NoLocalImports,
			UnlimitedErrs:  opts.UnlimitedErrs,
			Fieldtrack:     fieldtrack,
		},
		RejectEmbed: opts.Emit == "package",
		TrimPath:    opts.TrimPath,
		Scope:       compileScope(pkgPath, opts.Std, opts.CompilingRT),
	}
	if opts.ImportCfg != "" {
		remap, paths := make(map[string]string), make(map[string]string)
		if err := parseImportCfg(resolve(opts.ImportCfg), remap, paths); err != nil {
			return nil, fmt.Errorf("compile: parse -importcfg %s: %w", opts.ImportCfg, err)
		}
		if len(remap) != 0 {
			return nil, fmt.Errorf("compile: -emit=%s does not support importmap in -importcfg", opts.Emit)
		}
		req.DepExports = make(map[string][]byte, len(paths))
		for _, path := range slices.Sorted(maps.Keys(paths)) {
			if opts.NoLocalImports && isRelativeImportPath(path) {
				return nil, fmt.Errorf("compile: local import %q is not allowed", path)
			}
			data, err := os.ReadFile(resolve(paths[path]))
			if err != nil {
				return nil, fmt.Errorf("compile: read packagefile for %s: %w", path, err)
			}
			if !bytes.HasPrefix(data, llgoExportMagic) {
				return nil, fmt.Errorf("compile: packagefile for %s must contain LLGo L1 export data", path)
			}
			req.DepExports[path] = data
		}
	}
	for _, name := range opts.Files {
		name = resolve(name)
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("compile: read %s: %w", name, err)
		}
		req.Files = append(req.Files, compiler.SourceFile{Name: name, Data: data})
	}

	c := opts.Compiler
	if c == nil {
		c = &compiler.Local{}
	}
	out, err := c.CompilePackage(WithChecks(ctx), req)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	res := &Result{}
	if out != nil && len(out.Diagnostics) != 0 {
		// Keep absolute paths in snapshots, but print the same input names as
		// plain tool compile. Leave other locations (e.g. //line) alone.
		names := make(map[string]string, len(req.Files))
		for i, src := range req.Files {
			names[src.Name] = opts.Files[i]
		}
		for _, d := range out.Diagnostics {
			if d.IsError() {
				file := d.Span.File
				if name, ok := names[file]; ok {
					file = name
				}
				res.Diagnostics = append(res.Diagnostics, Diagnostic{
					File: file, Line: d.Span.Line, Col: d.Span.Col, Message: d.Message,
				})
			}
		}
	}
	if len(res.Diagnostics) != 0 {
		if opts.HaltOnErr {
			res.Diagnostics = truncateAtFirstError(res.Diagnostics)
		}
		res.Failed = true
		return res, nil
	}
	if err != nil {
		return nil, err
	}
	if out == nil || (!req.ExportOnly && len(out.Snapshot) == 0 && out.Package == nil) {
		return nil, fmt.Errorf("compile: missing GoIR package for %s", pkgPath)
	}
	if !out.ToolChecksPassed {
		return nil, fmt.Errorf("compile: compiler did not confirm tool checks for %s", pkgPath)
	}
	snapshot := out.ExportData
	if !req.ExportOnly && len(out.Snapshot) != 0 {
		snapshot = out.Snapshot
	} else if !req.ExportOnly {
		snapshot, err = goir.EncodePackage(out.Package)
		if err != nil {
			return nil, fmt.Errorf("compile: encode %s: %w", pkgPath, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(resolve(opts.OutputPath), snapshot); err != nil {
		return nil, fmt.Errorf("compile: write output %s: %w", opts.OutputPath, err)
	}
	res.ExportData = out.ExportData
	return res, nil
}
