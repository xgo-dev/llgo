package cl

import (
	"fmt"
	"go/ast"
	"go/types"
	"strings"

	"golang.org/x/tools/go/ssa"

	"github.com/xgo-dev/llgo/internal/directive"
)

// Preloading collects the linker names before type checking. Compare the Go
// signatures once the SSA package exists, including for uncalled implementations.
func validateCoroSignatures(pkg *ssa.Package) error {
	for _, member := range pkg.Members {
		impl, ok := member.(*ssa.Function)
		if !ok {
			continue
		}
		decl, _ := impl.Syntax().(*ast.FuncDecl)
		if decl == nil || decl.Doc == nil {
			continue
		}
		for _, item := range directive.ParseGroup(decl.Doc) {
			if item.Name != "llgo:coro" {
				continue
			}
			args := strings.Fields(item.Args)
			if len(args) == 0 {
				return fmt.Errorf("%s: //llgo:coro requires a target", pkg.Prog.Fset.Position(item.Pos))
			}
			target := pkg.Func(args[0])
			if target == nil || target.Signature.TypeParams().Len() != 0 {
				return fmt.Errorf("%s: //llgo:coro target %s must be a non-generic top-level function", pkg.Prog.Fset.Position(item.Pos), args[0])
			}
			if !types.Identical(impl.Signature, target.Signature) {
				return fmt.Errorf("%s: //llgo:coro signature of %s must match %s", pkg.Prog.Fset.Position(item.Pos), impl.Name(), target.Name())
			}
		}
	}
	return nil
}
