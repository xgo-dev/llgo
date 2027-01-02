package coro

import (
	"encoding/binary"
	"fmt"

	"github.com/xgo-dev/llgo/internal/goir"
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
	symFreeCoroChain goir.SymID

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
	h.symFreeCoroChain = h.internSym(SymRuntimeFreeCoroChain)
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
	id := h.pkg.InternSymbol(sym)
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
func (h *coroHelpers) buildFrameStructType(fn goir.Func, plan *funcPlan) (structTID, ptrTID goir.TypeID, slotTIDs []goir.TypeID) {
	fnSym := fn.Sym()
	fl := plan.layout
	fields := make([]goir.FieldDesc, 4+len(fl.Slots))
	fields[0] = goir.FieldDesc{Name: "child", TypeID: h.uptrTID}
	fields[1] = goir.FieldDesc{Name: "resume", TypeID: h.uintptrTID}
	fields[2] = goir.FieldDesc{Name: "state", TypeID: h.i32TID}
	fields[3] = goir.FieldDesc{Name: "flags", TypeID: h.u32TID}

	slotNames := make([]string, len(fl.Slots))
	for vi := range fn.NumVars() {
		vd := fn.Var(vi)
		if vd.Name == "" || vd.ValueID == ssa.NoValue {
			continue
		}
		if si, ok := plan.valToSlot[vd.ValueID]; ok && si >= 0 && si < len(slotNames) {
			switch slotNames[si] {
			case "":
				slotNames[si] = vd.Name
			case vd.Name:
			default:
				slotNames[si] = "$"
			}
		}
	}

	slotTIDs = make([]goir.TypeID, len(fl.Slots))
	for i := range fl.Slots {
		tid := fl.Slots[i].Type.ID()
		if plan.slotCast[i] == slotCastHeapBox {
			tid = h.uptrTID
			fl.Slots[i].Type = h.pkg.Type(tid)
		} else if plan.slotCast[i] == slotCastValueConvert {
			if fl.Slots[i].hasPtr {
				tid = h.uptrTID
			} else {
				switch fl.Slots[i].Size {
				case 8:
					tid = h.findOrAddBasic(goir.TypeUint64)
				case 4:
					tid = h.findOrAddBasic(goir.TypeUint32)
				case 2:
					tid = h.findOrAddBasic(goir.TypeUint16)
				case 1:
					tid = h.findOrAddBasic(goir.TypeUint8)
				}
			}
			fl.Slots[i].Type = h.pkg.Type(tid)
		}
		slotTIDs[i] = tid
		name := slotNames[i]
		if name == "" || name == "$" {
			name = fmt.Sprintf("slot%d", i)
		}
		fields[4+i] = goir.FieldDesc{
			Name:   name,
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

func emitHeapBoxValue(
	h *coroHelpers,
	fb *goir.FuncBuilder,
	blk ssa.BlockID,
	curMem ssa.ValueID,
	slotTID goir.TypeID,
	valID ssa.ValueID,
) (ssa.ValueID, ssa.ValueID) {
	b := fb.Block(blk)
	valT := fb.Value(valID).Type()
	valTID := valT.ID()
	valPtrTID := h.ptrTo(valTID)
	boxRes, mBox := b.AddMemOp(goir.OpHeapAlloc, curMem, 0, 0, valTID, []goir.TypeID{valPtrTID})
	if !valT.HasPointers() {
		boxRes[0].Arg(0).AddFlags(goir.FlagNoScan)
	}
	boxPtr := boxRes[0].ID()
	_, mVal := b.AddMemOp(goir.OpStore, mBox.ID(), 0, 0, 0, nil, boxPtr, valID)
	rawBox := b.AddOp(goir.OpConvert, slotTID, ssa.NoValue, 0, 0, slotTID, boxPtr).ID()
	return rawBox, mVal.ID()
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
	cast slotCastMode,
) ssa.ValueID {
	b := fb.Block(blk)
	slotPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(slotTID), ssa.NoValue, int64(4+slotIdx), 0, 0, framePtr).ID()
	if cast == slotCastHeapBox {
		rawBox, mVal := emitHeapBoxValue(h, fb, blk, curMem, slotTID, valID)
		_, nextMem := b.AddMemOp(goir.OpStore, mVal, 0, 0, 0, nil, slotPtr, rawBox)
		return nextMem.ID()
	}
	valT := fb.Value(valID).Type()
	storeVal := valID
	if !valT.Identical(h.pkg.Type(slotTID)) {
		if cast == slotCastAddrPtr {
			rawPtr := b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, slotPtr).ID()
			dstPtrTID := h.ptrTo(valT.ID())
			slotPtr = b.AddOp(goir.OpConvert, dstPtrTID, ssa.NoValue, 0, 0, dstPtrTID, rawPtr).ID()
		} else {
			storeVal = b.AddOp(goir.OpConvert, slotTID, ssa.NoValue, 0, 0, slotTID, valID).ID()
		}
	}
	_, nextMem := b.AddMemOp(goir.OpStore, curMem, 0, 0, 0, nil, slotPtr, storeVal)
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
	cast slotCastMode,
) (ssa.ValueID, ssa.ValueID) {
	b := fb.Block(blk)
	slotPtr := b.AddOp(goir.OpFieldAddr, h.ptrTo(slotTID), ssa.NoValue, int64(4+slotIdx), 0, 0, framePtr).ID()
	if cast == slotCastHeapBox {
		rawRes, mRaw := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{slotTID}, slotPtr)
		wantPtrTID := h.ptrTo(wantTID)
		typedPtr := b.AddOp(goir.OpConvert, wantPtrTID, ssa.NoValue, 0, 0, wantPtrTID, rawRes[0].ID()).ID()
		res, nextMem := b.AddMemOp(goir.OpLoad, mRaw.ID(), 0, 0, 0, []goir.TypeID{wantTID}, typedPtr)
		return res[0].ID(), nextMem.ID()
	}
	if !h.pkg.Type(slotTID).Identical(h.pkg.Type(wantTID)) && cast == slotCastAddrPtr {
		rawPtr := b.AddOp(goir.OpConvert, h.uptrTID, ssa.NoValue, 0, 0, h.uptrTID, slotPtr).ID()
		wantPtrTID := h.ptrTo(wantTID)
		slotPtr = b.AddOp(goir.OpConvert, wantPtrTID, ssa.NoValue, 0, 0, wantPtrTID, rawPtr).ID()
		res, nextMem := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{wantTID}, slotPtr)
		return res[0].ID(), nextMem.ID()
	}
	res, nextMem := b.AddMemOp(goir.OpLoad, curMem, 0, 0, 0, []goir.TypeID{slotTID}, slotPtr)
	val := res[0].ID()
	if !h.pkg.Type(slotTID).Identical(h.pkg.Type(wantTID)) {
		val = b.AddOp(goir.OpConvert, wantTID, ssa.NoValue, 0, 0, wantTID, val).ID()
	}
	return val, nextMem.ID()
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
	skipSpill func(ssa.ValueID) bool,
	skipZero func(int32) bool,
	mapVal func(ssa.ValueID) (ssa.ValueID, error),
) (ssa.ValueID, error) {
	m := curMem
	for _, origV := range site.LiveAcross {
		if skipSpill != nil && skipSpill(origV) {
			continue
		}
		slotIdx := plan.valToSlot[origV]
		v, err := mapVal(origV)
		if err != nil {
			return ssa.NoValue, err
		}
		m = emitStoreSlot(h, fb, blk, m, framePtr, slotIdx, slotTIDs[slotIdx], v, plan.slotCast[slotIdx])
	}
	for _, deadIdx := range site.DeadPtrSlot {
		if skipZero != nil && skipZero(deadIdx) {
			continue
		}
		m = emitZeroSlot(h, fb, blk, m, framePtr, int(deadIdx), slotTIDs[deadIdx])
	}
	return m, nil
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
	if loc := v.Loc(); loc.FileIdx != 0 || loc.Line != 0 || loc.Col != 0 {
		newV.SetLoc(loc)
	}
	if site := v.InlSite(); site != 0 {
		newV.SetInlSite(site)
	}
	if sc := v.Scope(); sc != 0 {
		newV.SetScope(sc)
	}

	nextMem := curMem
	if v.IsMemory() {
		nextMem = newV.ID()
	}
	return newV.ID(), nextMem, nil
}

// coroCFGRewriter wraps goir.CFGRewriter with coro's shared RPO rewrite
// conventions: single-predecessor Phi folding, synthetic multi-predecessor
// memory Phis, and error-checked SSA operand lookup.
type coroCFGRewriter struct {
	work         *goir.Package
	rw           *goir.CFGRewriter
	memTID       goir.TypeID
	reachPredCnt []int
	singlePred   []goir.WiredPredEdge
	exitMem      []ssa.ValueID
	memPhiOf     []ssa.ValueID
	lookupFn     func(ssa.ValueID) (ssa.ValueID, error)
	err          error
}

func newCoroCFGRewriter(work *goir.Package, fn goir.Func, rpo []ssa.BlockID) *coroCFGRewriter {
	rw := goir.NewCFGRewriter(work, fn, rpo)
	nBlocks := fn.NumBlocks()
	reachPredCnt := make([]int, nBlocks)
	singlePred := make([]goir.WiredPredEdge, nBlocks)
	for _, bid := range rpo {
		b := fn.Block(bid)
		for pi := range b.NumPreds() {
			p := b.PredEdge(pi).Block()
			if rw.Reachable(p) {
				reachPredCnt[bid]++
				singlePred[bid] = goir.WiredPredEdge{PredIdx: pi, SrcOldBlk: p}
			}
		}
	}
	return &coroCFGRewriter{
		work:         work,
		rw:           rw,
		memTID:       work.MemType(),
		reachPredCnt: reachPredCnt,
		singlePred:   singlePred,
		exitMem:      make([]ssa.ValueID, nBlocks),
		memPhiOf:     make([]ssa.ValueID, nBlocks),
	}
}

func (c *coroCFGRewriter) fb() *goir.FuncBuilder { return c.rw.Builder() }

func (c *coroCFGRewriter) mapVal(oldID, newID ssa.ValueID) { c.rw.MapValue(oldID, newID) }

func (c *coroCFGRewriter) lookup(old ssa.ValueID) (ssa.ValueID, error) {
	if c.lookupFn != nil {
		return c.lookupFn(old)
	}
	if old == ssa.NoValue {
		return ssa.NoValue, nil
	}
	if v := c.rw.Lookup(old); v != ssa.NoValue {
		return v, nil
	}
	return ssa.NoValue, fmt.Errorf("coro: %s missing SSA binding for %s", c.rw.Src().Sym(), old)
}

func (c *coroCFGRewriter) beginBlock(origB ssa.BlockID, phiLive func(ssa.ValueID) bool) (ssa.BlockID, ssa.ValueID, error) {
	fn := c.rw.Src()
	fb := c.rw.Builder()
	ob := fn.Block(origB)
	curBlk := c.rw.Block(origB)
	if origB == 0 {
		curMem := fb.InitMem()
		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			switch v.Op() {
			case goir.OpInitMem:
				c.rw.MapValue(vid, curMem)
			case goir.OpParam:
				c.rw.MapValue(vid, fb.Param(int(v.AuxInt())))
			}
		}
		return curBlk, curMem, nil
	}
	if c.reachPredCnt[origB] == 1 {
		p := c.singlePred[origB]
		curMem := c.exitMem[p.SrcOldBlk]
		for pos := range ob.NumValues() {
			vid := ob.ValueID(pos)
			v := fn.Value(vid)
			if v.Op() != goir.OpPhi {
				break
			}
			if v.IsMemory() {
				c.rw.MapValue(vid, curMem)
			} else if phiLive == nil || phiLive(vid) {
				mv, err := c.lookup(v.ArgID(p.PredIdx))
				if err != nil {
					return curBlk, ssa.NoValue, err
				}
				c.rw.MapValue(vid, mv)
			}
		}
		return curBlk, curMem, nil
	}
	wp := c.rw.WiredPreds(origB)
	memArgs := make([]ssa.ValueID, len(wp))
	for i, ref := range wp {
		memArgs[i] = c.exitMem[ref.SrcOldBlk]
	}
	mPhi := fb.AddPhi(curBlk, c.memTID, memArgs...)
	c.memPhiOf[origB] = mPhi
	for pos := range ob.NumValues() {
		vid := ob.ValueID(pos)
		v := fn.Value(vid)
		if v.Op() != goir.OpPhi {
			break
		}
		if v.IsMemory() {
			c.rw.MapValue(vid, mPhi)
			continue
		}
		if phiLive != nil && !phiLive(vid) {
			continue
		}
		args := make([]ssa.ValueID, len(wp))
		for i, ref := range wp {
			mv, err := c.lookup(v.ArgID(ref.PredIdx))
			if err != nil {
				return curBlk, ssa.NoValue, err
			}
			args[i] = mv
		}
		newPhi := fb.AddPhi(curBlk, v.TypeID(), args...)
		c.rw.MapValue(vid, newPhi)
		c.rw.RecordPhi(origB, vid, newPhi)
	}
	return curBlk, mPhi, nil
}

func (c *coroCFGRewriter) clone(
	blk ssa.BlockID,
	v goir.Value,
	curMem ssa.ValueID,
	promoteAlloc bool,
	mapArg func(ssa.ValueID) (ssa.ValueID, error),
) (ssa.ValueID, ssa.ValueID, error) {
	if mapArg == nil {
		mapArg = c.lookup
	}
	newID, nextMem, err := cloneInstruction(c.work, c.rw.Builder(), blk, v, curMem, promoteAlloc, mapArg)
	if err != nil {
		return ssa.NoValue, ssa.NoValue, err
	}
	c.rw.MapValue(v.ID(), newID)
	return newID, nextMem, nil
}

func (c *coroCFGRewriter) finishBlock(origB, exitBlk ssa.BlockID, curMem ssa.ValueID) error {
	ob := c.rw.Src().Block(origB)
	switch ob.Kind() {
	case goir.BlockPlain, goir.BlockIf, goir.BlockSwitch, goir.BlockRet, goir.BlockExit, goir.BlockUnreachable:
	default:
		return fmt.Errorf("coro: unsupported block kind %s in %s", ob.Kind(), ob)
	}
	c.exitMem[origB] = curMem
	c.err = nil
	c.rw.WireTerminatorWith(origB, exitBlk, goir.TermWireOpts{
		Lookup: func(old ssa.ValueID) ssa.ValueID {
			v, err := c.lookup(old)
			if err != nil && c.err == nil {
				c.err = err
			}
			return v
		},
		ExtraEdgePhis: func(tgtOld ssa.BlockID, dst []goir.PhiIncoming) []goir.PhiIncoming {
			if mPhi := c.memPhiOf[tgtOld]; mPhi != ssa.NoValue {
				dst = append(dst, goir.PhiIncoming{Phi: mPhi, Value: curMem})
			}
			return dst
		},
	})
	return c.err
}

func (c *coroCFGRewriter) finish(customRemap func(ssa.ValueID) ssa.ValueID) {
	if customRemap == nil {
		c.rw.Finish(c.work, nil, "")
		return
	}
	fn := c.rw.Src()
	fb := c.rw.Builder()
	fn.RemapResultSlots(fb, customRemap)
	fn.RemapVarsWith(fb, customRemap, goir.RemapVarUpdateSimple(customRemap, func(b ssa.BlockID) ssa.BlockID {
		if c.rw.Reachable(b) {
			return c.rw.ExitBlock(b)
		}
		return ssa.NoBlock
	}))
	c.work.ReplaceFunc(fb)
}
