package toolcompile

import (
	"context"
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/compiler"
	"github.com/xgo-dev/llgo/types"
)

// WithChecks enables a compiler worker to validate explicit tool outputs.
func WithChecks(ctx context.Context) context.Context {
	return compiler.WithToolChecker(ctx, packageChecks{})
}

type packageChecks struct{}

func (packageChecks) ParseDiagnostics(src []byte, err error) []diag.Diagnostic {
	return compilerErrors(refineFileParseDiagnostics(src, err))
}

func (packageChecks) CheckSource(req *compiler.CompileRequest, fset *token.FileSet, files []*ast.File, dirs []*directive.FileDirectives) []diag.Diagnostic {
	opts := req.ToolChecks
	srcs := make([][]byte, len(req.Files))
	for i, src := range req.Files {
		srcs[i] = src.Contents()
		dirs[i] = filterIgnoredDirectiveDiagnostics(dirs[i], opts.Fieldtrack)
	}
	errs := checkImportPaths(fset, files, opts.NoLocalImports)
	errs = append(errs, checkCompileDirectives(fset, files, srcs, dirs, req.GoVersion, req.Scope, opts.Fieldtrack)...)
	return compilerErrors(errs)
}

func (packageChecks) CheckTypes(fset *token.FileSet, files []*ast.File, pkg *types.Package, info *gotypes.Info, cfg *types.Config, fieldtrack bool) []diag.Diagnostic {
	return compilerErrors(runTypePostChecks(fset, files, pkg, info, cfg.Target, fieldtrack, cfg.Importer))
}

func compilerErrors(errs []Diagnostic) []diag.Diagnostic {
	var out []diag.Diagnostic
	for _, d := range errs {
		out = append(out, diag.Diagnostic{
			Severity: diag.SeverityError,
			Span:     diag.Span{File: d.File, Line: d.Line, Col: d.Col},
			Message:  d.Message,
		})
	}
	return out
}
