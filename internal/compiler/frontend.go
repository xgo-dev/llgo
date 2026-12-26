package compiler

import (
	"context"
	"fmt"
	"go/ast"
	"go/scanner"
	"go/token"
	gotypes "go/types"
	"time"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/internal/plan9asm"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/types"
)

// SourceFile carries the effective contents after overlays and generation.
// Name is used for positions and need not exist on the compiler's filesystem.
type SourceFile struct {
	Name string
	Data []byte
}

// CompileRequest describes one package, with files in the driver's chosen
// order. DepExports includes the transitive exports needed to decode types.
type CompileRequest struct {
	PkgPath    string
	GoVersion  string
	Target     *target.Spec
	Scope      directive.PackageScope
	Files      []SourceFile
	Embeds     map[string][]byte
	DepExports map[string][]byte
	HasAsm     bool
	ExportOnly bool
}

// CompileOutput contains the frontend results that accompany the frozen GoIR.
// Diagnostics are available even if parsing or type checking fails.
type CompileOutput struct {
	HasGCRoots, HasTypelinks bool
	Diagnostics              []diag.Diagnostic
	ExportData               []byte
	ExportHash               [32]byte
	AsmSigs                  map[string]plan9asm.FuncSig
	AsmGoAsmH                string
	AsmSymAliases            map[string]string
	GoIRTime                 time.Duration
}

type CompileResult struct {
	CompileOutput
	Package *goir.Package // nil for export-only requests
}

// CompilePackage runs stages 1 and 2. CGo rewriting is a driver step that
// supplies the resulting Go files and any synthetic imports in the request.
func (*Local) CompilePackage(ctx context.Context, req *CompileRequest) (*CompileResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := req.validate(); err != nil {
		return nil, err
	}
	if len(req.Files) == 0 {
		return nil, fmt.Errorf("compile: no input files for %s", req.PkgPath)
	}
	res := &CompileResult{}
	fset := token.NewFileSet()
	files := make([]*ast.File, len(req.Files))
	dirs := make([]*directive.FileDirectives, len(req.Files))
	for i, src := range req.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data := src.Data
		if data == nil {
			// A zero-length byte slice can arrive as nil after decoding.
			// Passing nil to ParseFile would reopen the original file.
			data = []byte{}
		}
		pf, err := parser.ParseFile(fset, src.Name, data, req.Target.GOOS, req.Target.GOARCH, req.Scope)
		if err != nil {
			for _, fd := range dirs[:i] {
				res.Diagnostics = append(res.Diagnostics, fd.Diagnostics()...)
			}
			res.Diagnostics = append(res.Diagnostics, pf.Diagnostics()...)
			if list, ok := err.(scanner.ErrorList); ok {
				for _, e := range list {
					res.Diagnostics = append(res.Diagnostics, diag.Diagnostic{
						Severity: diag.SeverityError,
						Span:     diag.Span{File: e.Pos.Filename, Line: e.Pos.Line, Col: e.Pos.Column},
						Message:  e.Msg,
					})
				}
			}
			return res, fmt.Errorf("parse %s: %w", src.Name, err)
		}
		files[i], dirs[i] = pf.AST, pf.Directives
	}

	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
	}
	cfg := &types.Config{
		Target:    req.Target,
		GoVersion: req.GoVersion,
		Scope:     req.Scope,
		Importer:  types.ImporterFromExportData(req.DepExports, nil),
	}
	tpkg, err := cfg.Check(fset, req.PkgPath, files, dirs, info)
	// Check includes the directive diagnostics for every parsed file.
	if tpkg != nil {
		res.Diagnostics = tpkg.Diagnostics()
	}
	if err != nil {
		return res, fmt.Errorf("typecheck %s: %w", req.PkgPath, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	res.ExportData, res.ExportHash = tpkg.ExportData(), tpkg.ExportHash()
	if req.ExportOnly {
		return res, nil
	}
	if req.HasAsm {
		res.AsmSigs = plan9asm.ExtractSigs(req.PkgPath, files, dirs, info, req.Target)
		res.AsmGoAsmH = plan9asm.GenerateGoAsmHeader(tpkg)
		res.AsmSymAliases = plan9asm.ExtractSymAliases(dirs)
	}

	start := time.Now()
	res.Package, err = goir.BuildPackage(goir.BuildConfig{
		Dirs:         dirs,
		GOOS:         req.Target.GOOS,
		GOARCH:       req.Target.GOARCH,
		Scope:        req.Scope,
		GoWordSize:   req.Target.WordSize(),
		PhysAddrSize: req.Target.PtrSize(),
		EmbedFiles:   req.Embeds,
	}, tpkg, fset, files, info)
	if err != nil {
		return res, fmt.Errorf("goir %s: %w", req.PkgPath, err)
	}
	res.HasGCRoots = lower.HasGlobalGCRoots(res.Package)
	res.HasTypelinks = lower.HasTypelinks(res.Package)
	res.GoIRTime = time.Since(start)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return res, nil
}

func (req *CompileRequest) validate() error {
	if req == nil || req.Target == nil || req.PkgPath == "" || len(req.Files) == 0 {
		return fmt.Errorf("compile: package path, target and files are required")
	}
	return nil
}
