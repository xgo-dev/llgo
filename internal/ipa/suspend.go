package ipa

import "github.com/xgo-dev/llgo/internal/goir"

// ValueMaySuspend reports whether instruction v in fn (inside pkg) may suspend
// a stackless coroutine. Shared by Stage 4 escape cross-suspend promotion and
// Stage 5 stackless coroutine splitting so both stages classify suspend sites
// identically.
func ValueMaySuspend(
	pkg *goir.Package,
	fn goir.Func,
	v goir.Value,
	facts *ProgramFacts,
	funcMaySuspend func(sym string) bool,
	anyDeferMaySuspend bool,
) bool {
	pkgPath := ""
	if pkg != nil {
		pkgPath = pkg.PkgPath()
	}
	switch v.Op() {
	case goir.OpCall:
		sym := v.SymName()
		if sym == "runtime.tlsPtr" || sym == "runtime.coroFreeFrame" || isPureStdIntrinsic(sym) || isArchSIMDIntrinsic(sym) || goir.IsNoReturnTrapSym(sym) {
			return false
		}
		if funcMaySuspend != nil {
			return funcMaySuspend(sym)
		}
		if facts == nil {
			return true
		}
		return facts.Func(sym).MaySuspend()
	case goir.OpIfaceCall:
		if facts == nil || facts.IsSharedStdPkg(pkgPath) || facts.ProgramCaps().PluginHostOpenWorld {
			return true
		}
		return facts.IfaceSlotForPkg(pkgPath, goir.IfaceCallSlotKey(v)).MaySuspend()
	case goir.OpCallIndirect:
		if v.HasFlag(goir.FlagDirectCall) || v.NumArgs() == 0 {
			return true
		}
		sigKey := goir.CanonicalFuncSigKey(v.Arg(0).Type())
		fnSym := ""
		if fn.Valid() {
			fnSym = fn.Sym()
		}
		if isNonSuspendingRuntimeSig(fnSym, pkgPath, sigKey) {
			return false
		}
		if facts == nil {
			return true
		}
		if pkgPath == "runtime" && fnSym != "" && !facts.Func(fnSym).MaySuspend() {
			return false
		}
		return facts.FuncSigMaySuspendForPkg(pkgPath, sigKey)
	case goir.OpChanSend, goir.OpChanRecv, goir.OpChanSelect:
		return !v.HasFlag(goir.FlagNonBlock)
	case goir.OpPreemptCheck:
		return !fn.SuppressLoopPreempt() && !v.HasFlag(goir.FlagNonBlock)
	case goir.OpDeferRun:
		return anyDeferMaySuspend
	default:
		return false
	}
}
