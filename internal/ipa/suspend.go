package ipa

import "github.com/xgo-dev/llgo/internal/goir"

func resolveCallFuncArg(v goir.Value) (sym string, isNil bool) {
	for v.Valid() {
		switch v.Op() {
		case goir.OpConvert:
			if v.NumArgs() == 1 && v.Type().Kind() == goir.TypeFunc && v.Arg(0).Type().Kind() == goir.TypeFunc {
				v = v.Arg(0)
				continue
			}
		case goir.OpSelectN:
			if !v.IsMemory() && v.AuxInt() == 0 && v.NumArgs() == 1 && v.Arg(0).Op() == goir.OpMakeClosure {
				v = v.Arg(0)
				continue
			}
		case goir.OpFuncAddr, goir.OpMakeClosure:
			return v.SymName(), false
		case goir.OpConstNil, goir.OpConstZero:
			return "", true
		}
		return "", false
	}
	return "", false
}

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
	checkSym := func(sym string) bool {
		if funcMaySuspend != nil {
			return funcMaySuspend(sym)
		}
		if facts == nil {
			return true
		}
		return facts.Func(sym).MaySuspend()
	}
	switch v.Op() {
	case goir.OpCall:
		sym := v.SymName()
		if sym == "runtime.tlsPtr" || sym == "runtime.coroFreeFrame" ||
			sym == "runtime.dstackPush" || sym == "runtime.dstackPushOff" || sym == "runtime.dstackPop" ||
			sym == "runtime.dstackTop" || sym == "runtime.dstackUnwindTo" ||
			sym == "runtime.dstackPopOnRecover" ||
			isPureStdIntrinsic(sym) || isArchSIMDIntrinsic(sym) ||
			goir.IsNoReturnTrapSym(sym) {
			return false
		}
		if facts != nil && !facts.IsSharedStdPkg(pkgPath) && !facts.UsesDynamicIfaceMethod() {
			ff := facts.Func(sym)
			// A pure parametric helper (baseMaySuspend == false) can only
			// suspend when one of its ParamSuspendMask callback args suspends.
			if ff.Reachable() && !ff.BaseMaySuspend() && ff.ParamSuspendMask() != 0 {
				mask := ff.ParamSuspendMask()
				allPure := true
				for k := 0; mask != 0 && k < 64; k++ {
					if mask&(1<<uint(k)) == 0 {
						continue
					}
					mask &^= 1 << uint(k)
					if k >= v.NumArgs() {
						allPure = false
						break
					}
					argSym, isNil := resolveCallFuncArg(v.Arg(k))
					if isNil {
						continue
					}
					if argSym == "" || checkSym(argSym) {
						allPure = false
						break
					}
				}
				if allPure {
					return false
				}
			}
		}
		return checkSym(sym)
	case goir.OpIfaceCall:
		if facts == nil || facts.IsSharedStdPkg(pkgPath) || facts.UsesDynamicIfaceMethod() {
			return true
		}
		return facts.IfaceSlotForPkg(pkgPath, goir.IfaceCallSlotKey(v)).MaySuspend()
	case goir.OpCallIndirect:
		if v.NumArgs() == 0 {
			return true
		}
		if argSym, isNil := resolveCallFuncArg(v.Arg(0)); isNil {
			return false
		} else if argSym != "" {
			return checkSym(argSym)
		}
		if v.HasFlag(goir.FlagDirectCall) {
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
