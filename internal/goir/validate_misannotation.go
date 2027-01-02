package goir

import (
	"fmt"
	"go/ast"
	"go/token"
	gotypes "go/types"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/types"
)

// validateMisannotations enforces default-on compile-time diagnostics for
// hazardous //llgo:nonblocking annotations on regular Go functions, native
// callback-taking external C/stdcall declarations, and known blocking or
// reentrant OS/libc/Win32 symbols.
func (b *pkgBuilder) validateMisannotations() error {
	seen := make(map[*gotypes.Func]bool)

	// 1. Check all AST function/method declarations carrying //llgo:nonblocking
	// directly in directives (covering init(), generic functions, methods, and
	// ordinary package functions).
	for _, fd := range b.dirs {
		if fd == nil {
			continue
		}
		for _, d := range fd.All() {
			if d.Kind != directive.KindLLGoNonBlocking {
				continue
			}
			fnDecl, ok := d.Target.(*ast.FuncDecl)
			if !ok || fnDecl == nil || fnDecl.Name == nil {
				continue
			}
			pos := b.formatPos(d.Pos)
			if fnDecl.Recv == nil && (fnDecl.Name.Name == "init" || fnDecl.Name.Name == "_") {
				return fmt.Errorf("LLGO0170: %s: //llgo:nonblocking is only permitted on external C/stdcall declarations (not Go function %s)", pos, fnDecl.Name.Name)
			}
			fnObj, _ := b.info.Defs[fnDecl.Name].(*gotypes.Func)
			if fnObj == nil {
				return fmt.Errorf("LLGO0170: %s: //llgo:nonblocking is only permitted on external C/stdcall declarations (not Go function %s)", pos, fnDecl.Name.Name)
			}
			seen[fnObj] = true
			if err := b.validateNonBlockingFunc(fnObj, fnDecl, pos); err != nil {
				return err
			}
		}
	}

	// 2. Also check any function carrying PolicyNonBlocking via types.Object
	// metadata (for example //llgo:nonblocking inherited via type-checker state).
	for _, fn := range b.funcOrder {
		if seen[fn] {
			continue
		}
		if b.funcPolicy[fn]&PolicyNonBlocking == 0 {
			continue
		}
		seen[fn] = true
		decl := b.funcDecls[fn]
		pos := b.formatPos(fn.Pos())
		if err := b.validateNonBlockingFunc(fn, decl, pos); err != nil {
			return err
		}
	}
	return nil
}

func (b *pkgBuilder) validateNonBlockingFunc(fn *gotypes.Func, decl *ast.FuncDecl, pos string) error {
	obj := b.tpkg.Object(fn)
	var (
		ls      types.LinkSpec
		hasLink bool
	)
	if obj != nil {
		ls, hasLink = obj.LinkSpec()
	}

	_, isNativeOrigin := directive.CallConvFromLinkOrigin(ls.Origin)
	isExternalNativeDecl := hasLink && !ls.IsExport && isNativeOrigin &&
		(decl == nil || decl.Body == nil || ls.IsPullOnly)

	if !isExternalNativeDecl {
		return fmt.Errorf(
			"LLGO0170: %s: //llgo:nonblocking is only permitted on external C/stdcall declarations, not defined Go function %s",
			pos, b.funcSym(fn),
		)
	}

	targetSym := ls.TargetSym
	isRuntimeExempt := b.pkg.PkgPath() == "runtime" && rtcontract.IsRuntimeNonBlockingExempt(targetSym)

	// Check 1a: External C/stdcall declaration taking a native callback function pointer.
	if !isRuntimeExempt {
		if sig, ok := fn.Type().(*gotypes.Signature); ok && sig != nil {
			if params := sig.Params(); params != nil {
				for i := range params.Len() {
					pt := params.At(i).Type()
					if b.typeContainsNativeFunc(pt, make(map[gotypes.Type]bool)) {
						return fmt.Errorf(
							"LLGO0171: %s: //llgo:nonblocking is forbidden on external %s declaration %s targeting %q: parameter %d (%s) includes a native callback function pointer that may re-enter Go",
							pos, formatLinkOrigin(ls.Origin), b.funcSym(fn), targetSym, i, pt,
						)
					}
				}
			}
		}
	}

	// Check 1b: External C/stdcall declaration targeting a known blocking, waiting,
	// or callback-reentrant OS/libc/Win32 symbol (or returns_twice/non-local jump).
	if !isRuntimeExempt {
		if directive.IsKnownBlockingOrReentrantC(targetSym) || directive.IsNoCFenceC(targetSym) {
			return fmt.Errorf(
				"LLGO0172: %s: //llgo:nonblocking is forbidden on external %s declaration %s targeting known blocking or reentrant symbol %q",
				pos, formatLinkOrigin(ls.Origin), b.funcSym(fn), targetSym,
			)
		}
	}
	return nil
}

func (b *pkgBuilder) typeContainsNativeFunc(t gotypes.Type, visiting map[gotypes.Type]bool) bool {
	if t == nil {
		return false
	}
	u := gotypes.Unalias(t)
	if visiting[u] {
		return false
	}
	visiting[u] = true
	defer delete(visiting, u)

	if b.tpkg != nil {
		if tt := b.tpkg.Type(u); tt != nil && tt.CallConv().IsNative() {
			return true
		}
	}
	switch x := u.(type) {
	case *gotypes.Named:
		return b.typeContainsNativeFunc(x.Underlying(), visiting)
	case *gotypes.Pointer:
		return b.typeContainsNativeFunc(x.Elem(), visiting)
	case *gotypes.Slice:
		return b.typeContainsNativeFunc(x.Elem(), visiting)
	case *gotypes.Array:
		return b.typeContainsNativeFunc(x.Elem(), visiting)
	case *gotypes.Struct:
		for i := range x.NumFields() {
			if b.typeContainsNativeFunc(x.Field(i).Type(), visiting) {
				return true
			}
		}
	}
	return false
}

// validateDirectNoSplitSuspend enforces the direct compile-time //go:nosplit
// check: any defined //go:nosplit function that directly emits a blocking
// channel operation, OpCoroSuspend, or calls any runtime leaf park/suspend
// boundary (runtime.rtPublishLeafFrame or runtime.rtParkCurrent*, as defined
// by rtcontract.IsRuntimeLeafParkBoundary) fails compilation unless it is an
// audited package runtime leaf suspend initiator in internal/rtcontract.
func (b *pkgBuilder) validateDirectNoSplitSuspend() error {
	isRuntime := b.pkg.PkgPath() == "runtime"
	for fi := range b.pkg.NumFuncs() {
		fn := b.pkg.FuncAt(fi)
		if !fn.IsDefined() || !fn.IsNoSplit() {
			continue
		}
		sym := fn.Sym()
		if isRuntime && rtcontract.IsRuntimeLeafSuspendInitiator(sym) {
			continue
		}
		for bi := range fn.NumBlocks() {
			blk := fn.BlockAt(bi)
			for vi := range blk.NumValues() {
				v := fn.Value(blk.ValueID(vi))
				switch v.Op() {
				case OpChanSend, OpChanRecv, OpChanSelect:
					if !v.HasFlag(FlagNonBlock) {
						return fmt.Errorf(
							"LLGO0173: //go:nosplit function %s directly contains blocking channel operation %s",
							sym, v.Op(),
						)
					}
				case OpCoroSuspend:
					return fmt.Errorf(
						"LLGO0173: //go:nosplit function %s directly contains coroutine suspend operation",
						sym,
					)
				case OpCall:
					if rtcontract.IsRuntimeLeafParkBoundary(v.SymName()) {
						return fmt.Errorf(
							"LLGO0173: //go:nosplit function %s directly calls %s without an audited runtime leaf-suspend contract",
							sym, v.SymName(),
						)
					}
				}
			}
		}
	}
	return nil
}

func formatLinkOrigin(o directive.LinkOrigin) string {
	switch o {
	case directive.LinkOriginStdcall:
		return "stdcall"
	case directive.LinkOriginC:
		return "C"
	default:
		return "external"
	}
}

func (b *pkgBuilder) formatPos(p token.Pos) string {
	if b.fset != nil && p.IsValid() {
		pos := b.fset.Position(p)
		if pos.Filename != "" && pos.Line > 0 {
			return fmt.Sprintf("%s:%d:%d", pos.Filename, pos.Line, pos.Column)
		}
	}
	return b.pkg.PkgPath()
}
