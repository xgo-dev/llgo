package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// isUnexportedTopLevelFuncSym reports whether sym is an ordinary package-local
// unexported top-level Go function in pkgPath (excluding main, init, methods,
// generic instantiations, and compiler-synthesized "$" companions).
func isUnexportedTopLevelFuncSym(pkgPath, sym string) bool {
	if pkgPath == "" || pkgPath == "runtime" || strings.HasPrefix(pkgPath, "internal/runtime/") {
		return false
	}
	prefix := pkgPath + "."
	if !strings.HasPrefix(sym, prefix) {
		return false
	}
	rest := sym[len(prefix):]
	if rest == "" || rest == "main" || rest == "init" {
		return false
	}
	if strings.ContainsAny(rest, "($.[]* ") {
		return false
	}
	c := rest[0]
	return (c >= 'a' && c <= 'z') || c == '_'
}

// canUsePkgInternalLinkage reports whether fn can safely be emitted with LLVM
// internal linkage. IPA's PkgInternal fact guarantees zero cross-package,
// Plan 9 assembly, or cross-package-inline-candidate references; CGU sharding
// automatically promotes any cross-shard LinkInternal reference to
// LinkExternal + VisHidden.
func canUsePkgInternalLinkage(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options, fn goir.Func, spec *lir.FuncSpec) bool {
	// At -Os/-Oz on Xtensa, giving single-use helpers internal linkage lets
	// LLVM's size pipeline inline them into main and re-lay out hot loops
	// (the S3 perf harness's float loop loses one cycle per iteration). Keep
	// package helpers externally visible at size optimization levels there;
	// speed builds still get PkgInternal linkage.
	if opts.OptimizeSize && opts.Target != nil && opts.Target.GOARCH == "xtensa" {
		return false
	}
	if !opts.HideInternalSymbols || pkg == nil || facts == nil {
		return false
	}
	if facts.ProgramCaps().PluginHostOpenWorld || pkg.Policy().IsRuntimePkg() || facts.IsSharedStdPkg(pkg.PkgPath()) {
		return false
	}
	if !fn.IsDefined() || fn.IsNoInline() || fn.IsExported() || fn.WasmExportName() != "" ||
		fn.Sig().IsNativeFunc() || fn.IsWeak() || fn.IsLinkOnce() {
		return false
	}
	if spec.Section.Kind != 0 || isGenericInstSym(fn.Sym()) {
		return false
	}
	if !isUnexportedTopLevelFuncSym(pkg.PkgPath(), fn.Sym()) {
		return false
	}
	if rtcontract.Lookup(fn.Sym()) != 0 {
		return false
	}
	ff := facts.Func(fn.Sym())
	return ff.Reachable() && ff.PkgInternal()
}

// collectTLSFreeLocalFuncs returns the set of defined CCGo functions in cgu
// that are proven package-internal (zero external callers), never address-taken
// in code or globals, use zero TLS intrinsics/globals, and make no non-self
// calls. Omitting the unused swiftself %tls parameter on such direct-call-only
// local compute functions frees a callee-saved register (e.g. ARM64 x20) and
// eliminates unnecessary stack spills on recursive hot kernels without changing
// linkage or exposing //go:noinline functions to IPSCCP specialization.
func collectTLSFreeLocalFuncs(pkg *goir.Package, facts *ipa.ProgramFacts, opts Options, cgu *lir.CGU) map[string]bool {
	if !opts.HideInternalSymbols || pkg == nil || facts == nil || cgu == nil {
		return nil
	}
	if facts.ProgramCaps().PluginHostOpenWorld || pkg.Policy().IsRuntimePkg() || facts.IsSharedStdPkg(pkg.PkgPath()) {
		return nil
	}
	addrTaken := make(map[string]bool)
	for i := range cgu.Globals {
		for _, rel := range cgu.Globals[i].Relocs {
			if rel.Sym != "" {
				addrTaken[rel.Sym] = true
			}
		}
	}
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpSymAddr && v.AuxSym != "" {
					addrTaken[v.AuxSym] = true
				}
			}
		}
	}
	pkgPath := pkg.PkgPath()
	var out map[string]bool
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 || fn.Spec.Sig.CallConv != lir.CCGo {
			continue
		}
		sym := fn.Spec.Sym
		if addrTaken[sym] || isSwiftSelfReloadEntrySym(sym) || fn.Spec.Section.Kind != 0 || isGenericInstSym(sym) {
			continue
		}
		if !isUnexportedTopLevelFuncSym(pkgPath, sym) || rtcontract.Lookup(sym) != 0 {
			continue
		}
		ff := facts.Func(sym)
		if !ff.Reachable() || !ff.PkgInternal() {
			continue
		}
		if !lirFuncIsSelfOnlyTLSFree(fn) {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		out[sym] = true
	}
	return out
}

func lirFuncIsSelfOnlyTLSFree(fn *lir.Func) bool {
	selfSym := fn.Spec.Sym
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		if b.Kind() == lir.BlockInvoke {
			return false
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op {
			case lir.OpSymAddr:
				if v.AuxSym == "runtime.gTLS" {
					return false
				}
			case lir.OpCallIndirect, lir.OpInlineAsm, lir.OpLandingPad, lir.OpResume:
				return false
			case lir.OpCall:
				if isInlineTLSHookCall(v) || v.AuxSym != selfSym {
					return false
				}
			}
		}
	}
	return true
}

// applyNoInlineTailCallAttr stamps lir.AttrNoTailCalls on defined, non-wrapper,
// non-runtime //go:noinline functions whose stack frame can synchronously be
// observed (any function that may unwind/fault or calls another function).
// Pure nounwind functions that only call themselves (or make zero calls) omit
// AttrNoTailCalls so LLVM TailCallElim preserves O(1)/loop recursion folding.
func applyNoInlineTailCallAttr(pkg *goir.Package, fn *lir.Func, goFn goir.Func) {
	if pkg == nil || fn == nil || fn.NumBlocks() == 0 {
		return
	}
	if !goFn.IsNoInline() || !goFn.IsDefined() || goFn.IsWrapper() || pkg.PkgPath() == "runtime" {
		return
	}
	if fn.Spec.HasAttr(lir.AttrNoTailCalls) {
		return
	}
	if !fn.Spec.HasAttr(lir.AttrNoUnwind) {
		fn.Spec.Attr |= lir.AttrNoTailCalls
		return
	}
	selfSym := fn.Spec.Sym
	for bi := range fn.NumBlocks() {
		b := fn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fn.Value(b.ValueID(vi))
			switch v.Op {
			case lir.OpCallIndirect:
				fn.Spec.Attr |= lir.AttrNoTailCalls
				return
			case lir.OpCall:
				if v.AuxSym != selfSym {
					fn.Spec.Attr |= lir.AttrNoTailCalls
					return
				}
			}
		}
	}
}
