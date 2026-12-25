package directive

import (
	"fmt"
	"go/ast"
	"go/token"
	"strconv"

	"github.com/xgo-dev/llgo/diag"
)

func lookupPublicBuiltin(op string) (BuiltinOp, bool) {
	switch op {
	case "asm":
		return BuiltinAsm, true
	case "syscall":
		return BuiltinSyscall, true
	case "volatileLoadUint8":
		return BuiltinVolatileLoadUint8, true
	case "volatileLoadUint16":
		return BuiltinVolatileLoadUint16, true
	case "volatileLoadUint32":
		return BuiltinVolatileLoadUint32, true
	case "volatileLoadUint64":
		return BuiltinVolatileLoadUint64, true
	case "volatileLoadUintptr":
		return BuiltinVolatileLoadUintptr, true
	case "volatileLoad":
		return BuiltinVolatileLoad, true
	case "volatileStoreUint8":
		return BuiltinVolatileStoreUint8, true
	case "volatileStoreUint16":
		return BuiltinVolatileStoreUint16, true
	case "volatileStoreUint32":
		return BuiltinVolatileStoreUint32, true
	case "volatileStoreUint64":
		return BuiltinVolatileStoreUint64, true
	case "volatileStoreUintptr":
		return BuiltinVolatileStoreUintptr, true
	case "volatileStore":
		return BuiltinVolatileStore, true
	default:
		return BuiltinNone, false
	}
}

func isValidSectionName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if c <= 0x20 || c == 0x7f || c == '"' || c == '\\' {
			return false
		}
	}
	return true
}

func isValidInterruptMode(mode string) bool {
	switch mode {
	case "default", "IRQ", "FIQ", "SWI", "ABORT", "UNDEF", "SError", "Debug", "machine", "supervisor", "user", "signal":
		return true
	default:
		return false
	}
}

func parseLLGoEmbeddedDirective(
	fset *token.FileSet,
	pos token.Pos,
	raw string,
	name string,
	args []string,
	att docAttachment,
	isAttached bool,
	inBody bool,
	add func(Directive),
	bag *diag.Bag,
) {
	switch name {
	case "section":
		if len(args) != 1 || !isValidSectionName(args[0]) {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:section requires exactly one valid section name: `//llgo:section .isr_vector`",
			})
			return
		}
		d := Directive{
			Kind:    KindLLGoSection,
			prefix:  PrefixLLGo,
			Pos:     pos,
			Raw:     raw,
			Section: args[0],
		}
		attachFuncOrSingleVar(fset, pos, "//llgo:section", att, isAttached, inBody, &d, bag)
		add(d)

	case "align":
		if len(args) != 1 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:align requires exactly one power-of-two byte alignment argument: `//llgo:align <N>`",
			})
			return
		}
		n, err := strconv.ParseInt(args[0], 10, 32)
		if err != nil || n < 1 || n > 65536 || n&(n-1) != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  fmt.Sprintf("invalid //llgo:align value %q: must be a power of two between 1 and 65536", args[0]),
			})
			return
		}
		d := Directive{
			Kind:   KindLLGoAlign,
			prefix: PrefixLLGo,
			Pos:    pos,
			Raw:    raw,
			Align:  int32(n),
		}
		if isAttached && !inBody && att.tok == token.VAR {
			if vs, ok := att.node.(*ast.ValueSpec); ok && len(vs.Names) == 1 {
				d.Target = vs
				d.LocalName = vs.Names[0].Name
			} else {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  "//llgo:align must apply to a single package-level variable declaration",
				})
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:align is only allowed on package-level var declarations",
			})
		}
		add(d)

	case "interrupt":
		mode := "default"
		if len(args) > 1 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:interrupt takes at most one optional mode argument (e.g. IRQ, FIQ, machine, supervisor, signal)",
			})
			return
		}
		if len(args) == 1 {
			if !isValidInterruptMode(args[0]) {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0101",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  fmt.Sprintf("invalid //llgo:interrupt mode %q", args[0]),
				})
				return
			}
			mode = args[0]
		}
		d := Directive{
			Kind:      KindLLGoInterrupt,
			prefix:    PrefixLLGo,
			Pos:       pos,
			Raw:       raw,
			Interrupt: mode,
		}
		if isAttached && !inBody && att.isFunc {
			fn := att.node.(*ast.FuncDecl)
			d.Target = fn
			if fn.Name != nil {
				d.LocalName = fn.Name.Name
			}
			if fn.Recv != nil {
				bag.Add(diag.Diagnostic{
					Code:     "LLGO0102",
					Severity: diag.SeverityError,
					Span:     spanFromPos(fset, pos),
					Message:  "//llgo:interrupt is only allowed on top-level functions (not methods)",
				})
			}
		} else {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0102",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:interrupt must immediately precede a top-level function declaration",
			})
		}
		add(d)

	case "weak":
		if len(args) != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:weak takes no arguments",
			})
			return
		}
		d := Directive{
			Kind:   KindLLGoWeak,
			prefix: PrefixLLGo,
			Pos:    pos,
			Raw:    raw,
		}
		attachFuncOrSingleVar(fset, pos, "//llgo:weak", att, isAttached, inBody, &d, bag)
		add(d)

	case "volatile":
		if len(args) != 0 {
			bag.Add(diag.Diagnostic{
				Code:     "LLGO0101",
				Severity: diag.SeverityError,
				Span:     spanFromPos(fset, pos),
				Message:  "//llgo:volatile takes no arguments",
			})
			return
		}
		d := Directive{
			Kind:   KindLLGoVolatile,
			prefix: PrefixLLGo,
			Pos:    pos,
			Raw:    raw,
		}
		attachFuncOrSingleVar(fset, pos, "//llgo:volatile", att, isAttached, inBody, &d, bag)
		add(d)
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
