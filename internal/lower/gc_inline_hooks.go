package lower

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// AttachRuntimeInlineHooks attaches Stage 6 alwaysinline LIR fast-path bodies
// onto a verified (typically post-shard) CGU for hot externally-defined runtime
// GC hooks:
//   - runtime.gcPush*, runtime.gcPop: emitted as LinkAvailableExternally +
//     AttrAlwaysInline | AttrNoUnwind definitions using the exact runtime symbol
//     (zero call-site renaming, zero emitted symbol duplicates across shards).
//   - runtime.gcWriteBarrier, runtime.gcWriteBarrierRange: non-invoke calls are
//     routed through LinkInternal + AttrAlwaysInline | AttrNoUnwind wrappers
//     that gate the slow runtime call behind a predicted-not-taken load of
//     runtime.gcPhase == 1.
//
// Keeping this lowering in Stage 6 (which owns shadowFrame layout and GC hooks)
// keeps Stage 7 (internal/backend/llvm) a pure mechanical LIR-to-LLVM emitter.
func AttachRuntimeInlineHooks(cgu *lir.CGU, wordSize int64) error {
	if cgu == nil {
		return nil
	}
	if wordSize <= 0 {
		wordSize = cgu.AddrSize
	}
	if wordSize != 4 && wordSize != 8 {
		return fmt.Errorf("lower: AttachRuntimeInlineHooks unsupported wordSize %d", wordSize)
	}

	defined := make(map[string]bool, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() > 0 {
			defined[fn.Spec.Sym] = true
		}
	}

	wantHooks := make(map[string]bool)
	var wbCalls []*lir.Value
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() == 0 {
			continue
		}
		// Never rewrite invoke calls (only non-invoke OpCall values).
		invoked := make(map[ssa.ValueID]bool)
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
				invoked[b.Control(0)] = true
			}
		}
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op != lir.OpCall || invoked[v.ID] || defined[v.AuxSym] {
					continue
				}
				if !isInlineableRuntimeHookCall(v, wordSize) {
					continue
				}
				if v.AuxSym == "runtime.gcWriteBarrier" || v.AuxSym == "runtime.gcWriteBarrierRange" {
					if skipInlineWBForFunc(fn) {
						continue
					}
					wbCalls = append(wbCalls, v)
				}
				wantHooks[v.AuxSym] = true
			}
		}
	}
	if len(wantHooks) == 0 {
		return nil
	}

	// Route write-barrier call sites through module-local inline wrappers so the
	// slow path can still tail-call the external runtime.gcWriteBarrier* symbol.
	for _, v := range wbCalls {
		v.AuxSym = "__llgo.inline." + v.AuxSym[len("runtime."):]
	}

	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, cgu.AddrSize, cgu.AddrSize)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	wordT := cgu.AddType(lir.PhysI64, 8, 8)
	if wordSize == 4 {
		wordT = i32T
	}
	ptrAlign := cgu.AddrSize

	syms := make([]string, 0, len(wantHooks))
	for sym := range wantHooks {
		syms = append(syms, sym)
	}
	slices.Sort(syms)

	getOrAddHookFunc := func(spec lir.FuncSpec) *lir.Func {
		if existing := cgu.Func(spec.Sym); existing != nil && existing.NumBlocks() == 0 {
			existing.Spec = spec
			return existing
		}
		return cgu.AddFunc(spec)
	}

	tlsLayout := gc.TLSLayoutForTarget(wordSize, cgu.AddrSize)
	sfLayout := gc.ShadowFrameLayoutForTarget(wordSize)

	for _, sym := range syms {
		switch sym {
		case "runtime.tlsPtr":
			fn := getOrAddHookFunc(lir.FuncSpec{
				Sym:     sym,
				Linkage: lir.LinkAvailableExternally,
				Vis:     lir.VisDefault,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
			})
			b0 := fn.AddBlock()
			addr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
			fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{addr}, nil)

		case "runtime.getClosureCtx":
			fn := getOrAddHookFunc(lir.FuncSpec{
				Sym:     sym,
				Linkage: lir.LinkAvailableExternally,
				Vis:     lir.VisDefault,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
			})
			b0 := fn.AddBlock()
			addr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
			slot := fn.AddValue(b0, lir.OpFieldPtr, ptrT, tlsLayout.ClosureCtxOffset, "", addr)
			val := fn.AddValue(b0, lir.OpLoad, ptrT, ptrAlign, "", slot)
			fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{val}, nil)

		case "runtime.setClosureCtx":
			fn := getOrAddHookFunc(lir.FuncSpec{
				Sym:     sym,
				Linkage: lir.LinkAvailableExternally,
				Vis:     lir.VisDefault,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig:     lir.FuncSig{Params: []lir.ParamSpec{{TypeID: ptrT}}},
			})
			b0 := fn.AddBlock()
			ctxVal := fn.AddValue(b0, lir.OpParam, ptrT, 0, "fnVal")
			addr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
			slot := fn.AddValue(b0, lir.OpFieldPtr, ptrT, tlsLayout.ClosureCtxOffset, "", addr)
			_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", slot, ctxVal)
			fn.SetBlock(b0, lir.BlockRet, nil, nil)

		case "runtime.gcPush", "runtime.gcPushN":
			fn := getOrAddHookFunc(lir.FuncSpec{
				Sym:     sym,
				Linkage: lir.LinkAvailableExternally,
				Vis:     lir.VisDefault,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig: lir.FuncSig{
					Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
				},
			})
			b0 := fn.AddBlock()
			tls := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
			frame := fn.AddValue(b0, lir.OpParam, ptrT, 1, "frame")
			prev := fn.AddValue(b0, lir.OpLoad, ptrT, ptrAlign, "", tls)
			_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", frame, prev)
			_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", tls, frame)
			fn.SetBlock(b0, lir.BlockRet, nil, nil)

		case "runtime.gcPush1", "runtime.gcPush2", "runtime.gcPush3", "runtime.gcPush4":
			nslots := int64(sym[len(sym)-1] - '0')
			fn := getOrAddHookFunc(lir.FuncSpec{
				Sym:     sym,
				Linkage: lir.LinkAvailableExternally,
				Vis:     lir.VisDefault,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig: lir.FuncSig{
					Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
				},
			})
			b0 := fn.AddBlock()
			tls := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
			frame := fn.AddValue(b0, lir.OpParam, ptrT, 1, "frame")
			nsPtr := fn.AddValue(b0, lir.OpFieldPtr, ptrT, sfLayout.NSlotsOffset, "", frame)
			nsVal := fn.AddValue(b0, lir.OpConstInt, i32T, nslots, "")
			_ = fn.AddValue(b0, lir.OpStore, voidT, 4, "", nsPtr, nsVal)
			nrPtr := fn.AddValue(b0, lir.OpFieldPtr, ptrT, sfLayout.NRangesOffset, "", frame)
			z32 := fn.AddValue(b0, lir.OpConstInt, i32T, 0, "")
			_ = fn.AddValue(b0, lir.OpStore, voidT, 4, "", nrPtr, z32)
			prev := fn.AddValue(b0, lir.OpLoad, ptrT, ptrAlign, "", tls)
			_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", frame, prev)
			_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", tls, frame)
			fn.SetBlock(b0, lir.BlockRet, nil, nil)

		case "runtime.gcPop":
			fn := getOrAddHookFunc(lir.FuncSpec{
				Sym:     sym,
				Linkage: lir.LinkAvailableExternally,
				Vis:     lir.VisDefault,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig: lir.FuncSig{
					Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
				},
			})
			b0 := fn.AddBlock()
			tls := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
			frame := fn.AddValue(b0, lir.OpParam, ptrT, 1, "frame")
			prev := fn.AddValue(b0, lir.OpLoad, ptrT, ptrAlign, "", frame)
			_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", tls, prev)
			fn.SetBlock(b0, lir.BlockRet, nil, nil)

		case "runtime.gcWriteBarrier":
			inlineSym := "__llgo.inline.gcWriteBarrier"
			if defined[inlineSym] {
				continue
			}
			fn := cgu.AddFunc(lir.FuncSpec{
				Sym:     inlineSym,
				Linkage: lir.LinkInternal,
				Vis:     lir.VisHidden,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig: lir.FuncSig{
					Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: ptrT}},
				},
			})
			b0 := fn.AddBlock()
			bSlow := fn.AddBlock()
			bDone := fn.AddBlock()
			tls := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
			dst := fn.AddValue(b0, lir.OpParam, ptrT, 1, "dst")
			val := fn.AddValue(b0, lir.OpParam, ptrT, 2, "val")
			phaseAddr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gcPhase")
			phase := fn.AddValue(b0, lir.OpLoad, i32T, 4, "", phaseAddr)
			c1 := fn.AddValue(b0, lir.OpConstInt, i32T, 1, "")
			on := fn.AddValue(b0, lir.OpICmp, i1T, lir.ICmpEQ, "", phase, c1)
			fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{on}, []ssa.BlockID{bSlow, bDone})
			slow := fn.AddValue(bSlow, lir.OpCall, voidT, 0, "runtime.gcWriteBarrier", tls, dst, val)
			fn.Value(slow).AddFlags(lir.FlagTail | lir.FlagNoUnwind)
			fn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bDone})
			fn.SetBlock(bDone, lir.BlockRet, nil, nil)

		case "runtime.gcWriteBarrierRange":
			inlineSym := "__llgo.inline.gcWriteBarrierRange"
			if defined[inlineSym] {
				continue
			}
			fn := cgu.AddFunc(lir.FuncSpec{
				Sym:     inlineSym,
				Linkage: lir.LinkInternal,
				Vis:     lir.VisHidden,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig: lir.FuncSig{
					Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}, {TypeID: wordT}},
				},
			})
			b0 := fn.AddBlock()
			bSlow := fn.AddBlock()
			bDone := fn.AddBlock()
			tls := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
			dst := fn.AddValue(b0, lir.OpParam, ptrT, 1, "dst")
			sz := fn.AddValue(b0, lir.OpParam, wordT, 2, "sz")
			phaseAddr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gcPhase")
			phase := fn.AddValue(b0, lir.OpLoad, i32T, 4, "", phaseAddr)
			c1 := fn.AddValue(b0, lir.OpConstInt, i32T, 1, "")
			on := fn.AddValue(b0, lir.OpICmp, i1T, lir.ICmpEQ, "", phase, c1)
			fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{on}, []ssa.BlockID{bSlow, bDone})
			slow := fn.AddValue(bSlow, lir.OpCall, voidT, 0, "runtime.gcWriteBarrierRange", tls, dst, sz)
			fn.Value(slow).AddFlags(lir.FlagTail | lir.FlagNoUnwind)
			fn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bDone})
			fn.SetBlock(bDone, lir.BlockRet, nil, nil)
		}
	}

	if err := cgu.Verify(); err != nil {
		return fmt.Errorf("lower: AttachRuntimeInlineHooks verify failed: %w", err)
	}
	cgu.Hash = cgu.ComputeHash()
	return nil
}

func isInlineableRuntimeHookCall(v *lir.Value, wordSize int64) bool {
	switch v.AuxSym {
	case "runtime.tlsPtr", "runtime.getClosureCtx":
		return v.Type().Kind() == lir.PhysPtr && v.NumArgs() == 0
	case "runtime.setClosureCtx":
		return v.Type().Kind() == lir.PhysVoid && v.NumArgs() == 1 && v.Arg(0).Type().Kind() == lir.PhysPtr
	case "runtime.gcPush", "runtime.gcPush1", "runtime.gcPush2", "runtime.gcPush3", "runtime.gcPush4", "runtime.gcPushN", "runtime.gcPop":
		return v.Type().Kind() == lir.PhysVoid && v.NumArgs() == 2 &&
			v.Arg(0).Type().Kind() == lir.PhysPtr &&
			v.Arg(1).Type().Kind() == lir.PhysPtr
	case "runtime.gcWriteBarrier":
		return v.Type().Kind() == lir.PhysVoid && v.NumArgs() == 3 &&
			v.Arg(0).Type().Kind() == lir.PhysPtr &&
			v.Arg(1).Type().Kind() == lir.PhysPtr &&
			v.Arg(2).Type().Kind() == lir.PhysPtr
	case "runtime.gcWriteBarrierRange":
		if v.Type().Kind() != lir.PhysVoid || v.NumArgs() != 3 ||
			v.Arg(0).Type().Kind() != lir.PhysPtr ||
			v.Arg(1).Type().Kind() != lir.PhysPtr {
			return false
		}
		k := v.Arg(2).Type().Kind()
		return (wordSize == 8 && k == lir.PhysI64) || (wordSize == 4 && k == lir.PhysI32)
	default:
		return false
	}
}

func skipInlineWBForFunc(fn *lir.Func) bool {
	if fn.Spec.Attr&lir.AttrCold != 0 {
		return true
	}
	sym := fn.Spec.Sym
	return strings.HasSuffix(sym, ".init") || strings.Contains(sym, ".init#") ||
		strings.HasSuffix(sym, "$resumeUnwind")
}
