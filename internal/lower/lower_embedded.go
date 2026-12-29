package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// funcFPAttr chooses frame-pointer preservation policy for a lowered Go
// function: runtime stack walkers/EH/entry boundaries and transparent wrappers
// keep "frame-pointer"="all" (AttrPreserveFP), while normal Go functions use
// "frame-pointer"="non-leaf" (AttrPreserveFPNonLeaf) so pure leaf functions
// omit frame-pointer prologue/epilogue overhead without breaking FP unwinding.
func funcFPAttr(pkgPath string, fn goir.Func) lir.FuncAttr {
	if pkgPath == "runtime" || fn.IsWrapper() || fn.Sym() == "main" || fn.Sym() == "main.main" {
		return lir.AttrPreserveFP
	}
	return lir.AttrPreserveFPNonLeaf
}

// applyEmbeddedFuncSpec propagates runtime weak linkage (//llgointernal:weak)
// and bare-metal freestanding codegen attributes (nounwind, no forced frame
// pointer) onto spec.
func applyEmbeddedFuncSpec(spec *lir.FuncSpec, fn goir.Func, tgt *target.Spec) {
	if tgt != nil && tgt.IsBareMetal() {
		spec.Attr &^= lir.AttrPreserveFP | lir.AttrPreserveFPNonLeaf
		spec.Attr |= lir.AttrNoUnwind
	}
	if fn.IsWeak() {
		spec.Linkage = lir.LinkWeak
		spec.Vis = lir.VisDefault
		spec.Attr |= lir.AttrNoInline
	}
}

// applyDisableOptAndInlineAttrs propagates per-package -gcflags=-N/-l through LLVM/LTO.
func applyDisableOptAndInlineAttrs(cgu *lir.CGU, disableOpt, disableInline bool) {
	if cgu == nil || (!disableOpt && !disableInline) {
		return
	}
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 || fn.Spec.Linkage == lir.LinkAvailableExternally {
			continue
		}
		if disableOpt {
			fn.Spec.Attr = (fn.Spec.Attr &^ (lir.AttrAlwaysInline | lir.AttrInlineHint | lir.AttrOptSize | lir.AttrMinSize)) |
				lir.AttrOptNone | lir.AttrNoInline
		}
		if disableInline {
			fn.Spec.Attr = (fn.Spec.Attr &^ (lir.AttrAlwaysInline | lir.AttrInlineHint)) | lir.AttrNoInline
			for bi := range fn.NumBlocks() {
				b := fn.Block(ssa.BlockID(bi))
				for vi := range b.NumValues() {
					v := fn.Value(b.ValueID(vi))
					if (v.Op == lir.OpCall || v.Op == lir.OpCallIndirect) &&
						!strings.HasPrefix(v.AuxSym, "llvm.") {
						v.AddFlags(lir.FlagNoInline)
					}
				}
			}
		}
	}
}

func (fl *funcLowerer) lowerVolatileLoad(v goir.Value) error {
	if v.NumArgs() < 1 {
		return fmt.Errorf("lower %s: expected pointer argument", v.SymName())
	}
	resTypes := fl.dataResultTypes(v)
	if len(resTypes) != 1 {
		return fmt.Errorf("lower %s: expected 1 result, got %d", v.SymName(), len(resTypes))
	}
	elemT := resTypes[0]
	physT, err := fl.tl.lowerSSAType(elemT.ID())
	if err != nil {
		return err
	}
	ptr := fl.getVal(v.ArgID(0))
	lid := fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, physT, max(elemT.Align(), 1), "", ptr)
	fl.lirFn.Value(lid).AddFlags(lir.FlagVolatile)
	fl.setValDebug(lid, v)
	fl.bindSingleOrTuple(v, lid)
	return nil
}

func (fl *funcLowerer) lowerVolatileStore(v goir.Value) error {
	if v.NumArgs() < 2 {
		return fmt.Errorf("lower %s: expected pointer and value arguments", v.SymName())
	}
	ptr := fl.getVal(v.ArgID(0))
	valGo := v.Arg(1)
	val := fl.getVal(v.ArgID(1))
	valT := valGo.Type()
	st := fl.lirFn.AddValue(fl.curBlk, lir.OpStore, fl.tl.voidT, max(valT.Align(), 1), "", ptr, val)
	fl.lirFn.Value(st).AddFlags(lir.FlagVolatile)
	fl.setValDebug(st, v)
	return nil
}

// tryLowerVolatileStdCall lowers standard embedded runtime/volatile loads,
// stores, and Register{8,16,32,64} methods directly into physical volatile
// load/store instructions with zero function call overhead.
//
// Supports TinyGo's canonical Register*.{Load,Store} methods as well as the
// legacy Register*.{Get,Set} compatibility aliases.
func (fl *funcLowerer) tryLowerVolatileStdCall(v goir.Value, sym string) (bool, error) {
	if !strings.Contains(sym, "runtime/volatile.") {
		return false, nil
	}
	switch sym {
	case "runtime/volatile.LoadUint8",
		"runtime/volatile.LoadUint16",
		"runtime/volatile.LoadUint32",
		"runtime/volatile.LoadUint64",
		"runtime/volatile.LoadUintptr",
		"(*runtime/volatile.Register8).Load",
		"(*runtime/volatile.Register16).Load",
		"(*runtime/volatile.Register32).Load",
		"(*runtime/volatile.Register64).Load",
		"(*runtime/volatile.Register8).Get",
		"(*runtime/volatile.Register16).Get",
		"(*runtime/volatile.Register32).Get",
		"(*runtime/volatile.Register64).Get":
		return true, fl.lowerVolatileLoad(v)

	case "runtime/volatile.StoreUint8",
		"runtime/volatile.StoreUint16",
		"runtime/volatile.StoreUint32",
		"runtime/volatile.StoreUint64",
		"runtime/volatile.StoreUintptr",
		"(*runtime/volatile.Register8).Store",
		"(*runtime/volatile.Register16).Store",
		"(*runtime/volatile.Register32).Store",
		"(*runtime/volatile.Register64).Store",
		"(*runtime/volatile.Register8).Set",
		"(*runtime/volatile.Register16).Set",
		"(*runtime/volatile.Register32).Set",
		"(*runtime/volatile.Register64).Set":
		return true, fl.lowerVolatileStore(v)
	}
	return false, nil
}
