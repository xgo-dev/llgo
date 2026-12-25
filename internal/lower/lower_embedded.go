package lower

import (
	"fmt"
	"strings"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// applyEmbeddedFuncSpec propagates bare-metal / embedded function directives
// (//llgo:section, //llgo:interrupt, //llgo:weak) and freestanding codegen
// attributes (nounwind, no forced frame pointer) onto spec.
func applyEmbeddedFuncSpec(spec *lir.FuncSpec, fn goir.Func, tgt *target.Spec) {
	if tgt != nil && tgt.IsBareMetal() {
		spec.Attr &^= lir.AttrPreserveFP
		spec.Attr |= lir.AttrNoUnwind
	}
	if sec := fn.Section(); sec != "" {
		spec.Section = lir.SectionAttr{Kind: 3, Name: sec}
		spec.Vis = lir.VisDefault
	}
	if intr := fn.Interrupt(); intr != "" {
		spec.Platform.Interrupt = intr
		spec.Attr |= lir.AttrNoUnwind
		spec.Sig.CallConv = lir.CCC
		spec.Vis = lir.VisDefault
	}
	if fn.IsWeak() {
		spec.Linkage = lir.LinkWeak
		spec.Vis = lir.VisDefault
		spec.Attr |= lir.AttrNoInline
	}
}

// tryLowerEmbeddedIntrinsic lowers LLGo embedded builtins (llgo.volatileLoad*,
// llgo.volatileStore*, llgo.asm) to physical LIR volatile memory ops or inline
// assembly. Returns (true, err) when handled.
func (fl *funcLowerer) tryLowerEmbeddedIntrinsic(v goir.Value) (bool, error) {
	sym := v.SymName()
	op := directive.BuiltinOp(v.AuxInt())

	switch op {
	case directive.BuiltinVolatileLoadUint8,
		directive.BuiltinVolatileLoadUint16,
		directive.BuiltinVolatileLoadUint32,
		directive.BuiltinVolatileLoadUint64,
		directive.BuiltinVolatileLoadUintptr,
		directive.BuiltinVolatileLoad:
		return true, fl.lowerVolatileLoad(v)

	case directive.BuiltinVolatileStoreUint8,
		directive.BuiltinVolatileStoreUint16,
		directive.BuiltinVolatileStoreUint32,
		directive.BuiltinVolatileStoreUint64,
		directive.BuiltinVolatileStoreUintptr,
		directive.BuiltinVolatileStore:
		return true, fl.lowerVolatileStore(v)

	case directive.BuiltinAsm:
		return true, fl.lowerInlineAsmIntrinsic(v)
	}

	switch sym {
	case "llgo.volatileLoadUint8", "llgo.volatileLoadUint16",
		"llgo.volatileLoadUint32", "llgo.volatileLoadUint64",
		"llgo.volatileLoadUintptr", "llgo.volatileLoad":
		return true, fl.lowerVolatileLoad(v)

	case "llgo.volatileStoreUint8", "llgo.volatileStoreUint16",
		"llgo.volatileStoreUint32", "llgo.volatileStoreUint64",
		"llgo.volatileStoreUintptr", "llgo.volatileStore":
		return true, fl.lowerVolatileStore(v)

	case "llgo.asm":
		return true, fl.lowerInlineAsmIntrinsic(v)
	}
	return false, nil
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

func (fl *funcLowerer) lowerInlineAsmIntrinsic(v goir.Value) error {
	if v.NumArgs() < 1 {
		return fmt.Errorf("lower llgo.asm: expected assembly template string")
	}
	tmplArg := v.Arg(0)
	if tmplArg.Op() != goir.OpConstString {
		return fmt.Errorf("lower llgo.asm: assembly template must be a constant string")
	}
	tmpl := tmplArg.SymName()
	constraints := ""
	hasExplicitConstraints := false
	argStart := 1
	if v.NumArgs() >= 2 && v.Arg(1).Op() == goir.OpConstString {
		constraints = v.Arg(1).SymName()
		hasExplicitConstraints = true
		argStart = 2
	}

	resTypes := fl.dataResultTypes(v)
	if len(resTypes) > 1 {
		return fmt.Errorf("lower llgo.asm: expected 0 or 1 result, got %d", len(resTypes))
	}
	physRet := fl.tl.voidT
	if len(resTypes) == 1 {
		var err error
		physRet, err = fl.tl.lowerSSAType(resTypes[0].ID())
		if err != nil {
			return err
		}
	}

	var args []ssa.ValueID
	if argStart < v.NumArgs() {
		args = make([]ssa.ValueID, 0, v.NumArgs()-argStart)
		for i := argStart; i < v.NumArgs(); i++ {
			args = append(args, fl.getVal(v.ArgID(i)))
		}
	}

	if !hasExplicitConstraints {
		parts := make([]string, 0, len(resTypes)+len(args)+1)
		if len(resTypes) == 1 {
			parts = append(parts, "=r")
		}
		for range args {
			parts = append(parts, "r")
		}
		parts = append(parts, "~{memory}")
		constraints = strings.Join(parts, ",")
	}

	auxSym := lir.EncodeInlineAsm(tmpl, constraints)
	asmID := fl.lirFn.AddValue(fl.curBlk, lir.OpInlineAsm, physRet, 1, auxSym, args...)
	fl.lirFn.Value(asmID).AddFlags(lir.FlagNoUnwind)
	fl.setValDebug(asmID, v)
	if len(resTypes) == 1 {
		fl.bindSingleOrTuple(v, asmID)
	}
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
