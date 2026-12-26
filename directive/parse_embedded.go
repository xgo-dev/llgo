package directive

import (
	"fmt"
	"go/ast"
	"go/token"

	"github.com/xgo-dev/llgo/diag"
)

func lookupPublicBuiltin(op string) (BuiltinOp, bool) {
	switch op {
	case "file":
		return BuiltinFile, true
	case "line":
		return BuiltinLine, true
	default:
		return BuiltinNone, false
	}
}

func lookupInternalBuiltin(op string) (BuiltinOp, bool) {
	switch op {
	case "syscall":
		return BuiltinSyscall, true
	default:
		return BuiltinNone, false
	}
}

func attachFuncOrSingleVar(
	fset *token.FileSet,
	pos token.Pos,
	dirName string,
	att docAttachment,
	isAttached bool,
	inBody bool,
	d *Directive,
	bag *diag.Bag,
) {
	if isAttached && !inBody {
		if att.isFunc {
			fn := att.node.(*ast.FuncDecl)
			d.Target = fn
			if fn.Name != nil {
				d.LocalName = fn.Name.Name
			}
			return
		}
		if att.tok == token.VAR {
			if vs, ok := att.node.(*ast.ValueSpec); ok {
				d.Target = vs
				if len(vs.Names) == 1 {
					d.LocalName = vs.Names[0].Name
					return
				}
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("%s must apply to a single package-level variable declaration", dirName),
				})
				return
			}
		}
	}
	bag.Add(diag.Diagnostic{
		Code:     "LLGO0102",
		Severity: diag.SeverityError,
		Span:     spanFromPos(fset, pos),
		Message:  fmt.Sprintf("%s must immediately precede a package-level function or variable declaration", dirName),
	})
}
