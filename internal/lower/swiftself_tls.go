package lower

import (
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// TargetSupportsSwiftSelfTLS reports whether spec pins &runtime.gTLS in an
// LLVM `ptr swiftself nonnull dereferenceable(64)` parameter mapped to a
// dedicated C-ABI callee-saved register (ARM64 x20, AMD64 r13) with zero
// impact on general argument registers or stack argument layout.
func TargetSupportsSwiftSelfTLS(spec *target.Spec) bool {
	if !targetSupportsNativeTLS(spec) {
		return false
	}
	return spec.GOARCH == "arm64" || spec.GOARCH == "amd64"
}

// isSwiftSelfReloadEntrySym lists non-swiftself symbols that may carry CCGo in
// LIR: LLVM intrinsics (`llvm.*`), synthetic SIMD feature-leaf helpers
// (`__llgo_simd_*`), runtime functions invoked directly from C, OS kernels,
// unwinders (`_Unwind_Resume`, `__llgo_eh_personality`), PCLN hooks, or Plan 9
// assembly without a swiftself %tls argument. Defined reload entries keep their
// C-compatible signature and reload &runtime.gTLS once at entry.
func isSwiftSelfReloadEntrySym(sym string) bool {
	if strings.HasPrefix(sym, "llvm.") || strings.HasPrefix(sym, "__llgo_simd_") {
		return true
	}
	switch sym {
	case "__llgo_eh_personality",
		"_Unwind_Resume",
		"__llgo_rt_capture_panic_stack":
		return true
	}
	if name, ok := strings.CutPrefix(sym, "runtime."); ok {
		switch name {
		case "rtWorkerEntry",
			"rtSysmonEntry",
			"winProfThreadEntry",
			"rtExtThreadDestructor",
			"ehStopFn",
			"ehBacktraceCallback",
			"rtArm64FaultProbeCB",
			"rtSigHandler",
			"rtProfSigHandler",
			"rtDarwinFaultSigHandler",
			"rtLinuxFaultSigHandler",
			"rtWinVEHHandler",
			"rtPanicFault",
			"rtReflectMakeFuncCall",
			"gcAfterCOWForkInChild",
			"memmove",
			"memclrNoHeapPointers":
			return true
		}
	}
	return false
}

// isAsyncSignalSafeNoTLSEntry reports whether sym is an async-signal handler
// whose entire transitive call graph never dereferences TLS, so it must pass a
// stack-allocated dummy buffer rather than calling Darwin _tlv_get_addr.
func isAsyncSignalSafeNoTLSEntry(sym string) bool {
	return sym == "runtime.rtSigHandler"
}

// applySwiftSelfTLS runs Stage 6.4e register-pinned TLS lowering over cgu on
// 64-bit native-TLS targets (ARM64 x20, AMD64 r13):
//  1. Every non-entry CCGo function receives a trailing
//     `ptr swiftself nonnull dereferenceable(64) %tls` parameter.
//  2. Inside every function, OpSymAddr("runtime.gTLS"), runtime.tlsPtr(),
//     runtime.getClosureCtx(), and runtime.setClosureCtx() lower directly to
//     %tls (0 instructions for tls, 1 load/store off x20/r13 for closureCtx).
//  3. C-to-Go entry boundaries (CCC/CCStdcall wrappers and runtime C/OS/asm
//     entry points) reload &runtime.gTLS once in entry block b0 and pass %tls
//     to all CCGo callees.
//  4. Unreferenced available_externally TLS/closureCtx hooks and unused
//     ExternDecl runtime.gTLS globals are pruned from non-runtime CGUs.
func applySwiftSelfTLS(cgu *lir.CGU, wordSize int64, spec *target.Spec, omitTLS map[string]bool) {
	if cgu == nil || !TargetSupportsSwiftSelfTLS(spec) {
		return
	}

	tlsLayout := gc.TLSLayoutForTarget(wordSize, cgu.AddrSize)
	voidT := findOrAddScalarType(cgu, lir.PhysVoid, 0, 1)
	i8T := findOrAddScalarType(cgu, lir.PhysI8, 1, 1)
	ptrT := findOrAddScalarType(cgu, lir.PhysPtr, cgu.AddrSize, cgu.AddrSize)
	tlsParamSpec := lir.ParamSpec{
		TypeID:     ptrT,
		Attr:       lir.ParamSwiftSelf | lir.ParamNonNull,
		DerefBytes: tlsLayout.Size,
	}

	bySym := make(map[string]*lir.Func, len(cgu.Funcs))
	funcKnown := make(map[string]bool, len(cgu.Funcs))
	origParams := make(map[string][]lir.ParamSpec, len(cgu.Funcs))
	origResults := make(map[string][]lir.TypeID, len(cgu.Funcs))
	funcReceivesTLS := make(map[string]bool, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn == nil {
			continue
		}
		bySym[fn.Spec.Sym] = fn
		funcKnown[fn.Spec.Sym] = true
		origParams[fn.Spec.Sym] = slices.Clone(fn.Spec.Sig.Params)
		if len(fn.Spec.Sig.Results) > 0 {
			origResults[fn.Spec.Sym] = slices.Clone(fn.Spec.Sig.Results)
		}
		if fn.Spec.Sig.CallConv == lir.CCGo && !isSwiftSelfReloadEntrySym(fn.Spec.Sym) && !omitTLS[fn.Spec.Sym] {
			funcReceivesTLS[fn.Spec.Sym] = true
		}
	}

	calleeUsesSwiftSelf := func(fn *lir.Func, v *lir.Value) bool {
		sym := v.AuxSym
		if sym == "" || isSwiftSelfReloadEntrySym(sym) {
			return false
		}
		if funcKnown[sym] {
			return funcReceivesTLS[sym]
		}
		cc := lir.CallConv(v.AuxInt)
		if cs, ok := fn.CallSig(v.ID); ok && cs.CallConv != lir.CCGo {
			cc = cs.CallConv
		}
		return cc == lir.CCGo
	}

	indirectUsesSwiftSelf := func(fn *lir.Func, v *lir.Value) bool {
		cc := lir.CallConv(v.AuxInt)
		if cs, ok := fn.CallSig(v.ID); ok && cs.CallConv != lir.CCGo {
			cc = cs.CallConv
		}
		return cc == lir.CCGo
	}

	// Precompute real-TLS reload needs for non-swiftself entry functions before
	// rewriting any function body, then release bySym so old pre-rewrite *lir.Func
	// instances can be garbage-collected immediately as each function is replaced.
	var entryNeedsRealTLS map[string]bool
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 || funcReceivesTLS[fn.Spec.Sym] {
			continue
		}
		if funcNeedsRealTLSReload(fn, bySym, calleeUsesSwiftSelf, indirectUsesSwiftSelf) {
			if entryNeedsRealTLS == nil {
				entryNeedsRealTLS = make(map[string]bool)
			}
			entryNeedsRealTLS[fn.Spec.Sym] = true
		}
	}
	bySym = nil

	// Update declarations and determine which defined functions need body rewrites.
	needGTLSDecl := false
	for fi := range cgu.Funcs {
		fn := cgu.Funcs[fi]
		if fn == nil {
			continue
		}
		receivesTLS := funcReceivesTLS[fn.Spec.Sym]
		if receivesTLS {
			fn.Spec.Sig.Params = append(fn.Spec.Sig.Params, tlsParamSpec)
		}
		if fn.NumBlocks() == 0 {
			continue
		}
		if !funcNeedsSwiftSelfBodyRewrite(fn, calleeUsesSwiftSelf, indirectUsesSwiftSelf) {
			continue
		}
		reloaded := rewriteFuncWithSwiftSelfTLS(
			cgu, fi, fn, receivesTLS, entryNeedsRealTLS[fn.Spec.Sym], tlsParamSpec, tlsLayout,
			voidT, ptrT, origParams, origResults, calleeUsesSwiftSelf, indirectUsesSwiftSelf,
		)
		if reloaded {
			needGTLSDecl = true
		}
	}

	// Prune now-unreferenced available_externally TLS/closureCtx hooks so pure
	// Go CGUs carry zero dead TLS helpers.
	referenced := collectReferencedCallSyms(cgu)
	keptFuncs := cgu.Funcs[:0]
	for _, fn := range cgu.Funcs {
		if fn != nil && fn.Spec.Linkage == lir.LinkAvailableExternally {
			switch fn.Spec.Sym {
			case "runtime.tlsPtr", "runtime.getClosureCtx", "runtime.setClosureCtx":
				if !referenced[fn.Spec.Sym] {
					continue
				}
			}
		}
		keptFuncs = append(keptFuncs, fn)
	}
	cgu.Funcs = keptFuncs

	// Keep ExternDecl runtime.gTLS iff a non-runtime CGU actually reloads TLS
	// (e.g. a C-to-Go //export wrapper) or still references it in static global
	// relocations; prune unused declarations otherwise.
	hasDefinedGTLS := false
	hasExternGTLS := false
	for i := range cgu.Globals {
		if cgu.Globals[i].Sym == "runtime.gTLS" {
			if cgu.Globals[i].ExternDecl {
				hasExternGTLS = true
			} else {
				hasDefinedGTLS = true
			}
		}
		for _, rel := range cgu.Globals[i].Relocs {
			if rel.Sym == "runtime.gTLS" {
				needGTLSDecl = true
			}
		}
	}
	if !hasDefinedGTLS {
		if needGTLSDecl && !hasExternGTLS {
			cgu.Globals = append(cgu.Globals, lir.Global{
				Sym:        "runtime.gTLS",
				TypeID:     i8T,
				Linkage:    lir.LinkExternal,
				TLSModel:   lir.TLSInitialExec,
				ExternDecl: true,
			})
		} else if !needGTLSDecl && hasExternGTLS {
			keptGlobals := cgu.Globals[:0]
			for i := range cgu.Globals {
				if cgu.Globals[i].Sym == "runtime.gTLS" && cgu.Globals[i].ExternDecl {
					continue
				}
				keptGlobals = append(keptGlobals, cgu.Globals[i])
			}
			cgu.Globals = keptGlobals
		}
	}
}

func findOrAddScalarType(cgu *lir.CGU, kind lir.PhysKind, size, align int64) lir.TypeID {
	for ti := range cgu.NumTypes() {
		id := lir.TypeID(ti)
		t := cgu.Type(id)
		if t.Kind() == kind && t.Size() == size && t.Align() == align {
			return id
		}
	}
	return cgu.AddType(kind, size, align)
}

func isInlineTLSHookCall(v *lir.Value) bool {
	if v.Op != lir.OpCall {
		return false
	}
	switch v.AuxSym {
	case "runtime.tlsPtr", "runtime.getClosureCtx":
		return v.NumArgs() == 0
	case "runtime.setClosureCtx":
		return v.NumArgs() == 1
	}
	return false
}

func funcNeedsSwiftSelfBodyRewrite(
	fn *lir.Func,
	calleeUsesSwiftSelf func(*lir.Func, *lir.Value) bool,
	indirectUsesSwiftSelf func(*lir.Func, *lir.Value) bool,
) bool {
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		for vi := range b.NumValues() {
			v := b.Value(vi)
			switch v.Op {
			case lir.OpSymAddr:
				if v.AuxSym == "runtime.gTLS" {
					return true
				}
			case lir.OpCall:
				if isInlineTLSHookCall(v) || calleeUsesSwiftSelf(fn, v) {
					return true
				}
			case lir.OpCallIndirect:
				if indirectUsesSwiftSelf(fn, v) {
					return true
				}
			}
		}
	}
	return false
}

func collectReferencedCallSyms(cgu *lir.CGU) map[string]bool {
	refs := make(map[string]bool)
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		for bi := range fn.NumBlocks() {
			b := fn.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				if v.Op == lir.OpCall && v.AuxSym != "" {
					refs[v.AuxSym] = true
				}
			}
		}
	}
	return refs
}

// funcNeedsRealTLSReload reports whether a non-swiftself entry function (such
// as a C-to-Go //export wrapper or runtime C/OS callback) can transitively
// reach any TLS read/write, indirect CCGo call, or external CCGo callee. Pure
// intra-CGU leaf wrappers (e.g. standalone C exports calling only local leaf
// Go helpers) and async-signal handlers pass a local stack-allocated dummy
// buffer instead, avoiding both OS-TLS overhead and spurious undefined
// references to runtime.gTLS in runtime-free standalone links.
func funcNeedsRealTLSReload(
	root *lir.Func,
	bySym map[string]*lir.Func,
	calleeUsesSwiftSelf func(*lir.Func, *lir.Value) bool,
	indirectUsesSwiftSelf func(*lir.Func, *lir.Value) bool,
) bool {
	if isAsyncSignalSafeNoTLSEntry(root.Spec.Sym) {
		return false
	}
	visited := map[string]bool{root.Spec.Sym: true}
	queue := []*lir.Func{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for bi := range cur.NumBlocks() {
			b := cur.BlockAt(bi)
			for vi := range b.NumValues() {
				v := b.Value(vi)
				switch v.Op {
				case lir.OpSymAddr:
					if v.AuxSym == "runtime.gTLS" {
						return true
					}
				case lir.OpCall:
					if isInlineTLSHookCall(v) {
						return true
					}
					if calleeUsesSwiftSelf(cur, v) {
						callee := bySym[v.AuxSym]
						if callee == nil || callee.NumBlocks() == 0 {
							return true
						}
						if !visited[callee.Spec.Sym] {
							visited[callee.Spec.Sym] = true
							queue = append(queue, callee)
						}
					}
				case lir.OpCallIndirect:
					if indirectUsesSwiftSelf(cur, v) {
						return true
					}
				}
			}
		}
	}
	return false
}

func rewriteFuncWithSwiftSelfTLS(
	cgu *lir.CGU,
	fnIdx int,
	preFn *lir.Func,
	receivesTLS bool,
	needsRealTLSReload bool,
	tlsParamSpec lir.ParamSpec,
	tlsLayout gc.TLSLayout,
	voidT, ptrT lir.TypeID,
	origParams map[string][]lir.ParamSpec,
	origResults map[string][]lir.TypeID,
	calleeUsesSwiftSelf func(*lir.Func, *lir.Value) bool,
	indirectUsesSwiftSelf func(*lir.Func, *lir.Value) bool,
) (reloadedGTLS bool) {
	postFn := cgu.NewDetachedFunc(preFn.Spec)
	postFn.Reserve(preFn.NumBlocks(), preFn.NumValues()+8, preFn.NumValues()*2+16)
	cgu.Funcs[fnIdx] = postFn

	nBlocks := preFn.NumBlocks()
	for range nBlocks {
		postFn.AddBlock()
	}

	invoked := make(map[ssa.ValueID]bool)
	for bi := range nBlocks {
		ob := preFn.BlockAt(bi)
		if ob.Kind() == lir.BlockInvoke && ob.NumControls() > 0 {
			invoked[ob.Control(0)] = true
		}
	}

	b0 := ssa.BlockID(0)
	var tlsVal ssa.ValueID
	if receivesTLS {
		tlsIdx := int64(len(postFn.Spec.Sig.Params) - 1)
		tlsVal = postFn.AddValue(b0, lir.OpParam, ptrT, tlsIdx, "tls")
	} else if !needsRealTLSReload {
		i8T := findOrAddScalarType(cgu, lir.PhysI8, 1, 1)
		wordT := findOrAddScalarType(cgu, lir.PhysI32, 4, 4)
		if cgu.AddrSize == 8 {
			wordT = findOrAddScalarType(cgu, lir.PhysI64, 8, 8)
		}
		tlsVal = postFn.AddValue(b0, lir.OpStackAlloc, ptrT, tlsLayout.Size, "local_dummy_tls")
		postFn.Value(tlsVal).AddFlags(lir.EncodeAlignFlag(tlsLayout.Align))
		zeroB := postFn.AddValue(b0, lir.OpConstInt, i8T, 0, "")
		szVal := postFn.AddValue(b0, lir.OpConstInt, wordT, tlsLayout.Size, "")
		postFn.AddValue(b0, lir.OpMemset, voidT, tlsLayout.Align, "", tlsVal, zeroB, szVal)
	} else {
		tlsVal = postFn.AddValue(b0, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
		reloadedGTLS = true
	}

	// Visit reachable blocks in RPO first so all defining values are mapped
	// before non-Phi uses, then visit any unreachable blocks so cgu.Verify
	// validates every value cleanly.
	rpo := preFn.DomTree().RPO()
	visited := make([]bool, nBlocks)
	order := make([]ssa.BlockID, 0, nBlocks)
	for _, bid := range rpo {
		visited[bid] = true
		order = append(order, bid)
	}
	for bi := range nBlocks {
		if !visited[bi] {
			order = append(order, ssa.BlockID(bi))
		}
	}

	valMap := make([]ssa.ValueID, preFn.NumValues())
	type deferredArgs struct {
		preID  ssa.ValueID
		postID ssa.ValueID
		addTLS bool
	}
	var deferred []deferredArgs

	copyValDebug := func(dst, src *lir.Value) {
		if src.Loc.FileIdx != 0 || src.Loc.Line != 0 || src.Loc.Col != 0 {
			dst.SetLoc(src.Loc)
		}
		if src.InlSite != 0 {
			dst.SetInlSite(src.InlSite)
		}
	}

	buildSwiftSelfCallSig := func(v *lir.Value, isIndirect bool) lir.FuncSig {
		argStart := 0
		if isIndirect {
			argStart = 1
		}
		nOrigArgs := v.NumArgs() - argStart
		if cs, ok := preFn.CallSig(v.ID); ok && len(cs.Params) == nOrigArgs {
			newCS := cs
			newCS.CallConv = lir.CCGo
			newCS.Params = make([]lir.ParamSpec, nOrigArgs+1)
			copy(newCS.Params, cs.Params)
			newCS.Params[nOrigArgs] = tlsParamSpec
			return newCS
		}
		newCS := lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   make([]lir.ParamSpec, nOrigArgs+1),
		}
		if !isIndirect {
			if op, ok := origParams[v.AuxSym]; ok && len(op) == nOrigArgs {
				copy(newCS.Params, op)
			} else {
				for i := range nOrigArgs {
					newCS.Params[i] = lir.ParamSpec{TypeID: v.Arg(argStart + i).TypeID}
				}
			}
			if res := origResults[v.AuxSym]; len(res) > 0 {
				newCS.Results = slices.Clone(res)
			} else if v.Type().Kind() != lir.PhysVoid {
				newCS.Results = []lir.TypeID{v.TypeID}
			}
		} else {
			for i := range nOrigArgs {
				newCS.Params[i] = lir.ParamSpec{TypeID: v.Arg(argStart + i).TypeID}
			}
			if v.Type().Kind() != lir.PhysVoid {
				newCS.Results = []lir.TypeID{v.TypeID}
			}
		}
		newCS.Params[nOrigArgs] = tlsParamSpec
		return newCS
	}

	var argBuf []ssa.ValueID
	for _, bid := range order {
		ob := preFn.Block(bid)
		for vi := range ob.NumValues() {
			v := ob.Value(vi)

			// Rewrite OpSymAddr("runtime.gTLS") directly to %tls (+ optional offset).
			if v.Op == lir.OpSymAddr && v.AuxSym == "runtime.gTLS" {
				if v.AuxInt == 0 {
					if v.TypeID == ptrT {
						valMap[v.ID] = tlsVal
					} else {
						nid := postFn.AddValue(bid, lir.OpBitCast, v.TypeID, 0, "", tlsVal)
						copyValDebug(postFn.Value(nid), v)
						valMap[v.ID] = nid
					}
				} else {
					nid := postFn.AddValue(bid, lir.OpFieldPtr, v.TypeID, v.AuxInt, "", tlsVal)
					copyValDebug(postFn.Value(nid), v)
					valMap[v.ID] = nid
				}
				continue
			}

			// Rewrite runtime.tlsPtr / getClosureCtx / setClosureCtx directly onto %tls.
			if v.Op == lir.OpCall && !invoked[v.ID] && isInlineTLSHookCall(v) {
				switch v.AuxSym {
				case "runtime.tlsPtr":
					if v.TypeID == ptrT {
						valMap[v.ID] = tlsVal
					} else {
						nid := postFn.AddValue(bid, lir.OpBitCast, v.TypeID, 0, "", tlsVal)
						copyValDebug(postFn.Value(nid), v)
						valMap[v.ID] = nid
					}
				case "runtime.getClosureCtx":
					slot := postFn.AddValue(bid, lir.OpFieldPtr, ptrT, tlsLayout.ClosureCtxOffset, "tls.closureCtx", tlsVal)
					nid := postFn.AddValue(bid, lir.OpLoad, v.TypeID, cgu.AddrSize, "", slot)
					copyValDebug(postFn.Value(nid), v)
					valMap[v.ID] = nid
				case "runtime.setClosureCtx":
					slot := postFn.AddValue(bid, lir.OpFieldPtr, ptrT, tlsLayout.ClosureCtxOffset, "tls.closureCtx", tlsVal)
					arg := valMap[v.ArgID(0)]
					var nid ssa.ValueID
					if arg == ssa.NoValue {
						nid = postFn.AddValue(bid, lir.OpStore, voidT, cgu.AddrSize, "", slot, tlsVal)
						deferred = append(deferred, deferredArgs{preID: v.ID, postID: nid})
					} else {
						nid = postFn.AddValue(bid, lir.OpStore, voidT, cgu.AddrSize, "", slot, arg)
					}
					copyValDebug(postFn.Value(nid), v)
					valMap[v.ID] = nid
				}
				continue
			}

			addTLS := false
			if v.Op == lir.OpCall && calleeUsesSwiftSelf(preFn, v) {
				addTLS = true
			} else if v.Op == lir.OpCallIndirect && indirectUsesSwiftSelf(preFn, v) {
				addTLS = true
			}

			needDefer := v.Op == lir.OpPhi
			argBuf = argBuf[:0]
			if !needDefer {
				for ai := range v.NumArgs() {
					ma := valMap[v.ArgID(ai)]
					if ma == ssa.NoValue {
						needDefer = true
						break
					}
					argBuf = append(argBuf, ma)
				}
			}

			var nid ssa.ValueID
			if needDefer {
				nid = postFn.AddValue(bid, v.Op, v.TypeID, v.AuxInt, v.AuxSym)
				deferred = append(deferred, deferredArgs{preID: v.ID, postID: nid, addTLS: addTLS})
			} else {
				if addTLS {
					argBuf = append(argBuf, tlsVal)
				}
				nid = postFn.AddValue(bid, v.Op, v.TypeID, v.AuxInt, v.AuxSym, argBuf...)
			}
			nv := postFn.Value(nid)
			nv.Flags = v.Flags
			copyValDebug(nv, v)
			if addTLS {
				postFn.SetCallSig(nid, buildSwiftSelfCallSig(v, v.Op == lir.OpCallIndirect))
			} else if cs, ok := preFn.CallSig(v.ID); ok {
				postFn.SetCallSig(nid, cs)
			}
			valMap[v.ID] = nid
		}
	}

	// Copy terminators in exact original block order first so postFn's block
	// predecessor lists are populated before wiring OpPhi operands.
	var ctrlBuf []ssa.ValueID
	var succBuf []ssa.BlockID
	var caseBuf []int64
	for bi := range nBlocks {
		bid := ssa.BlockID(bi)
		ob := preFn.Block(bid)
		ctrlBuf = ctrlBuf[:0]
		for ci := range ob.NumControls() {
			ctrlBuf = append(ctrlBuf, valMap[ob.Control(ci)])
		}
		succBuf = succBuf[:0]
		for si := range ob.NumSuccs() {
			succBuf = append(succBuf, ob.Succ(si))
		}
		caseBuf = caseBuf[:0]
		for ci := range ob.NumSwitchCases() {
			caseBuf = append(caseBuf, ob.SwitchCase(ci))
		}
		postFn.SetBlock(bid, ob.Kind(), ctrlBuf, succBuf, caseBuf...)
		pb := postFn.Block(bid)
		if tl := ob.TermLoc(); tl.FileIdx != 0 || tl.Line != 0 || tl.Col != 0 {
			pb.SetTermLoc(tl)
		}
		if ti := ob.TermInlSite(); ti != 0 {
			pb.SetTermInlSite(ti)
		}
	}

	// Wire all deferred operands (OpPhi remapped to postFn's exact predecessor
	// order, plus any unreachable-block forward references).
	for _, d := range deferred {
		ov := preFn.Value(d.preID)
		pv := postFn.Value(d.postID)
		argBuf = argBuf[:0]
		if ov.Op == lir.OpPhi {
			ob := preFn.Block(ov.BlockID)
			pb := postFn.Block(ov.BlockID)
			usedPre := make([]bool, ob.NumPreds())
			for pi := range pb.NumPreds() {
				wantPred := pb.Pred(pi)
				matched := -1
				for oi := range ob.NumPreds() {
					if !usedPre[oi] && ob.Pred(oi) == wantPred {
						usedPre[oi] = true
						matched = oi
						break
					}
				}
				if matched >= 0 && matched < ov.NumArgs() {
					argBuf = append(argBuf, valMap[ov.ArgID(matched)])
				} else if pi < ov.NumArgs() {
					argBuf = append(argBuf, valMap[ov.ArgID(pi)])
				}
			}
		} else if pv.Op == lir.OpStore && ov.Op == lir.OpCall && ov.AuxSym == "runtime.setClosureCtx" {
			// Rewritten setClosureCtx store keeps slot arg[0] and remaps value arg[1].
			argBuf = append(argBuf, pv.ArgID(0), valMap[ov.ArgID(0)])
		} else {
			for ai := range ov.NumArgs() {
				argBuf = append(argBuf, valMap[ov.ArgID(ai)])
			}
			if d.addTLS {
				argBuf = append(argBuf, tlsVal)
			}
		}
		postFn.SetValueArgs(d.postID, argBuf...)
	}

	postFn.DebugMeta = remapSwiftSelfDebugMeta(preFn.DebugMeta, valMap)
	return reloadedGTLS
}

func remapSwiftSelfDebugMeta(src *lir.FuncDebugMeta, valMap []ssa.ValueID) *lir.FuncDebugMeta {
	if src == nil {
		return nil
	}
	dst := &lir.FuncDebugMeta{
		Name:         src.Name,
		Loc:          src.Loc,
		IsGlue:       src.IsGlue,
		RetDebugType: src.RetDebugType,
	}
	lookup := func(id ssa.ValueID) ssa.ValueID {
		if id == ssa.NoValue || int(id) >= len(valMap) {
			return ssa.NoValue
		}
		return valMap[id]
	}
	if len(src.Vars) > 0 {
		dst.Vars = make([]lir.FuncVarMeta, 0, len(src.Vars))
		for _, vm := range src.Vars {
			cp := vm
			switch vm.LocKind {
			case lir.DebugLocValue:
				cp.ValueID = lookup(vm.ValueID)
				if cp.ValueID == ssa.NoValue && cp.ArgIdx == 0 {
					continue
				}
			case lir.DebugLocAddr:
				cp.ValueID = lookup(vm.ValueID)
				if cp.ValueID == ssa.NoValue {
					continue
				}
			}
			dst.Vars = append(dst.Vars, cp)
		}
	}
	if len(src.InlSites) > 0 {
		dst.InlSites = make([]lir.DebugInlSite, len(src.InlSites))
		for i, inl := range src.InlSites {
			cp := inl
			if cp.CallVal != ssa.NoValue {
				cp.CallVal = lookup(cp.CallVal)
			}
			dst.InlSites[i] = cp
		}
	}
	return dst
}
