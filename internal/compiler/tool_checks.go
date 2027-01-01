package compiler

import (
	"context"
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/types"
)

// ToolCheckOptions requests the extra checks for standalone package artifacts.
// Only the options cross the wire. The worker must provide its own checker.
type ToolCheckOptions struct {
	NoLocalImports bool
	UnlimitedErrs  bool
	Fieldtrack     bool
}

// ToolChecker runs on the compiler's existing syntax and type information.
// It is supplied by the standalone tool so ordinary builds retain their own
// validation policy and the compiler does not depend on the command package.
type ToolChecker interface {
	ParseDiagnostics(src []byte, err error) []diag.Diagnostic
	CheckSource(*CompileRequest, *token.FileSet, []*ast.File, []*directive.FileDirectives) []diag.Diagnostic
	CheckTypes(*token.FileSet, []*ast.File, *types.Package, *gotypes.Info, *types.Config, bool) []diag.Diagnostic
}

type toolCheckerKey struct{}

// WithToolChecker binds the checks used by explicit tool requests to ctx.
func WithToolChecker(ctx context.Context, checker ToolChecker) context.Context {
	return context.WithValue(ctx, toolCheckerKey{}, checker)
}
