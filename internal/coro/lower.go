package coro

import (
	"encoding/binary"
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/ssa"
)

// coroHelpers caches shared GoIR types and runtime symbols lazily interned into
// a mutable working Package during Stage 5 stackless lowering.
type coroHelpers struct {
	pkg *goir.Package

	boolTID    goir.TypeID
	i32TID     goir.TypeID
	u32TID     goir.TypeID
	uintptrTID goir.TypeID
	uptrTID    goir.TypeID
	memTID     goir.TypeID

	tlsStructTID goir.TypeID
	tlsPtrTID    goir.TypeID
	hdrStructTID goir.TypeID
	hdrPtrTID    goir.TypeID
	resumeSigTID goir.TypeID

	symTLSPtr        goir.SymID
	symCoroFreeFrame goir.SymID

	basicCache     map[goir.TypeKind]goir.TypeID
	ptrCache       map[goir.TypeID]goir.TypeID
	retStructCache map[string]goir.TypeID
	symCache       map[string]goir.SymID
}

func newCoroHelpers(pkg *goir.Package) *coroHelpers {
	h := &coroHelpers{
		pkg:            pkg,
		memTID:         pkg.MemType(),
		basicCache:     make(map[goir.TypeKind]goir.TypeID),
		ptrCache:       make(map[goir.TypeID]goir.TypeID),
		retStructCache: make(map[string]goir.TypeID),
		symCache:       make(map[string]goir.SymID),
	}
	for id := goir.SymID(0); int(id) < pkg.NumSymbols(); id++ {
		h.symCache[pkg.Symbol(id)] = id
	}
	// Seed unnamed basic and pointer type caches in a single O(types) pass so
	// findOrAddBasic and ptrTo remain O(1) across the entire package.
	for id := goir.TypeID(0); int(id) < pkg.NumTypes(); id++ {
		t := pkg.Type(id)
		if t.Name() != "" {
			continue
		}
		switch t.Kind() {
		case goir.TypePointer:
			elemID := t.Elem().ID()
			if _, exists := h.ptrCache[elemID]; !exists {
				h.ptrCache[elemID] = id
			}
		case goir.TypeBool, goir.TypeInt8, goir.TypeInt16, goir.TypeInt32, goir.TypeInt64,
			goir.TypeInt, goir.TypeUint8, goir.TypeUint16, goir.TypeUint32, goir.TypeUint64,
			goir.TypeUint, goir.TypeUintptr, goir.TypeFloat32, goir.TypeFloat64,
			goir.TypeComplex64, goir.TypeComplex128, goir.TypeUnsafePtr, goir.TypeString:
			if _, exists := h.basicCache[t.Kind()]; !exists {
				h.basicCache[t.Kind()] = id
			}
		}
	}
	h.boolTID = h.findOrAddBasic(goir.TypeBool)
	h.i32TID = h.findOrAddBasic(goir.TypeInt32)
	h.u32TID = h.findOrAddBasic(goir.TypeUint32)
	h.uintptrTID = h.findOrAddBasic(goir.TypeUintptr)
	h.uptrTID = h.findOrAddBasic(goir.TypeUnsafePtr)

	// runtime.tlsState hot prefix (Proposal 03, section 2.2):
	//   field 0: gcFrame   @ 0
	//   field 1: suspFrame @ wordSize
	//   field 2: m         @ 2*wordSize
	//   field 3: curG      @ 3*wordSize
	h.tlsStructTID = pkg.AddStructType("runtime.tlsState", []goir.FieldDesc{
		{Name: "gcFrame", TypeID: h.uptrTID},
		{Name: "suspFrame", TypeID: h.uptrTID},
		{Name: "m", TypeID: h.uptrTID},
		{Name: "curG", TypeID: h.uptrTID},
	})
	h.tlsPtrTID = h.ptrTo(h.tlsStructTID)

	// runtime.coroFrameHeader (matches gc.CoroFrameHeader byte-for-byte):
	//   field 0: child  @ 0            (unsafe.Pointer, GC ptr)
	//   field 1: resume @ wordSize     (uintptr, non-GC)
	//   field 2: state  @ 2*wordSize   (int32, non-GC)
	//   field 3: flags  @ 2*wordSize+4 (uint32, non-GC)
	h.hdrStructTID = pkg.AddStructType("runtime.coroFrameHeader", []goir.FieldDesc{
		{Name: "child", TypeID: h.uptrTID},
		{Name: "resume", TypeID: h.uintptrTID},
		{Name: "state", TypeID: h.i32TID},
		{Name: "flags", TypeID: h.u32TID},
	})
	h.hdrPtrTID = h.ptrTo(h.hdrStructTID)

	// Uniform package-private $resume signature:
	//   func(tls, frame, retOut unsafe.Pointer) int32
	// CallConvGo == 0 (avoids importing directive, respecting internal/arch_test.go).
	h.resumeSigTID = pkg.AddFuncType(
		[]goir.TypeID{h.uptrTID, h.uptrTID, h.uptrTID},
		[]goir.TypeID{h.i32TID},
		0,
		false,
	)

	h.symTLSPtr = h.internSym(SymRuntimeTLSPtr)
	h.symCoroFreeFrame = h.internSym(SymRuntimeCoroFreeFrame)
	return h
}

func (h *coroHelpers) findOrAddBasic(kind goir.TypeKind) goir.TypeID {
	if id, ok := h.basicCache[kind]; ok {
		return id
	}
	id := h.pkg.AddBasicType(kind)
	h.basicCache[kind] = id
	return id
}

func (h *coroHelpers) internSym(sym string) goir.SymID {
	if id, ok := h.symCache[sym]; ok {
		return id
	}
	id := h.pkg.AddSymbol(sym)
	h.symCache[sym] = id
	return id
}

func (h *coroHelpers) ptrTo(elem goir.TypeID) goir.TypeID {
	if pid, ok := h.ptrCache[elem]; ok {
		return pid
	}
	pid := h.pkg.AddPointerType(elem)
	h.ptrCache[elem] = pid
	return pid
}

// multiRetStructType returns a struct type packing multiple return values
// { r0 T0; r1 T1; ... } for lexical &retSlot / *retOut handoff.
func (h *coroHelpers) multiRetStructType(types []goir.TypeID) goir.TypeID {
	var buf [64]byte
	keyLen := 4 * len(types)
	var key []byte
	if keyLen <= len(buf) {
		key = buf[:keyLen]
	} else {
		key = make([]byte, keyLen)
	}
	for i, tid := range types {
		binary.LittleEndian.PutUint32(key[4*i:], uint32(tid))
	}
	k := string(key)
	if id, ok := h.retStructCache[k]; ok {
		return id
	}
	fields := make([]goir.FieldDesc, len(types))
	for i, tid := range types {
		fields[i] = goir.FieldDesc{
			Name:   fmt.Sprintf("r%d", i),
			TypeID: tid,
		}
	}
	id := h.pkg.AddStructType("", fields)
	h.retStructCache[k] = id
	return id
}

// buildFrameStructType constructs the GoIR struct type matching plan.layout
// byte-for-byte (4-field header followed by pointer-first spill slots).
func (h *coroHelpers) buildFrameStructType(fnSym string, plan *funcPlan) (structTID, ptrTID goir.TypeID, slotTIDs []goir.TypeID) {
	fl := plan.layout
	fields := make([]goir.FieldDesc, 4+len(fl.Slots))
	fields[0] = goir.FieldDesc{Name: "child", TypeID: h.uptrTID}
	fields[1] = goir.FieldDesc{Name: "resume", TypeID: h.uintptrTID}
	fields[2] = goir.FieldDesc{Name: "state", TypeID: h.i32TID}
	fields[3] = goir.FieldDesc{Name: "flags", TypeID: h.u32TID}

	slotTIDs = make([]goir.TypeID, len(fl.Slots))
	for i := range fl.Slots {
		tid := fl.Slots[i].Type.ID()
		if plan.slotNeedsPtrCast[i] {
			tid = h.uptrTID
			fl.Slots[i].Type = h.pkg.Type(h.uptrTID)
		}
		slotTIDs[i] = tid
		fields[4+i] = goir.FieldDesc{
			Name:   fmt.Sprintf("slot%d", i),
			TypeID: tid,
		}
	}
	structTID = h.pkg.AddStructType(fnSym+"$frame", fields)
	ptrTID = h.ptrTo(structTID)
	fl.frameTypeID = structTID
	return structTID, ptrTID, slotTIDs
}

func isNillableTypeKind(k goir.TypeKind) bool {
	switch k {
	case goir.TypeUnsafePtr, goir.TypePointer, goir.TypeSlice,
		goir.TypeMap, goir.TypeChan, goir.TypeInterface, goir.TypeFunc:
		return true
	}
	return false
}

func emitTypedZero(pkg *goir.Package, fb *goir.FuncBuilder, blk ssa.BlockID, tid goir.TypeID) ssa.ValueID {
	if isNillableTypeKind(pkg.Type(tid).Kind()) {
		return fb.AddConstNil(blk, tid)
	}
	return fb.Block(blk).AddOp(goir.OpConstZero, tid, ssa.NoValue, 0, 0, 0).ID()
}

func emitStoreSlot(
	h *coroHelpers,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	framePtr ssa.ValueID,
	slotIdx int,
	slotTID goir.TypeID,
	valID ssa.ValueID,
) ssa.ValueID {
	b := fb.Block(blk)
	slotPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(slotTID), ssa.NoValue, int64(4+slotIdx), 0, 0, framePtr)
	storeVal := valID
	if !fb.Value(valID).Type().Identical(h.pkg.Type(slotTID)) {
		storeVal = b.AddOp(goir.OpConvert, slotTID, ssa.NoValue, 0, 0, slotTID, valID).ID()
	}
	_, nextMem := b.AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, slotPtr.ID(), storeVal)
	return nextMem.ID()
}

func emitZeroSlot(
	h *coroHelpers,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	framePtr ssa.ValueID,
	slotIdx int,
	slotTID goir.TypeID,
) ssa.ValueID {
	b := fb.Block(blk)
	slotPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(slotTID), ssa.NoValue, int64(4+slotIdx), 0, 0, framePtr)
	zeroVal := emitTypedZero(h.pkg, fb, blk, slotTID)
	_, nextMem := b.AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, slotPtr.ID(), zeroVal)
	return nextMem.ID()
}

func emitLoadSlot(
	h *coroHelpers,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	framePtr ssa.ValueID,
	slotIdx int,
	slotTID goir.TypeID,
	wantTID goir.TypeID,
) (ssa.ValueID, ssa.ValueID) {
	b := fb.Block(blk)
	slotPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(slotTID), ssa.NoValue, int64(4+slotIdx), 0, 0, framePtr)
	res, nextMem := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{slotTID}, slotPtr.ID())
	val := res[0].ID()
	if !h.pkg.Type(slotTID).Identical(h.pkg.Type(wantTID)) {
		val = b.AddOp(goir.OpConvert, wantTID, ssa.NoValue, 0, 0, wantTID, val).ID()
	}
	return val, nextMem.ID()
}

func lowerIntoImpl(work *goir.Package, facts *ipa.ProgramFacts, opts Options) error {
	if work == nil {
		return fmt.Errorf("coro: nil working package")
	}
	if work.IsFrozen() {
		return fmt.Errorf("coro: expected mutable working package")
	}
	switch opts.Mode {
	case ModeStackless:
		// Full converged 2-symbol lowering below.
	case ModeStackful, ModePthread:
		// Clean pass-through: zero splitting, zero cloning!
		return nil
	default:
		return fmt.Errorf("coro: unsupported mode %d", opts.Mode)
	}

	origCount := work.NumFuncs()
	var helpers *coroHelpers

	for fi := range origCount {
		fn := work.FuncAt(fi)
		if !fn.Valid() || !fn.IsDefined() {
			continue
		}
		if facts != nil && !facts.Func(fn.Sym()).MaySuspend() {
			// Proven non-suspending: skip with zero cloning!
			continue
		}

		plan, err := analyzeFunc(work, fn, facts, opts)
		if err != nil {
			return fmt.Errorf("coro: analyze %s: %w", fn.Sym(), err)
		}
		if plan == nil || len(plan.sites) == 0 {
			continue
		}

		if helpers == nil {
			helpers = newCoroHelpers(work)
		}
		_, framePtrTID, slotTIDs := helpers.buildFrameStructType(fn.Sym(), plan)

		if err := lowerInitialFunc(work, fn, plan, helpers, framePtrTID, slotTIDs); err != nil {
			return fmt.Errorf("coro: lower initial %s: %w", fn.Sym(), err)
		}
		if err := buildResumeFunc(work, fn, plan, helpers, framePtrTID, slotTIDs); err != nil {
			return fmt.Errorf("coro: build resume %s: %w", fn.Sym(), err)
		}

		if opts.Layouts != nil {
			opts.Layouts[fn.Sym()] = plan.layout
		}
		if opts.RecordLayout != nil {
			opts.RecordLayout(fn.Sym(), plan.layout)
		}
	}
	return nil
}

type predEdgeRef struct {
	origPred    ssa.BlockID
	origPredIdx int
}

type dataPhiBinding struct {
	origPhi ssa.ValueID
	newPhi  ssa.ValueID
}

// lowerInitialFunc rewrites public initial entry pkg.F(args...) -> R in place on
// a single-owner clone bound to work:
//   - Preserves exact original Go signature (zero hidden (tls, frame) params).
//   - Zero entry dispatch switch and zero entry TLS load unless a suspend site is reached.
//   - 100% reducible hot loops (cold suspend blocks only return, never re-enter CFG).
//   - Promotes unsafe cross-suspend OpAlloc -> OpHeapAlloc before address-taking.
//   - At each suspend site k: checks tls.suspFrame != nil; on the cold suspend edge
//     keeps tls.suspFrame (%child) rooted across OpCoroAllocFrame, stores header +
//     per-site direct live spills + DeadPtrSlot zeroes, publishes tls.suspFrame = frame
//     strictly AFTER frame.Child = %child, emits OpCoroSuspend, and returns undef R.
func lowerInitialFunc(
	work *goir.Package,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	framePtrTID goir.TypeID,
	slotTIDs []goir.TypeID,
) error {
	rpo := plan.dt.RPO()
	nOrigBlocks := fn.NumBlocks()

	// Precompute reachable incoming edges for every reachable original block.
	reachPreds := make([][]predEdgeRef, nOrigBlocks)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pi := range b.NumPreds() {
			pe := b.PredEdge(pi)
			if plan.reachable[pe.Block()] {
				reachPreds[bid] = append(reachPreds[bid], predEdgeRef{
					origPred:    pe.Block(),
					origPredIdx: pi,
				})
			}
		}
	}

	fb := fn.CloneInto(work)
	fb.ResetCFG()

	// Allocate entry segment BlockID for each reachable original block (b0 -> 0).
	entrySeg := make([]ssa.BlockID, nOrigBlocks)
	for i := range entrySeg {
		entrySeg[i] = ssa.NoBlock
	}
	for _, bid := range rpo {
		entrySeg[bid] = fb.AddBlock()
	}

	symResume := h.internSym(plan.layout.resumeSym)
	valMap := make([]ssa.ValueID, fn.NumValues())
	visited := make([]bool, nOrigBlocks)
	exitMem := make([]ssa.ValueID, nOrigBlocks)
	tlsAtExit := make([]ssa.ValueID, nOrigBlocks)
	suspSlotAtExit := make([]ssa.ValueID, nOrigBlocks)

	memPhiOf := make([]ssa.ValueID, nOrigBlocks)
	dataPhisOf := make([][]dataPhiBinding, nOrigBlocks)
	wiredPreds := make([][]predEdgeRef, nOrigBlocks)

	siteByEndPos := func(bid ssa.BlockID) map[int]int {
		idxs := plan.sitesByBlock[bid]
		if len(idxs) == 0 {
			return nil
		}
		m := make(map[int]int, len(idxs))
		for _, si := range idxs {
			m[plan.sites[si].splitEndPos] = si
		}
		return m
	}

	for _, origB := range rpo {
		ob := fn.Block(origB)
		curBlk := entrySeg[origB]
		var curMem ssa.ValueID

		if origB == 0 {
			curMem = fb.InitMem()
			for pos := range ob.NumValues() {
				vid := ob.ValueID(pos)
				v := fn.Value(vid)
				switch v.Op() {
				case goir.OpInitMem:
					valMap[vid] = curMem
				case goir.OpParam:
					valMap[vid] = fb.Param(int(v.AuxInt()))
				}
			}
		} else if len(reachPreds[origB]) == 1 {
			p := reachPreds[origB][0]
			curMem = exitMem[p.origPred]
			for pos := range ob.NumValues() {
				vid := ob.ValueID(pos)
				v := fn.Value(vid)
				if v.Op() != goir.OpPhi {
					break
				}
				if v.IsMemory() {
					valMap[vid] = curMem
				} else {
					valMap[vid] = valMap[v.ArgID(p.origPredIdx)]
				}
			}
		} else {
			// Multi-pred block: create memory Phi and all original data Phis using
			// already-wired forward predecessors (back-edges fill via WithEdgePhis).
			wp := wiredPreds[origB]
			memArgs := make([]ssa.ValueID, len(wp))
			for i, ref := range wp {
				memArgs[i] = exitMem[ref.origPred]
			}
			mPhi := fb.AddPhi(curBlk, h.memTID, memArgs...)
			memPhiOf[origB] = mPhi
			curMem = mPhi

			for pos := range ob.NumValues() {
				vid := ob.ValueID(pos)
				v := fn.Value(vid)
				if v.Op() != goir.OpPhi {
					break
				}
				if v.IsMemory() {
					valMap[vid] = mPhi
					continue
				}
				args := make([]ssa.ValueID, len(wp))
				for i, ref := range wp {
					args[i] = valMap[v.ArgID(ref.origPredIdx)]
				}
				newPhi := fb.AddPhi(curBlk, v.TypeID(), args...)
				valMap[vid] = newPhi
				dataPhisOf[origB] = append(dataPhisOf[origB], dataPhiBinding{
					origPhi: vid,
					newPhi:  newPhi,
				})
			}
		}

		// Reuse dominating %tls / &tls.suspFrame in O(1): because blocks are
		// visited in RPO, idom(origB) already propagated its own or inherited
		// dominating %tls into tlsAtExit[idom(origB)].
		var curTLS, curSuspSlot ssa.ValueID
		if origB != 0 {
			if dom := plan.dt.IDom(origB); dom != ssa.NoBlock && dom != origB {
				curTLS = tlsAtExit[dom]
				curSuspSlot = suspSlotAtExit[dom]
			}
		}

		endMap := siteByEndPos(origB)

		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() == goir.OpInitMem || v.Op() == goir.OpParam || v.Op() == goir.OpPhi {
				continue
			}

			newID, nextMem, err := cloneInstruction(work, fb, curBlk, v, curMem, plan.promotedAllocs[vid], func(old ssa.ValueID) (ssa.ValueID, error) {
				if int(old) >= len(valMap) || valMap[old] == ssa.NoValue {
					return ssa.NoValue, fmt.Errorf("coro: %s missing SSA binding for %s", fn.Sym(), old)
				}
				return valMap[old], nil
			})
			if err != nil {
				return err
			}
			valMap[vid] = newID
			curMem = nextMem

			if endMap != nil {
				if si, ok := endMap[pos]; ok {
					// Emit lazy TLS base lookup at the first reached suspend site along
					// this dominating path (reused at subsequent dominated sites).
					if curTLS == ssa.NoValue {
						tlsRes, mTLS := fb.Block(curBlk).AddCall(curMem, h.symTLSPtr, []goir.TypeID{h.uptrTID})
						curMem = mTLS.ID()
						curTLS = fb.Block(curBlk).AddOp(goir.OpConvert, h.tlsPtrTID, ssa.NoValue, 0, 0, h.tlsPtrTID, tlsRes[0].ID()).ID()
						curSuspSlot = fb.Block(curBlk).AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 1, 0, 0, curTLS).ID()
					}

					// Check tls.suspFrame != nil on the cold branch.
					childRes, mLoad := fb.Block(curBlk).AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{h.uptrTID}, curSuspSlot)
					curMem = mLoad.ID()
					childVal := childRes[0].ID()
					nilUptr := fb.AddConstNil(curBlk, h.uptrTID)
					isSusp := fb.Block(curBlk).AddOp(goir.OpCmpNE, h.boolTID, ssa.NoValue, 0, 0, 0, childVal, nilUptr).ID()

					bSusp := fb.AddBlock()
					bCont := fb.AddBlock()
					fb.SetBlock(curBlk, goir.If(isSusp, bSusp, bCont))

					if err := emitInitialColdSuspend(fb, bSusp, curMem, curSuspSlot, childVal, si, fn, plan, h, framePtrTID, slotTIDs, symResume, valMap); err != nil {
						return err
					}

					curBlk = bCont
				}
			}
		}

		visited[origB] = true
		exitMem[origB] = curMem
		tlsAtExit[origB] = curTLS
		suspSlotAtExit[origB] = curSuspSlot

		// Translate original terminator onto curBlk, attaching WithEdgePhis for any
		// already-visited successor blocks (loop back-edges / irreducible cross-edges).
		spec, err := translateTerminator(ob, entrySeg, func(old ssa.ValueID) (ssa.ValueID, error) {
			if int(old) >= len(valMap) || valMap[old] == ssa.NoValue {
				return ssa.NoValue, fmt.Errorf("coro: %s missing SSA binding for terminator control %s", fn.Sym(), old)
			}
			return valMap[old], nil
		})
		if err != nil {
			return err
		}
		for edgeIdx := range ob.NumSuccs() {
			se := ob.SuccEdge(edgeIdx)
			tgt := se.Block()
			origPredIdx := se.Index()
			if visited[tgt] {
				var incomings []goir.PhiIncoming
				if memPhiOf[tgt] != ssa.NoValue {
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   memPhiOf[tgt],
						Value: curMem,
					})
				}
				for _, bp := range dataPhisOf[tgt] {
					origPhiVal := fn.Value(bp.origPhi)
					incomings = append(incomings, goir.PhiIncoming{
						Phi:   bp.newPhi,
						Value: valMap[origPhiVal.ArgID(origPredIdx)],
					})
				}
				if len(incomings) > 0 {
					spec = spec.WithEdgePhis(edgeIdx, incomings...)
				}
			} else {
				wiredPreds[tgt] = append(wiredPreds[tgt], predEdgeRef{
					origPred:    origB,
					origPredIdx: origPredIdx,
				})
			}
		}
		fb.SetBlock(curBlk, spec)
	}

	work.ReplaceFunc(fb)
	return nil
}

// emitSpillAndZeroDead directly spills every value live across site and zeroes
// every dead pointer slot in site.DeadPtrSlot (shared by pkg.F and pkg.F$resume
// so spill/zero policies remain identical).
func emitSpillAndZeroDead(
	h *coroHelpers,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	framePtr ssa.ValueID,
	site *SuspendSite,
	plan *funcPlan,
	slotTIDs []goir.TypeID,
	mapVal func(ssa.ValueID) (ssa.ValueID, error),
) (ssa.ValueID, error) {
	m := curMem
	for _, origV := range site.LiveAcross {
		slotIdx := plan.valToSlot[origV]
		v, err := mapVal(origV)
		if err != nil {
			return ssa.NoValue, err
		}
		m = emitStoreSlot(h, fb, blk, m, framePtr, slotIdx, slotTIDs[slotIdx], v)
	}
	for _, deadIdx := range site.DeadPtrSlot {
		m = emitZeroSlot(h, fb, blk, m, framePtr, int(deadIdx), slotTIDs[deadIdx])
	}
	return m, nil
}

// emitInitialColdSuspend builds the cold suspend block in pkg.F for site si:
//  1. Keeps tls.suspFrame (%child) untouched & GC-rooted across OpCoroAllocFrame.
//  2. Stores frame.Child = %child, frame.Resume = @pkg.F$resume, frame.State = StateID, frame.Flags.
//  3. Directly spills ONLY values in site.LiveAcross.
//  4. Zeroes all site.DeadPtrSlot pointer slots.
//  5. Atomically publishes tls.suspFrame = frame (strictly AFTER frame.Child = %child!).
//  6. Emits OpCoroSuspend and returns OpUndef for each original Go return result.
func emitInitialColdSuspend(
	fb *goir.FuncBuilder,
	bSusp ssa.BlockID,
	curMem ssa.ValueID,
	suspSlot ssa.ValueID,
	childVal ssa.ValueID,
	si int,
	fn goir.Func,
	plan *funcPlan,
	h *coroHelpers,
	framePtrTID goir.TypeID,
	slotTIDs []goir.TypeID,
	symResume goir.SymID,
	valMap []ssa.ValueID,
) error {
	fl := plan.layout
	site := &fl.Sites[si]
	b := fb.Block(bSusp)

	// 1. Lazy frame allocation with tls.suspFrame == %child still rooted!
	allocRes, mAlloc := b.AddMemOp(goir.OpCoroAllocFrame, curMem, fl.Size, 0, 0, []goir.TypeID{framePtrTID})
	m := mAlloc.ID()
	framePtr := allocRes[0].ID()

	// 2. Initialize CoroFrameHeader: Child @0, Resume @ws, State @2*ws, Flags @2*ws+4.
	childField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uptrTID), ssa.NoValue, 0, 0, 0, framePtr)
	_, mChild := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, childField.ID(), childVal)
	m = mChild.ID()

	resumeFnAddr := b.AddOp(goir.OpFuncAddr, h.resumeSigTID, ssa.NoValue, 0, symResume, 0)
	resumePC := b.AddOp(goir.OpConvert, h.uintptrTID, ssa.NoValue, 0, 0, h.uintptrTID, resumeFnAddr.ID())
	resumeField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.uintptrTID), ssa.NoValue, 1, 0, 0, framePtr)
	_, mResume := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, resumeField.ID(), resumePC.ID())
	m = mResume.ID()

	stateConst := fb.AddConstInt(bSusp, h.i32TID, int64(site.StateID))
	stateField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.i32TID), ssa.NoValue, 2, 0, 0, framePtr)
	_, mState := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, stateField.ID(), stateConst)
	m = mState.ID()

	var flagsVal int64
	if fl.UsesCFrame() {
		flagsVal = int64(FrameHeaderFlagCFrame)
	}
	flagsConst := fb.AddConstInt(bSusp, h.u32TID, flagsVal)
	flagsField := b.AddOp(goir.OpFieldAddr, h.ptrTo(h.u32TID), ssa.NoValue, 3, 0, 0, framePtr)
	_, mFlags := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, flagsField.ID(), flagsConst)
	m = mFlags.ID()

	// 3 & 4. Per-site direct spills of live values + dead pointer slot zeroing.
	var err error
	m, err = emitSpillAndZeroDead(h, fb, bSusp, m, framePtr, site, plan, slotTIDs, func(origV ssa.ValueID) (ssa.ValueID, error) {
		if int(origV) >= len(valMap) || valMap[origV] == ssa.NoValue {
			return ssa.NoValue, fmt.Errorf("coro: %s missing SSA binding for live spill %s", fn.Sym(), origV)
		}
		return valMap[origV], nil
	})
	if err != nil {
		return err
	}

	// 5. Atomically publish tls.suspFrame = frame (zero unrooted GC window!).
	frameRaw := b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, framePtr).ID()
	_, mPub := b.AddMemOp(goir.OpStore, m, 0, 0, 0, nil, suspSlot, frameRaw)
	m = mPub.ID()

	// 6. Stage 5 suspend handoff marker + immediate undef return.
	_, _ = b.AddMemOp(goir.OpCoroSuspend, m, int64(site.StateID), 0, 0, nil, frameRaw)

	sig := fn.Sig()
	nRes := sig.NumResults()
	var rets []ssa.ValueID
	if nRes > 0 {
		rets = make([]ssa.ValueID, nRes)
		for ri := range nRes {
			rets[ri] = fb.AddUndef(bSusp, sig.ResultID(ri))
		}
	}
	fb.SetBlock(bSusp, goir.Ret(rets...))
	return nil
}

// cloneInstruction copies one non-Phi/non-Param/non-InitMem GoIR instruction
// into blk of fb, promoting unsafe OpAlloc -> OpHeapAlloc when promoteAlloc is
// true, and returns (newValID, updatedCurMem, err).
func cloneInstruction(
	pkg *goir.Package,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	v goir.Value,
	curMem ssa.ValueID,
	promoteAlloc bool,
	mapArg func(ssa.ValueID) (ssa.ValueID, error),
) (ssa.ValueID, ssa.ValueID, error) {
	op := v.Op()
	flags := v.Flags()
	if promoteAlloc && op == goir.OpAlloc {
		op = goir.OpHeapAlloc
		flags &^= goir.FlagDStack
		if v.AuxType() != 0 && !pkg.Type(v.AuxType()).HasPointers() {
			flags |= goir.FlagNoScan
		}
	}

	nArgs := v.NumArgs()
	var args []ssa.ValueID
	if nArgs > 0 {
		if mapArg == nil {
			return ssa.NoValue, ssa.NoValue, fmt.Errorf("coro: nil arg mapper while cloning %s (%s with %d args)", v.ID(), op, nArgs)
		}
		args = make([]ssa.ValueID, nArgs)
		for i := range nArgs {
			mapped, err := mapArg(v.ArgID(i))
			if err != nil {
				return ssa.NoValue, ssa.NoValue, err
			}
			args[i] = mapped
		}
	}

	memIn := ssa.NoValue
	if v.MemoryArg() != ssa.NoValue {
		memIn = curMem
	}

	newV := fb.Block(blk).AddOp(op, v.TypeID(), memIn, v.AuxInt(), v.AuxSym(), v.AuxType(), args...)
	if flags != 0 {
		newV.SetFlags(flags)
	}

	nextMem := curMem
	if v.IsMemory() {
		nextMem = newV.ID()
	}
	return newV.ID(), nextMem, nil
}

func translateTerminator(
	ob goir.Block,
	targetOf []ssa.BlockID,
	mapVal func(ssa.ValueID) (ssa.ValueID, error),
) (goir.BlockSpec, error) {
	switch ob.Kind() {
	case goir.BlockPlain:
		return goir.Plain(targetOf[ob.Succ(0)]), nil
	case goir.BlockIf:
		cond, err := mapVal(ob.Control(0))
		if err != nil {
			return goir.BlockSpec{}, err
		}
		return goir.If(cond, targetOf[ob.Succ(0)], targetOf[ob.Succ(1)]), nil
	case goir.BlockSwitch:
		tag, err := mapVal(ob.Control(0))
		if err != nil {
			return goir.BlockSpec{}, err
		}
		cases := make([]goir.SwitchCase, ob.NumSwitchCases())
		for i := range cases {
			cases[i] = goir.SwitchCase{
				Value:  ob.SwitchCase(i),
				Target: targetOf[ob.Succ(1+i)],
			}
		}
		return goir.Switch(tag, targetOf[ob.Succ(0)], cases...), nil
	case goir.BlockRet:
		rets := make([]ssa.ValueID, ob.NumControls())
		for i := range rets {
			v, err := mapVal(ob.Control(i))
			if err != nil {
				return goir.BlockSpec{}, err
			}
			rets[i] = v
		}
		return goir.Ret(rets...), nil
	case goir.BlockExit:
		payload, err := mapVal(ob.Control(0))
		if err != nil {
			return goir.BlockSpec{}, err
		}
		return goir.Exit(payload), nil
	case goir.BlockUnreachable:
		return goir.Unreachable(), nil
	default:
		return goir.BlockSpec{}, fmt.Errorf("coro: unsupported block kind %s in %s", ob.Kind(), ob)
	}
}
