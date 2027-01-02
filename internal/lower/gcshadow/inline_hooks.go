package gcshadow

import (
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// InlineHookOptions configures target-dependent inline runtime hooks.
type InlineHookOptions struct {
	UseNativeTLS          bool       // Emit TLSInitialExec on external runtime.gTLS decl.
	OptimizeSize          bool       // -Os/-Oz: outline heavy runtime hooks (dstack/coroSuspend), non-loop WBs, and (with OutlineDenseNonLoopWB) gcPush*/gcPop via __llgo.pm.* helpers.
	OutlineDenseNonLoopWB bool       // Non-runtime CGU on preserve_mostcc target: outline dense/$resume non-loop WBs at -O2, and gate -Os/-Oz __llgo.pm.gcPush*/__llgo.pm.gcPop outlining.
	MinSize               bool       // -Oz: outline all write barriers.
	SkipVerify            bool       // Skip redundant cgu.Verify+ComputeHash when caller verifies immediately after.
	Cache                 *ssa.Cache // Optional caller-owned scratch cache reused across functions.
}

// AttachRuntimeInlineHooks attaches alwaysinline LIR fast-path bodies onto a
// verified CGU for hot externally-defined runtime GC/TLS/coro hooks using
// default non-TLS settings.
func AttachRuntimeInlineHooks(cgu *lir.CGU, wordSize int64) error {
	return AttachRuntimeInlineHooksWithOptions(cgu, wordSize, InlineHookOptions{})
}

// AttachRuntimeInlineHooksWithOptions attaches Stage 6 alwaysinline LIR
// fast-path bodies onto a verified CGU for hot externally-defined runtime
// GC/TLS/coro hooks:
//   - runtime.gcPush*, runtime.gcPop: at -O2 (or when !OutlineDenseNonLoopWB,
//     in the runtime CGU, or for landingpad gcPop), emitted as
//     LinkAvailableExternally + AttrAlwaysInline | AttrNoUnwind definitions.
//     Under -Os/-Oz with OutlineDenseNonLoopWB (non-runtime CGUs), rewritten to
//     compact 1-arg __llgo.pm.gcPush*(frame) and 0-arg __llgo.pm.gcPop()
//     helpers (LinkOnceODR + VisHidden + AttrNoInline | AttrNoUnwind, later
//     upgraded in place to LinkWeakODR preserve_mostcc by lower).
//   - runtime.tlsPtr, runtime.getClosureCtx, runtime.setClosureCtx,
//     runtime.coroSuspend: emitted as LinkAvailableExternally +
//     AttrAlwaysInline | AttrNoUnwind definitions (coroSuspend and dstack hooks
//     stay outlined under -Os/-Oz). When any hook references runtime.gTLS, an
//     explicit external decl is emitted with TLSInitialExec iff
//     opts.UseNativeTLS is true.
//   - runtime.gcWriteBarrier, runtime.gcWriteBarrierRange: non-invoke calls in
//     all non-cold functions are routed through LinkInternal + AttrAlwaysInline
//     | AttrNoUnwind wrappers that gate the slow runtime call behind a plain
//     relaxed load of runtime.gcPhase == 1 (sound because STW synchronizes all
//     Ms before toggling gcPhase).
func AttachRuntimeInlineHooksWithOptions(cgu *lir.CGU, wordSize int64, opts InlineHookOptions) error {
	if cgu == nil {
		return nil
	}
	if wordSize <= 0 {
		wordSize = cgu.AddrSize
	}
	if wordSize != 4 && wordSize != 8 {
		return fmt.Errorf("gcshadow: AttachRuntimeInlineHooks unsupported wordSize %d", wordSize)
	}

	defined := make(map[string]bool, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() > 0 {
			defined[fn.Spec.Sym] = true
		}
	}

	type coalescedWBRun struct {
		fn    *lir.Func
		bid   ssa.BlockID
		wbIDs []ssa.ValueID
	}
	wantHooks := make(map[string]bool)
	wantLocalHooks := make(map[string]bool)
	// Under -Os/-Oz on preserve_mostcc targets (non-runtime CGUs), rewrite
	// gcPush*(tls, frame) -> __llgo.pm.gcPush*(frame) and non-landingpad
	// gcPop(tls, frame) -> __llgo.pm.gcPop() (upgraded to LinkWeakODR
	// preserve_mostcc by lower) instead of inlining runtime.gcPush*/gcPop.
	outlineGCShadow := (opts.OptimizeSize || opts.MinSize) && opts.OutlineDenseNonLoopWB && !defined["runtime.gcPop"]
	domCache := opts.Cache
	if domCache == nil && (opts.OptimizeSize || opts.OutlineDenseNonLoopWB) {
		domCache = new(ssa.Cache)
	}
	type pmShadowSite struct {
		fn     *lir.Func
		v      *lir.Value
		pmSym  string
		isPush bool
	}
	var pmShadowCalls []pmShadowSite
	wantPMShadow := make(map[string]bool)
	var wbCalls []*lir.Value
	var coalescedRuns []coalescedWBRun
	var localHookCalls []*lir.Value
	for _, fn := range cgu.Funcs {
		if fn.NumBlocks() == 0 {
			continue
		}
		if fn.Spec.Sym == "runtime.gcWriteBarrier" || fn.Spec.Sym == "runtime.gcWriteBarrierRange" ||
			isLocalReplicableRuntimeHookSym(fn.Spec.Sym) ||
			strings.HasPrefix(fn.Spec.Sym, "__llgo.inline.") ||
			strings.HasPrefix(fn.Spec.Sym, "__llgo.pm.") {
			continue
		}
		invoked := make(map[ssa.ValueID]bool)
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
				invoked[b.Control(0)] = true
			}
		}
		skipAllWB := opts.MinSize || skipInlineWBForFunc(fn)
		var fnWBCalls []*lir.Value
		var fnWBBlks []ssa.BlockID
		for bi := range fn.NumBlocks() {
			bid := ssa.BlockID(bi)
			b := fn.Block(bid)
			hasLPad := blockStartsWithLandingPad(fn, b)
			for vi := range b.NumValues() {
				vid := b.ValueID(vi)
				if fn.ValOp(vid) != lir.OpCall || invoked[vid] {
					continue
				}
				v := fn.Value(vid)
				if !isInlineableRuntimeHookCall(v, wordSize) {
					continue
				}
				if v.AuxSym == "runtime.gcWriteBarrier" || v.AuxSym == "runtime.gcWriteBarrierRange" {
					if !skipAllWB && !v.HasFlag(lir.FlagCold) {
						fnWBCalls = append(fnWBCalls, v)
						fnWBBlks = append(fnWBBlks, bid)
					}
					continue
				}
				if outlineGCShadow {
					if v.AuxSym == "runtime.gcPop" && !hasLPad {
						pmShadowCalls = append(pmShadowCalls, pmShadowSite{fn: fn, v: v, pmSym: "__llgo.pm.gcPop"})
						wantPMShadow["__llgo.pm.gcPop"] = true
						continue
					}
					if pmSym, ok := pmPushSymFor(v.AuxSym); ok {
						pmShadowCalls = append(pmShadowCalls, pmShadowSite{fn: fn, v: v, pmSym: pmSym, isPush: true})
						wantPMShadow[pmSym] = true
						continue
					}
				}
				if defined[v.AuxSym] {
					if !opts.MinSize && !v.HasFlag(lir.FlagCold) && isLocalReplicableRuntimeHookSym(v.AuxSym) &&
						!(opts.OptimizeSize && shouldOutlineRuntimeHookForSize(v.AuxSym)) {
						localHookCalls = append(localHookCalls, v)
						wantLocalHooks[v.AuxSym] = true
					}
					continue
				}
				if opts.OptimizeSize && shouldOutlineRuntimeHookForSize(v.AuxSym) {
					continue
				}
				wantHooks[v.AuxSym] = true
			}
		}
		if len(fnWBCalls) > 0 {
			var loopBlks []bool
			outlineNonLoop := opts.OptimizeSize
			if opts.OptimizeSize || opts.OutlineDenseNonLoopWB {
				loopBlks = computeLIRLoopBlocks(fn, domCache)
			}
			if !outlineNonLoop && opts.OutlineDenseNonLoopWB {
				if strings.HasSuffix(fn.Spec.Sym, "$resume") {
					outlineNonLoop = true
				} else {
					nonLoopWBs := 0
					for _, bid := range fnWBBlks {
						if !loopBlks[bid] {
							nonLoopWBs++
						}
					}
					outlineNonLoop = nonLoopWBs >= 8
				}
			}
			inlineSet := make(map[ssa.ValueID]bool, len(fnWBCalls))
			for i, v := range fnWBCalls {
				if outlineNonLoop && !loopBlks[fnWBBlks[i]] {
					continue
				}
				inlineSet[v.ID] = true
			}
			// Coalesce safepoint-free runs of >= 2 inline WBs in any block so
			// all stores in the run share one runtime.gcPhase load & branch.
			coalescedSet := make(map[ssa.ValueID]bool)
			for bi := range fn.NumBlocks() {
				bid := ssa.BlockID(bi)
				b := fn.Block(bid)
				var run []ssa.ValueID
				flushRun := func() {
					if len(run) >= 2 {
						coalescedRuns = append(coalescedRuns, coalescedWBRun{fn: fn, bid: bid, wbIDs: run})
						for _, wid := range run {
							coalescedSet[wid] = true
							wantHooks[fn.Value(wid).AuxSym+"Cond"] = true
						}
					}
					run = nil
				}
				for vi := range b.NumValues() {
					v := fn.Value(b.ValueID(vi))
					if inlineSet[v.ID] {
						run = append(run, v.ID)
						continue
					}
					if v.Op == lir.OpCall || v.Op == lir.OpCallIndirect || v.Op == lir.OpInlineAsm {
						flushRun()
					}
				}
				flushRun()
			}
			for _, v := range fnWBCalls {
				if !inlineSet[v.ID] || coalescedSet[v.ID] {
					continue
				}
				wbCalls = append(wbCalls, v)
				wantHooks[v.AuxSym] = true
			}
		}
	}
	if len(wantHooks) == 0 && len(wantLocalHooks) == 0 && len(pmShadowCalls) == 0 {
		if opts.OptimizeSize || opts.MinSize {
			CompactGCPopExits(cgu, domCache)
		}
		return nil
	}

	for _, site := range pmShadowCalls {
		site.v.SetAuxSym(site.pmSym)
		if site.isPush {
			frm := site.v.ArgID(1)
			site.fn.SetValueArgs(site.v.ID, frm)
			if _, hasSig := site.fn.CallSig(site.v.ID); hasSig {
				site.fn.SetCallSig(site.v.ID, lir.FuncSig{
					CallConv: lir.CCGo,
					Params:   []lir.ParamSpec{{TypeID: site.fn.ValTypeID(frm)}},
				})
			}
		} else {
			site.fn.SetValueArgs(site.v.ID)
			if _, hasSig := site.fn.CallSig(site.v.ID); hasSig {
				site.fn.SetCallSig(site.v.ID, lir.FuncSig{CallConv: lir.CCGo})
			}
		}
	}
	for _, v := range wbCalls {
		v.SetAuxSym("__llgo.inline." + v.AuxSym[len("runtime."):])
	}
	for _, v := range localHookCalls {
		v.SetAuxSym("__llgo.inline." + v.AuxSym[len("runtime."):])
	}

	ptrAlign := cgu.AddrSize
	i32Align := int64(4)
	if cgu.AddrSize == 2 {
		ptrAlign = 1
		i32Align = 1
	}
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, cgu.AddrSize, ptrAlign)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i32T := cgu.AddType(lir.PhysI32, 4, i32Align)
	wordT := i32T
	if wordSize == 8 {
		wordT = cgu.AddType(lir.PhysI64, 8, 8)
	}

	for _, cr := range coalescedRuns {
		b := cr.fn.Block(cr.bid)
		firstID := cr.wbIDs[0]
		pos := -1
		for vi := range b.NumValues() {
			if b.ValueID(vi) == firstID {
				pos = vi
				break
			}
		}
		if pos < 0 {
			continue
		}
		gcStateAddr := cr.fn.InsertValueAt(cr.bid, pos, lir.OpSymAddr, ptrT, 0, "runtime.gcPhase")
		gcState := cr.fn.InsertValueAt(cr.bid, pos+1, lir.OpLoad, i32T, 4, "", gcStateAddr)
		wbOn := cr.fn.InsertValueAt(cr.bid, pos+2, lir.OpTrunc, i1T, 0, "", gcState)
		for _, wid := range cr.wbIDs {
			w := cr.fn.Value(wid)
			a0, a1 := w.ArgID(0), w.ArgID(1)
			w.SetAuxSym("__llgo.inline." + w.AuxSym[len("runtime."):] + "Cond")
			cr.fn.SetValueArgs(w.ID, wbOn, a0, a1)
		}
	}
	if opts.OptimizeSize || opts.MinSize {
		CompactGCPopExits(cgu, domCache)
	}

	// When any attached inline hook directly references runtime.gTLS, emit an
	// explicit external global declaration whose TLSModel matches staticdata
	// (TLSInitialExec on native OS targets, plain global on Wasm/baremetal).
	if wantHooks["runtime.tlsPtr"] || wantHooks["runtime.getClosureCtx"] || wantHooks["runtime.setClosureCtx"] ||
		wantHooks["runtime.coroSuspend"] || wantLocalHooks["runtime.coroSuspend"] || wantHooks["runtime.dstackPush"] ||
		len(pmShadowCalls) > 0 {
		hasGTLS := false
		for i := range cgu.Globals {
			if cgu.Globals[i].Sym == "runtime.gTLS" {
				hasGTLS = true
				break
			}
		}
		if !hasGTLS {
			tlsModel := lir.TLSNone
			if opts.UseNativeTLS {
				tlsModel = lir.TLSInitialExec
			}
			cgu.Globals = append(cgu.Globals, lir.Global{
				Sym:        "runtime.gTLS",
				TypeID:     i8T,
				Linkage:    lir.LinkExternal,
				TLSModel:   tlsModel,
				ExternDecl: true,
			})
		}
	}

	type hookEmitReq struct {
		origSym string
		emitSym string
		local   bool
	}
	reqs := make([]hookEmitReq, 0, len(wantHooks)+len(wantLocalHooks))
	for sym := range wantHooks {
		reqs = append(reqs, hookEmitReq{origSym: sym, emitSym: sym})
	}
	for sym := range wantLocalHooks {
		emitSym := "__llgo.inline." + sym[len("runtime."):]
		if !defined[emitSym] {
			reqs = append(reqs, hookEmitReq{origSym: sym, emitSym: emitSym, local: true})
		}
	}
	slices.SortFunc(reqs, func(a, b hookEmitReq) int {
		if a.emitSym < b.emitSym {
			return -1
		}
		if a.emitSym > b.emitSym {
			return 1
		}
		return 0
	})

	getOrAddHookFunc := func(spec lir.FuncSpec) *lir.Func {
		var fn *lir.Func
		if existing := cgu.Func(spec.Sym); existing != nil && existing.NumBlocks() == 0 {
			existing.Spec = spec
			fn = existing
		} else {
			fn = cgu.AddFunc(spec)
		}
		fn.DebugMeta = &lir.FuncDebugMeta{
			Name:   spec.Sym,
			IsGlue: true,
		}
		return fn
	}

	tlsLayout := gc.TLSLayoutForTarget(wordSize, cgu.AddrSize)
	sfLayout := gc.ShadowFrameLayoutForTarget(wordSize)
	coroABI := gc.CoroFrameABIForTarget(wordSize, cgu.AddrSize)

	if len(wantPMShadow) > 0 {
		pmSyms := make([]string, 0, len(wantPMShadow))
		for s := range wantPMShadow {
			if !defined[s] {
				pmSyms = append(pmSyms, s)
			}
		}
		slices.Sort(pmSyms)
		for _, pmSym := range pmSyms {
			emitPMShadowHelper(getOrAddHookFunc, pmSym, sfLayout, wordSize, ptrAlign, voidT, ptrT, i32T, wordT)
		}
	}

	for _, req := range reqs {
		sym := req.origSym
		link := lir.LinkAvailableExternally
		vis := lir.VisDefault
		if req.local {
			link = lir.LinkInternal
			vis = lir.VisHidden
		} else if attachDStackInlineHook(cgu, sym, getOrAddHookFunc, tlsLayout, voidT, ptrT, i1T, i8T, i32T, wordT) {
			continue
		}
		switch sym {
		case "runtime.tlsPtr":
			fn := getOrAddHookFunc(lir.FuncSpec{
				Sym:     req.emitSym,
				Linkage: link,
				Vis:     vis,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig:     lir.FuncSig{Results: []lir.TypeID{ptrT}},
			})
			b0 := fn.AddBlock()
			addr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
			fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{addr}, nil)

		case "runtime.getClosureCtx":
			fn := getOrAddHookFunc(lir.FuncSpec{
				Sym:     req.emitSym,
				Linkage: link,
				Vis:     vis,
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
				Sym:     req.emitSym,
				Linkage: link,
				Vis:     vis,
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
				Sym:     req.emitSym,
				Linkage: link,
				Vis:     vis,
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
				Sym:     req.emitSym,
				Linkage: link,
				Vis:     vis,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig: lir.FuncSig{
					Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: ptrT}},
				},
			})
			b0 := fn.AddBlock()
			tls := fn.AddValue(b0, lir.OpParam, ptrT, 0, "tls")
			frame := fn.AddValue(b0, lir.OpParam, ptrT, 1, "frame")
			nsPtr := fn.AddValue(b0, lir.OpFieldPtr, ptrT, sfLayout.NSlotsOffset, "", frame)
			if wordSize == 8 && sfLayout.NRangesOffset == sfLayout.NSlotsOffset+4 {
				// Combine NSlots (uint32) and NRanges (uint32, 0) into one
				// 64-bit store of int64(nslots) on little-endian LP64.
				hdrVal := fn.AddValue(b0, lir.OpConstInt, wordT, nslots, "")
				_ = fn.AddValue(b0, lir.OpStore, voidT, 8, "", nsPtr, hdrVal)
			} else {
				nsVal := fn.AddValue(b0, lir.OpConstInt, i32T, nslots, "")
				_ = fn.AddValue(b0, lir.OpStore, voidT, 4, "", nsPtr, nsVal)
				nrPtr := fn.AddValue(b0, lir.OpFieldPtr, ptrT, sfLayout.NRangesOffset, "", frame)
				z32 := fn.AddValue(b0, lir.OpConstInt, i32T, 0, "")
				_ = fn.AddValue(b0, lir.OpStore, voidT, 4, "", nrPtr, z32)
			}
			prev := fn.AddValue(b0, lir.OpLoad, ptrT, ptrAlign, "", tls)
			_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", frame, prev)
			_ = fn.AddValue(b0, lir.OpStore, voidT, ptrAlign, "", tls, frame)
			fn.SetBlock(b0, lir.BlockRet, nil, nil)

		case "runtime.coroSuspend":
			fn := getOrAddHookFunc(lir.FuncSpec{
				Sym:     req.emitSym,
				Linkage: link,
				Vis:     vis,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig: lir.FuncSig{
					Params: []lir.ParamSpec{{TypeID: i32T}, {TypeID: ptrT}},
				},
			})
			b0 := fn.AddBlock()
			bSet := fn.AddBlock()
			bDone := fn.AddBlock()
			stateVal := fn.AddValue(b0, lir.OpParam, i32T, 0, "state")
			frameVal := fn.AddValue(b0, lir.OpParam, ptrT, 1, "frame")
			nullP := fn.AddValue(b0, lir.OpConstNull, ptrT, 0, "")
			nonNil := fn.AddValue(b0, lir.OpICmp, i1T, lir.ICmpNE, "", frameVal, nullP)
			fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{nonNil}, []ssa.BlockID{bSet, bDone})
			statePtr := fn.AddValue(bSet, lir.OpFieldPtr, ptrT, coroABI.StateOffset, "", frameVal)
			_ = fn.AddValue(bSet, lir.OpStore, voidT, 4, "", statePtr, stateVal)
			tlsAddr := fn.AddValue(bSet, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
			suspPtr := fn.AddValue(bSet, lir.OpFieldPtr, ptrT, tlsLayout.SuspFrameOffset, "", tlsAddr)
			_ = fn.AddValue(bSet, lir.OpStore, voidT, ptrAlign, "", suspPtr, frameVal)
			fn.SetBlock(bSet, lir.BlockPlain, nil, []ssa.BlockID{bDone})
			fn.SetBlock(bDone, lir.BlockRet, nil, nil)

		case "runtime.gcPop":
			fn := getOrAddHookFunc(lir.FuncSpec{
				Sym:     req.emitSym,
				Linkage: link,
				Vis:     vis,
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

		case "runtime.gcWriteBarrier", "runtime.gcWriteBarrierRange":
			isRange := sym == "runtime.gcWriteBarrierRange"
			inlineSym := "__llgo.inline." + sym[len("runtime."):]
			if defined[inlineSym] {
				continue
			}
			arg1T := ptrT
			arg1Name := "val"
			if isRange {
				arg1T = wordT
				arg1Name = "sz"
			}
			fn := cgu.AddFunc(lir.FuncSpec{
				Sym:     inlineSym,
				Linkage: lir.LinkInternal,
				Vis:     lir.VisHidden,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig: lir.FuncSig{
					Params: []lir.ParamSpec{{TypeID: ptrT}, {TypeID: arg1T}},
				},
			})
			fn.DebugMeta = &lir.FuncDebugMeta{Name: inlineSym, IsGlue: true}
			b0 := fn.AddBlock()
			bSlow := fn.AddBlock()
			bDone := fn.AddBlock()
			dst := fn.AddValue(b0, lir.OpParam, ptrT, 0, "dst")
			a1 := fn.AddValue(b0, lir.OpParam, arg1T, 1, arg1Name)
			gcStateAddr := fn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gcPhase")
			// Plain load is sound because STW synchronizes all Ms before writing gcPhase.
			// gcPhase is 0 (Off), 1 (Mark), or 2 (Sweep): bit 0 is set iff Mark.
			gcState := fn.AddValue(b0, lir.OpLoad, i32T, 4, "", gcStateAddr)
			on := fn.AddValue(b0, lir.OpTrunc, i1T, 0, "", gcState)
			cFalse := fn.AddValue(b0, lir.OpConstInt, i1T, 0, "")
			unlikelyOn := fn.AddValue(b0, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", on, cFalse)
			fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{unlikelyOn}, []ssa.BlockID{bSlow, bDone})
			slow := fn.AddValue(bSlow, lir.OpCall, voidT, 0, sym, dst, a1)
			fn.Value(slow).AddFlags(lir.FlagTail | lir.FlagNoUnwind)
			fn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bDone})
			fn.SetBlock(bDone, lir.BlockRet, nil, nil)

		case "runtime.gcWriteBarrierCond", "runtime.gcWriteBarrierRangeCond":
			isRange := sym == "runtime.gcWriteBarrierRangeCond"
			targetSym := "runtime.gcWriteBarrier"
			arg1T := ptrT
			arg1Name := "val"
			if isRange {
				targetSym = "runtime.gcWriteBarrierRange"
				arg1T = wordT
				arg1Name = "sz"
			}
			inlineSym := "__llgo.inline." + sym[len("runtime."):]
			if defined[inlineSym] {
				continue
			}
			fn := cgu.AddFunc(lir.FuncSpec{
				Sym:     inlineSym,
				Linkage: lir.LinkInternal,
				Vis:     lir.VisHidden,
				Attr:    lir.AttrAlwaysInline | lir.AttrNoUnwind,
				Sig: lir.FuncSig{
					Params: []lir.ParamSpec{{TypeID: i1T}, {TypeID: ptrT}, {TypeID: arg1T}},
				},
			})
			fn.DebugMeta = &lir.FuncDebugMeta{Name: inlineSym, IsGlue: true}
			b0 := fn.AddBlock()
			bSlow := fn.AddBlock()
			bDone := fn.AddBlock()
			on := fn.AddValue(b0, lir.OpParam, i1T, 0, "wbOn")
			dst := fn.AddValue(b0, lir.OpParam, ptrT, 1, "dst")
			a1 := fn.AddValue(b0, lir.OpParam, arg1T, 2, arg1Name)
			cFalse := fn.AddValue(b0, lir.OpConstInt, i1T, 0, "")
			unlikelyOn := fn.AddValue(b0, lir.OpLLVMIntrinsic, i1T, 0, "llvm.expect.i1", on, cFalse)
			fn.SetBlock(b0, lir.BlockIf, []ssa.ValueID{unlikelyOn}, []ssa.BlockID{bSlow, bDone})
			slow := fn.AddValue(bSlow, lir.OpCall, voidT, 0, targetSym, dst, a1)
			fn.Value(slow).AddFlags(lir.FlagTail | lir.FlagNoUnwind)
			fn.SetBlock(bSlow, lir.BlockPlain, nil, []ssa.BlockID{bDone})
			fn.SetBlock(bDone, lir.BlockRet, nil, nil)
		}
	}

	if !opts.SkipVerify {
		if err := cgu.Verify(); err != nil {
			return fmt.Errorf("gcshadow: AttachRuntimeInlineHooks verify failed: %w", err)
		}
		cgu.Hash = cgu.ComputeHash()
	}
	return nil
}

func isLocalReplicableRuntimeHookSym(sym string) bool {
	switch sym {
	case "runtime.gcPush", "runtime.gcPush1", "runtime.gcPush2", "runtime.gcPush3", "runtime.gcPush4",
		"runtime.gcPushN", "runtime.gcPop", "runtime.coroSuspend":
		return true
	default:
		return false
	}
}

func isInlineableRuntimeHookCall(v *lir.Value, wordSize int64) bool {
	switch v.AuxSym {
	case "runtime.tlsPtr", "runtime.getClosureCtx":
		return v.Type().Kind() == lir.PhysPtr && v.NumArgs() == 0
	case "runtime.setClosureCtx":
		return v.Type().Kind() == lir.PhysVoid && v.NumArgs() == 1 && v.Arg(0).Type().Kind() == lir.PhysPtr
	case "runtime.coroSuspend":
		return v.Type().Kind() == lir.PhysVoid && v.NumArgs() == 2 &&
			v.Arg(0).Type().Kind() == lir.PhysI32 &&
			v.Arg(1).Type().Kind() == lir.PhysPtr
	case "runtime.gcPush", "runtime.gcPush1", "runtime.gcPush2", "runtime.gcPush3", "runtime.gcPush4", "runtime.gcPushN", "runtime.gcPop":
		return v.Type().Kind() == lir.PhysVoid && v.NumArgs() == 2 &&
			v.Arg(0).Type().Kind() == lir.PhysPtr &&
			v.Arg(1).Type().Kind() == lir.PhysPtr
	case "runtime.gcWriteBarrier":
		return v.Type().Kind() == lir.PhysVoid && v.NumArgs() == 2 &&
			v.Arg(0).Type().Kind() == lir.PhysPtr &&
			v.Arg(1).Type().Kind() == lir.PhysPtr
	case "runtime.gcWriteBarrierRange":
		if v.Type().Kind() != lir.PhysVoid || v.NumArgs() != 2 ||
			v.Arg(0).Type().Kind() != lir.PhysPtr {
			return false
		}
		k := v.Arg(1).Type().Kind()
		return (wordSize == 8 && k == lir.PhysI64) || (wordSize == 4 && k == lir.PhysI32)
	default:
		return isInlineableDStackHookCall(v, wordSize)
	}
}

func shouldOutlineRuntimeHookForSize(sym string) bool {
	switch sym {
	case "runtime.dstackPush", "runtime.dstackPop", "runtime.coroSuspend":
		return true
	}
	return false
}

func skipInlineWBForFunc(fn *lir.Func) bool {
	if fn.Spec.Attr&(lir.AttrCold|lir.AttrMinSize|lir.AttrOptSize) != 0 {
		return true
	}
	sym := fn.Spec.Sym
	return strings.HasSuffix(sym, ".init") || strings.Contains(sym, ".init#") ||
		strings.Contains(sym, ".init$p") || strings.HasSuffix(sym, "$resumeUnwind")
}

func computeLIRLoopBlocks(fn *lir.Func, cache *ssa.Cache) []bool {
	n := fn.NumBlocks()
	inLoop := make([]bool, n)
	if n <= 1 {
		return inLoop
	}
	if cache != nil {
		cache.Reset()
	}
	dt := ssa.BuildDomTreeWithCache(fn, cache)
	for _, lp := range dt.Loops(fn) {
		for _, b := range lp.Blocks {
			inLoop[b] = true
		}
	}
	return inLoop
}
