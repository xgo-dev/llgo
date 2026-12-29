package lower

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

func isCoroOrDeferSkipWrapperSym(sym string) bool {
	return strings.HasSuffix(sym, "$sb$resume") ||
		strings.HasSuffix(sym, "$deferUnwind") ||
		strings.HasSuffix(sym, "$resumeUnwind") ||
		strings.HasSuffix(sym, "$deferUnwind$resume") ||
		strings.HasSuffix(sym, ".$deferChain") ||
		strings.HasSuffix(sym, ".$deferChain$resume")
}

func isReflectRecoverBridgeCallee(sym string) bool {
	switch sym {
	case "reflect.callReflect", "reflect.callMethod",
		"reflect.Value.call", "(reflect.Value).call",
		"reflect.Value.Call", "(reflect.Value).Call",
		"reflect.Value.CallSlice", "(reflect.Value).CallSlice",
		"runtime.reflectcall", "runtime.rtReflectCallDispatch":
		return true
	}
	return false
}

// funcHasDirectRecover reports whether a defined non-wrapper user function
// (or any same-logical-frame coroutine/defer companion) directly executes
// OpRecover, invokes a runtime/reflect recover bridge, or pushes a recovering
// defer (Go spec test6: `defer recover()` inside a directly-deferred function).
// Calls from fn to other user functions or interface methods run at depth >= 2
// and cannot recover the outer panic under Go's specification.
func funcHasDirectRecover(pkg *goir.Package, facts *ipa.ProgramFacts, mayRecover map[string]bool, fn goir.Func) bool {
	if funcBodyHasDirectRecover(pkg, facts, mayRecover, fn) {
		return true
	}
	if pkg == nil || !fn.Valid() {
		return false
	}
	base := fn.Sym()
	if meta, ok := pkg.CoroFrameMeta(base); ok && meta.ResumeSym != "" {
		if rf := pkg.Func(meta.ResumeSym); rf.Valid() && rf.IsDefined() && funcBodyHasDirectRecover(pkg, facts, mayRecover, rf) {
			return true
		}
	}
	for _, suffix := range []string{
		"$resume", "$sb", "$sb$resume",
		"$deferUnwind", "$deferUnwind$resume",
		".$deferChain", ".$deferChain$resume",
	} {
		if rf := pkg.Func(base + suffix); rf.Valid() && rf.IsDefined() && funcBodyHasDirectRecover(pkg, facts, mayRecover, rf) {
			return true
		}
	}
	return false
}

func funcBodyHasDirectRecover(pkg *goir.Package, facts *ipa.ProgramFacts, mayRecover map[string]bool, fn goir.Func) bool {
	if !fn.Valid() || !fn.IsDefined() {
		return false
	}
	for bi := range fn.NumBlocks() {
		gb := fn.BlockAt(bi)
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			switch v.Op() {
			case goir.OpRecover:
				return true
			case goir.OpDeferPush:
				// Go test6: `defer recover()` inside a directly-deferred callee
				// recovers the outer panic when the callee returns, so any
				// forwarding wrapper around this callee must stay transparent.
				callee := v.SymName()
				if callee == "" || symMayRecoverForPkg(pkg, facts, mayRecover, callee) {
					return true
				}
			case goir.OpCall:
				sym := v.SymName()
				if isRuntimeRecoverFrameSym(sym) || isReflectRecoverBridgeCallee(sym) {
					return true
				}
			}
		}
	}
	return false
}

// wrapperMayDirectRecover reports whether compiler-synthesized forwarding
// wrapper fn ($mval, $expr, promoted method, $defer, $dwrap) can reach a
// depth-1 recover() through zero or more transparent wrappers without
// crossing a non-wrapper user frame.
func wrapperMayDirectRecover(pkg *goir.Package, facts *ipa.ProgramFacts, mayRecover map[string]bool, fn goir.Func) bool {
	return wrapperMayDirectRecoverVisit(pkg, facts, mayRecover, fn, make(map[string]bool, 4))
}

func wrapperMayDirectRecoverVisit(pkg *goir.Package, facts *ipa.ProgramFacts, mayRecover map[string]bool, fn goir.Func, seen map[string]bool) bool {
	if !fn.Valid() || !fn.IsDefined() {
		return true
	}
	sym := fn.Sym()
	if seen[sym] {
		return false
	}
	seen[sym] = true
	pkgPath := ""
	if pkg != nil {
		pkgPath = pkg.PkgPath()
	}
	for bi := range fn.NumBlocks() {
		gb := fn.BlockAt(bi)
		for vi := range gb.NumValues() {
			v := gb.Value(vi)
			switch v.Op() {
			case goir.OpRecover:
				return true
			case goir.OpCallIndirect:
				if v.HasFlag(goir.FlagDirectCall) {
					continue
				}
				return true
			case goir.OpIfaceCall:
				if facts == nil || facts.IfaceSlotForPkg(pkgPath, goir.IfaceCallSlotKey(v)).MayRecover() {
					return true
				}
			case goir.OpDeferPush:
				callee := v.SymName()
				if callee == "" || symMayRecoverForPkg(pkg, facts, mayRecover, callee) {
					return true
				}
			case goir.OpCall:
				callee := v.SymName()
				if callee == "" {
					return true
				}
				if isInternalDeferRuntimeHelper(callee) || isKnownNoRecoverCall(callee) {
					continue
				}
				if isRuntimeRecoverFrameSym(callee) || isReflectRecoverBridgeCallee(callee) {
					return true
				}
				if pkg != nil {
					if cf := pkg.Func(callee); cf.Valid() && cf.IsDefined() {
						if cf.IsWrapper() {
							if wrapperMayDirectRecoverVisit(pkg, facts, mayRecover, cf, seen) {
								return true
							}
							continue
						}
						if funcHasDirectRecover(pkg, facts, mayRecover, cf) {
							return true
						}
						continue
					}
				}
				if symMayRecoverForPkg(pkg, facts, mayRecover, callee) {
					return true
				}
			}
		}
	}
	return false
}
