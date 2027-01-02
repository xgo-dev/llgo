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
			"rtDarwinIllSigHandler",
			"rtLinuxFaultSigHandler",
			"rtLinuxIllSigHandler",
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
	switch sym {
	case "runtime.rtSigHandler",
		"runtime.rtDarwinIllSigHandler",
		"runtime.rtLinuxIllSigHandler":
		return true
	}
	return false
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
	funcReceivesTLS := make(map[string]bool, len(cgu.Funcs))
	for _, fn := range cgu.Funcs {
		if fn == nil {
			continue
		}
		bySym[fn.Spec.Sym] = fn
		if fn.Spec.Sig.CallConv == lir.CCGo && !isSwiftSelfReloadEntrySym(fn.Spec.Sym) && !omitTLS[fn.Spec.Sym] {
			funcReceivesTLS[fn.Spec.Sym] = true
		}
	}

	calleeUsesSwiftSelf := func(fn *lir.Func, v *lir.Value) bool {
		sym := v.AuxSym
		if sym == "" || isSwiftSelfReloadEntrySym(sym) {
			return false
		}
		if _, known := bySym[sym]; known {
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

	// Precompute real-TLS reload needs for non-swiftself entry functions.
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

	// Rewrite function bodies in place while bySym[*].Spec.Sig still reflects
	// original signatures (zero function cloning, zero DomTree construction,
	// zero whole-package signature map cloning), then append tlsParamSpec.
	needGTLSDecl := false
	var argBuf []ssa.ValueID
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		if !funcNeedsSwiftSelfBodyRewrite(fn, calleeUsesSwiftSelf, indirectUsesSwiftSelf) {
			continue
		}
		receivesTLS := funcReceivesTLS[fn.Spec.Sym]
		reloaded := rewriteFuncWithSwiftSelfTLSInPlace(
			cgu, fn, receivesTLS, entryNeedsRealTLS[fn.Spec.Sym], tlsParamSpec, tlsLayout,
			voidT, ptrT, bySym, calleeUsesSwiftSelf, indirectUsesSwiftSelf, &argBuf,
		)
		if reloaded {
			needGTLSDecl = true
		}
	}
	for _, fn := range cgu.Funcs {
		if fn != nil && funcReceivesTLS[fn.Spec.Sym] {
			fn.Spec.Sig.Params = append(fn.Spec.Sig.Params, tlsParamSpec)
		}
	}
	bySym = nil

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
	var v lir.Value
	for bi := range fn.NumBlocks() {
		bid := ssa.BlockID(bi)
		for vi := range fn.BlockNumValues(bid) {
			vid := fn.BlockValueID(bid, vi)
			op := fn.ValOp(vid)
			if op != lir.OpSymAddr && op != lir.OpCall && op != lir.OpCallIndirect {
				continue
			}
			fn.FillValue(vid, &v)
			switch op {
			case lir.OpSymAddr:
				if v.AuxSym == "runtime.gTLS" {
					return true
				}
			case lir.OpCall:
				if isInlineTLSHookCall(&v) || calleeUsesSwiftSelf(fn, &v) {
					return true
				}
			case lir.OpCallIndirect:
				if indirectUsesSwiftSelf(fn, &v) {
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
			bid := ssa.BlockID(bi)
			for vi := range fn.BlockNumValues(bid) {
				vid := fn.BlockValueID(bid, vi)
				if fn.ValOp(vid) == lir.OpCall {
					if sym := fn.ValAuxSym(vid); sym != "" {
						refs[sym] = true
					}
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
	var v lir.Value
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for bi := range cur.NumBlocks() {
			bid := ssa.BlockID(bi)
			for vi := range cur.BlockNumValues(bid) {
				vid := cur.BlockValueID(bid, vi)
				op := cur.ValOp(vid)
				if op != lir.OpSymAddr && op != lir.OpCall && op != lir.OpCallIndirect {
					continue
				}
				cur.FillValue(vid, &v)
				switch op {
				case lir.OpSymAddr:
					if v.AuxSym == "runtime.gTLS" {
						return true
					}
				case lir.OpCall:
					if isInlineTLSHookCall(&v) {
						return true
					}
					if calleeUsesSwiftSelf(cur, &v) {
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
					if indirectUsesSwiftSelf(cur, &v) {
						return true
					}
				}
			}
		}
	}
	return false
}

func rewriteFuncWithSwiftSelfTLSInPlace(
	cgu *lir.CGU,
	fn *lir.Func,
	receivesTLS bool,
	needsRealTLSReload bool,
	tlsParamSpec lir.ParamSpec,
	tlsLayout gc.TLSLayout,
	voidT, ptrT lir.TypeID,
	bySym map[string]*lir.Func,
	calleeUsesSwiftSelf func(*lir.Func, *lir.Value) bool,
	indirectUsesSwiftSelf func(*lir.Func, *lir.Value) bool,
	argBuf *[]ssa.ValueID,
) (reloadedGTLS bool) {
	nBlocks := fn.NumBlocks()
	var invoked map[ssa.ValueID]bool
	for bi := range nBlocks {
		b := fn.BlockAt(bi)
		if b.Kind() == lir.BlockInvoke && b.NumControls() > 0 {
			if invoked == nil {
				invoked = make(map[ssa.ValueID]bool, 4)
			}
			invoked[b.Control(0)] = true
		}
	}

	b0 := ssa.BlockID(0)
	b0View := fn.Block(b0)
	insertPos := 0
	for insertPos < b0View.NumValues() && fn.ValOp(b0View.ValueID(insertPos)) == lir.OpParam {
		insertPos++
	}

	var tlsVal ssa.ValueID
	skipStart := insertPos
	skipEnd := insertPos
	if receivesTLS {
		tlsIdx := int64(len(fn.Spec.Sig.Params))
		tlsVal = fn.InsertValueAt(b0, insertPos, lir.OpParam, ptrT, tlsIdx, "tls")
		skipEnd = insertPos + 1
	} else if !needsRealTLSReload {
		i8T := findOrAddScalarType(cgu, lir.PhysI8, 1, 1)
		wordT := findOrAddScalarType(cgu, lir.PhysI32, 4, 4)
		if cgu.AddrSize == 8 {
			wordT = findOrAddScalarType(cgu, lir.PhysI64, 8, 8)
		}
		tlsVal = fn.InsertValueAt(b0, insertPos, lir.OpStackAlloc, ptrT, tlsLayout.Size, "local_dummy_tls")
		fn.AddValueFlags(tlsVal, lir.EncodeAlignFlag(tlsLayout.Align))
		zeroB := fn.InsertValueAt(b0, insertPos+1, lir.OpConstInt, i8T, 0, "")
		szVal := fn.InsertValueAt(b0, insertPos+2, lir.OpConstInt, wordT, tlsLayout.Size, "")
		fn.InsertValueAt(b0, insertPos+3, lir.OpMemset, voidT, tlsLayout.Align, "", tlsVal, zeroB, szVal)
		skipEnd = insertPos + 4
	} else {
		tlsVal = fn.InsertValueAt(b0, insertPos, lir.OpSymAddr, ptrT, 0, "runtime.gTLS")
		reloadedGTLS = true
		skipEnd = insertPos + 1
	}

	buildSwiftSelfCallSig := func(v *lir.Value, isIndirect bool) lir.FuncSig {
		argStart := 0
		if isIndirect {
			argStart = 1
		}
		nOrigArgs := v.NumArgs() - argStart
		if cs, ok := fn.CallSig(v.ID); ok && len(cs.Params) == nOrigArgs {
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
			callee := bySym[v.AuxSym]
			if callee != nil && len(callee.Spec.Sig.Params) == nOrigArgs {
				copy(newCS.Params, callee.Spec.Sig.Params)
			} else {
				for i := range nOrigArgs {
					newCS.Params[i] = lir.ParamSpec{TypeID: v.Arg(argStart + i).TypeID}
				}
			}
			if callee != nil && len(callee.Spec.Sig.Results) > 0 {
				newCS.Results = slices.Clone(callee.Spec.Sig.Results)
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

	var repl map[ssa.ValueID]ssa.ValueID
	markReplaced := func(oldID ssa.ValueID) {
		if repl == nil {
			repl = make(map[ssa.ValueID]ssa.ValueID, 4)
		}
		repl[oldID] = tlsVal
	}

	var vVal lir.Value
	for bi := range nBlocks {
		bid := ssa.BlockID(bi)
		b := fn.Block(bid)
		for vi := 0; vi < b.NumValues(); vi++ {
			if bid == b0 && vi >= skipStart && vi < skipEnd {
				continue
			}
			vid := b.ValueID(vi)
			op := fn.ValOp(vid)
			if op != lir.OpSymAddr && op != lir.OpCall && op != lir.OpCallIndirect {
				continue
			}
			fn.FillValue(vid, &vVal)
			v := &vVal

			if v.Op == lir.OpSymAddr && v.AuxSym == "runtime.gTLS" {
				if v.AuxInt == 0 {
					if v.TypeID == ptrT {
						markReplaced(vid)
					} else {
						fn.MutateValue(vid, lir.OpBitCast, v.TypeID, 0, "", tlsVal)
					}
				} else {
					fn.MutateValue(vid, lir.OpFieldPtr, v.TypeID, v.AuxInt, "", tlsVal)
				}
				continue
			}

			if v.Op == lir.OpCall && !invoked[vid] && isInlineTLSHookCall(v) {
				switch v.AuxSym {
				case "runtime.tlsPtr":
					if v.TypeID == ptrT {
						markReplaced(vid)
					} else {
						fn.MutateValue(vid, lir.OpBitCast, v.TypeID, 0, "", tlsVal)
					}
				case "runtime.getClosureCtx":
					retT := v.TypeID
					slot := fn.InsertValueAt(bid, vi, lir.OpFieldPtr, ptrT, tlsLayout.ClosureCtxOffset, "tls.closureCtx", tlsVal)
					vi++
					fn.MutateValue(vid, lir.OpLoad, retT, cgu.AddrSize, "", slot)
				case "runtime.setClosureCtx":
					valArg := v.ArgID(0)
					slot := fn.InsertValueAt(bid, vi, lir.OpFieldPtr, ptrT, tlsLayout.ClosureCtxOffset, "tls.closureCtx", tlsVal)
					vi++
					fn.MutateValue(vid, lir.OpStore, voidT, cgu.AddrSize, "", slot, valArg)
				}
				continue
			}

			addTLS := false
			if v.Op == lir.OpCall && calleeUsesSwiftSelf(fn, v) {
				addTLS = true
			} else if v.Op == lir.OpCallIndirect && indirectUsesSwiftSelf(fn, v) {
				addTLS = true
			}
			if !addTLS {
				continue
			}
			newCS := buildSwiftSelfCallSig(v, v.Op == lir.OpCallIndirect)
			buf := (*argBuf)[:0]
			for ai := range v.NumArgs() {
				buf = append(buf, v.ArgID(ai))
			}
			buf = append(buf, tlsVal)
			*argBuf = buf
			fn.SetValueArgs(vid, buf...)
			fn.SetCallSig(vid, newCS)
		}
	}

	if len(repl) > 0 {
		fn.EliminateValues(repl)
	}
	fn.NormalizePredOrder()
	return reloadedGTLS
}
