package reflectdata

import (
	"strconv"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
)

func addCall(blk *lir.Block, resT lir.TypeID, sym string, noUnwind bool, args ...lir.ValueID) lir.ValueID {
	v := blk.AddValue(lir.OpCall, resT, 0, sym, args...)
	if noUnwind {
		v.AddFlags(lir.FlagNoUnwind)
	}
	return v.ID
}

// ensureEqFuncVal synthesizes rtti.eq.<key> and wraps it in the static 1-word
// Go *funcval global rtti.eqval.<key> stored in abi.Type.Equal.
func (e *emitter) ensureEqFuncVal(t goir.Type) string {
	fnSym := e.synthesizeEq(t)
	return e.emitFuncValGlobal(e.eqValSym(t), fnSym)
}

func (e *emitter) ensureRegularMemEqFuncVal(size int64) string {
	szStr := strconv.FormatInt(size, 10)
	fnSym := "rtti.eq.mem" + szStr
	if !e.seenFuncs[fnSym] {
		e.seenFuncs[fnSym] = true
		e.ensureTypes()
		roPtr := lir.ParamSpec{TypeID: e.ptrT, Attr: lir.ParamNoCapture | lir.ParamReadOnly}
		fn := e.cgu.AddFunc(lir.FuncSpec{
			Sym:     fnSym,
			Sig:     lir.FuncSig{CallConv: e.callConv, Params: []lir.ParamSpec{roPtr, roPtr}, Results: []lir.TypeID{e.i1T}},
			Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Attr: lir.AttrNoUnwind,
		})
		b0 := fn.NewBlock()
		pa := b0.AddValue(lir.OpParam, e.ptrT, 0, "a").ID
		pb := b0.AddValue(lir.OpParam, e.ptrT, 1, "b").ID
		sz := b0.AddValue(lir.OpConstInt, e.wordT, size, "").ID
		b0.Set(lir.BlockRet, []lir.ValueID{addCall(b0, e.i1T, "runtime.memequal", true, pa, pb, sz)}, nil)
	}
	return e.emitFuncValGlobal("rtti.eqval.mem"+szStr, fnSym)
}

// ensureHashFuncVal synthesizes rtti.hash.<key> and wraps it in the static
// 1-word Go *funcval global rtti.hashval.<key> stored in abi.MapType.Hasher.
func (e *emitter) ensureHashFuncVal(t goir.Type) string {
	fnSym := e.synthesizeHash(t)
	return e.emitFuncValGlobal(e.hashValSym(t), fnSym)
}

// synthesizeEq emits a deterministic by-address equality helper `func(a, b ptr) i1`.
// Operands are passed by PhysPtr so >64B structs/arrays pass VerifyAggregateLimit(64).
// AttrNoUnwind is omitted whenever comparing t can panic (e.g. interface fields).
func (e *emitter) synthesizeEq(t goir.Type) string {
	sym := e.eqSym(t)
	if e.seenFuncs[sym] {
		return sym
	}
	e.seenFuncs[sym] = true
	e.ensureTypes()
	if !isRegularMemory(t) {
		e.ensureChildHelpers(t, true)
	}

	var fnAttr lir.FuncAttr
	if !algMayPanic(t) {
		fnAttr = lir.AttrNoUnwind
	}
	if !isRegularMemory(t) && (t.Kind() == goir.TypeStruct || t.Kind() == goir.TypeArray || t.Kind() == goir.TypeVector) {
		fnAttr |= lir.AttrOptSize
	}
	roPtr := lir.ParamSpec{TypeID: e.ptrT, Attr: lir.ParamNoCapture | lir.ParamReadOnly}
	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym:     sym,
		Sig:     lir.FuncSig{CallConv: e.callConv, Params: []lir.ParamSpec{roPtr, roPtr}, Results: []lir.TypeID{e.i1T}},
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Attr: fnAttr,
	})
	b0 := fn.NewBlock()
	pa := b0.AddValue(lir.OpParam, e.ptrT, 0, "a").ID
	pb := b0.AddValue(lir.OpParam, e.ptrT, 1, "b").ID

	if t.Size() == 0 {
		b0.Set(lir.BlockRet, []lir.ValueID{b0.AddValue(lir.OpConstInt, e.i1T, 1, "").ID}, nil)
		return sym
	}
	if isRegularMemory(t) {
		sz := b0.AddValue(lir.OpConstInt, e.wordT, t.Size(), "").ID
		b0.Set(lir.BlockRet, []lir.ValueID{addCall(b0, e.i1T, "runtime.memequal", true, pa, pb, sz)}, nil)
		return sym
	}

	switch t.Kind() {
	case goir.TypeStruct:
		type pendingStr struct {
			off  int64
			lenA lir.ValueID
		}
		var bFalse *lir.Block
		getFalse := func() *lir.Block {
			if bFalse == nil {
				bFalse = fn.NewBlock()
				bFalse.Set(lir.BlockRet, []lir.ValueID{bFalse.AddValue(lir.OpConstInt, e.i1T, 0, "").ID}, nil)
			}
			return bFalse
		}
		cur := b0
		var pending []pendingStr
		flushStrings := func() {
			for _, ps := range pending {
				ptrA := cur.AddValue(lir.OpLoad, e.ptrT, e.addrSize, "", cur.AddValue(lir.OpFieldPtr, e.ptrT, ps.off, "", pa).ID).ID
				ptrB := cur.AddValue(lir.OpLoad, e.ptrT, e.addrSize, "", cur.AddValue(lir.OpFieldPtr, e.ptrT, ps.off, "", pb).ID).ID
				samePtr := cur.AddValue(lir.OpICmp, e.i1T, lir.ICmpEQ, "", ptrA, ptrB).ID
				zeroLen := cur.AddValue(lir.OpICmp, e.i1T, lir.ICmpEQ, "", ps.lenA, cur.AddValue(lir.OpConstInt, e.wordT, 0, "").ID).ID
				skipBytes := cur.AddValue(lir.OpOr, e.i1T, 0, "", samePtr, zeroLen).ID
				bMem := fn.NewBlock()
				bNext := fn.NewBlock()
				cur.Set(lir.BlockIf, []lir.ValueID{skipBytes}, []lir.BlockID{bNext.BlockID(), bMem.BlockID()})
				eqBytes := addCall(bMem, e.i1T, "runtime.memequal", true, ptrA, ptrB, ps.lenA)
				bMem.Set(lir.BlockIf, []lir.ValueID{eqBytes}, []lir.BlockID{bNext.BlockID(), getFalse().BlockID()})
				cur = bNext
			}
			pending = pending[:0]
		}
		for i := range t.NumFields() {
			f, ft := t.Field(i), t.FieldType(i)
			if f.Name == "_" || ft.Size() == 0 {
				continue
			}
			if ft.Kind() == goir.TypeString {
				// Compare string lengths immediately and defer backing memory
				// comparison until scalars and subsequent string lengths pass.
				lenOff := f.Offset + e.wordSize
				lenA := cur.AddValue(lir.OpLoad, e.wordT, e.tm.WordAlign, "", cur.AddValue(lir.OpFieldPtr, e.ptrT, lenOff, "", pa).ID).ID
				lenB := cur.AddValue(lir.OpLoad, e.wordT, e.tm.WordAlign, "", cur.AddValue(lir.OpFieldPtr, e.ptrT, lenOff, "", pb).ID).ID
				sameLen := cur.AddValue(lir.OpICmp, e.i1T, lir.ICmpEQ, "", lenA, lenB).ID
				next := fn.NewBlock()
				cur.Set(lir.BlockIf, []lir.ValueID{sameLen}, []lir.BlockID{next.BlockID(), getFalse().BlockID()})
				cur = next
				pending = append(pending, pendingStr{off: f.Offset, lenA: lenA})
				continue
			}
			if algMayPanic(ft) {
				// Flush deferred string byte comparisons before any field whose
				// equality check can panic (e.g. interface fields).
				flushStrings()
			}
			fa := cur.AddValue(lir.OpFieldPtr, e.ptrT, f.Offset, "", pa).ID
			fb := cur.AddValue(lir.OpFieldPtr, e.ptrT, f.Offset, "", pb).ID
			next := fn.NewBlock()
			cur.Set(lir.BlockIf, []lir.ValueID{e.emitValueEq(cur, ft, fa, fb)}, []lir.BlockID{next.BlockID(), getFalse().BlockID()})
			cur = next
		}
		flushStrings()
		cur.Set(lir.BlockRet, []lir.ValueID{cur.AddValue(lir.OpConstInt, e.i1T, 1, "").ID}, nil)

	case goir.TypeArray, goir.TypeVector:
		elem := t.Elem()
		bLoop, bBody, bNext, bTrue, bFalse := fn.NewBlock(), fn.NewBlock(), fn.NewBlock(), fn.NewBlock(), fn.NewBlock()
		zero := b0.AddValue(lir.OpConstInt, e.wordT, 0, "").ID
		limit := b0.AddValue(lir.OpConstInt, e.wordT, t.ArrayLen(), "").ID
		one := b0.AddValue(lir.OpConstInt, e.wordT, 1, "").ID
		b0.Set(lir.BlockPlain, nil, []lir.BlockID{bLoop.BlockID()})

		idxPhi := bLoop.AddValue(lir.OpPhi, e.wordT, 0, "")
		cond := bLoop.AddValue(lir.OpICmp, e.i1T, lir.ICmpSLT, "", idxPhi.ID, limit).ID
		bLoop.Set(lir.BlockIf, []lir.ValueID{cond}, []lir.BlockID{bBody.BlockID(), bTrue.BlockID()})

		ea := bBody.AddValue(lir.OpGEP, e.ptrT, elem.Size(), "", pa, idxPhi.ID).ID
		eb := bBody.AddValue(lir.OpGEP, e.ptrT, elem.Size(), "", pb, idxPhi.ID).ID
		bBody.Set(lir.BlockIf, []lir.ValueID{e.emitValueEq(bBody, elem, ea, eb)}, []lir.BlockID{bNext.BlockID(), bFalse.BlockID()})

		nextIdx := bNext.AddValue(lir.OpIAdd, e.wordT, 0, "", idxPhi.ID, one).ID
		bNext.Set(lir.BlockPlain, nil, []lir.BlockID{bLoop.BlockID()})
		idxPhi.SetArgs(zero, nextIdx)

		bTrue.Set(lir.BlockRet, []lir.ValueID{bTrue.AddValue(lir.OpConstInt, e.i1T, 1, "").ID}, nil)
		bFalse.Set(lir.BlockRet, []lir.ValueID{bFalse.AddValue(lir.OpConstInt, e.i1T, 0, "").ID}, nil)

	default:
		b0.Set(lir.BlockRet, []lir.ValueID{e.emitValueEq(b0, t, pa, pb)}, nil)
	}
	return sym
}

func (e *emitter) ensureChildHelpers(t goir.Type, eq bool) {
	visit := func(ct goir.Type) {
		if (ct.Kind() == goir.TypeStruct || ct.Kind() == goir.TypeArray || ct.Kind() == goir.TypeVector) && !isRegularMemory(ct) {
			if eq {
				e.synthesizeEq(ct)
			} else {
				e.synthesizeHash(ct)
			}
		}
	}
	switch t.Kind() {
	case goir.TypeStruct:
		for i := range t.NumFields() {
			if t.Field(i).Name != "_" {
				visit(t.FieldType(i))
			}
		}
	case goir.TypeArray, goir.TypeVector:
		visit(t.Elem())
	}
}

func (e *emitter) emitValueEq(blk *lir.Block, t goir.Type, pa, pb lir.ValueID) lir.ValueID {
	switch t.Kind() {
	case goir.TypeFloat32, goir.TypeFloat64:
		ft, align := e.f32T, min(int64(4), max(e.i64Align, 1))
		if t.Kind() == goir.TypeFloat64 {
			ft, align = e.f64T, max(e.i64Align, 1)
		}
		va := blk.AddValue(lir.OpLoad, ft, align, "", pa).ID
		vb := blk.AddValue(lir.OpLoad, ft, align, "", pb).ID
		return blk.AddValue(lir.OpFCmp, e.i1T, lir.FCmpOEQ, "", va, vb).ID
	case goir.TypeComplex64, goir.TypeComplex128:
		ft, align, step := e.f32T, min(int64(4), max(e.i64Align, 1)), int64(4)
		if t.Kind() == goir.TypeComplex128 {
			ft, align, step = e.f64T, max(e.i64Align, 1), 8
		}
		eqR := blk.AddValue(lir.OpFCmp, e.i1T, lir.FCmpOEQ, "",
			blk.AddValue(lir.OpLoad, ft, align, "", pa).ID,
			blk.AddValue(lir.OpLoad, ft, align, "", pb).ID).ID
		eqI := blk.AddValue(lir.OpFCmp, e.i1T, lir.FCmpOEQ, "",
			blk.AddValue(lir.OpLoad, ft, align, "", blk.AddValue(lir.OpFieldPtr, e.ptrT, step, "", pa).ID).ID,
			blk.AddValue(lir.OpLoad, ft, align, "", blk.AddValue(lir.OpFieldPtr, e.ptrT, step, "", pb).ID).ID).ID
		return blk.AddValue(lir.OpAnd, e.i1T, 0, "", eqR, eqI).ID
	case goir.TypeString:
		return addCall(blk, e.i1T, "runtime.strequal", true, pa, pb)
	case goir.TypeInterface:
		helper := "runtime.interequal"
		if t.IsEmptyInterface() {
			helper = "runtime.nilinterequal"
		}
		// Interface equality can panic on uncomparable dynamic types.
		return addCall(blk, e.i1T, helper, false, pa, pb)
	case goir.TypeStruct, goir.TypeArray, goir.TypeVector:
		if isRegularMemory(t) {
			sz := blk.AddValue(lir.OpConstInt, e.wordT, t.Size(), "").ID
			return addCall(blk, e.i1T, "runtime.memequal", true, pa, pb, sz)
		}
		return addCall(blk, e.i1T, e.eqSym(t), !algMayPanic(t), pa, pb)
	default:
		pt := e.scalarPhysType(t)
		align := max(t.Align(), 1)
		if e.tm.AddrSize == 2 {
			align = min(align, max(e.i64Align, 1))
		}
		return blk.AddValue(lir.OpICmp, e.i1T, lir.ICmpEQ, "",
			blk.AddValue(lir.OpLoad, pt, align, "", pa).ID,
			blk.AddValue(lir.OpLoad, pt, align, "", pb).ID).ID
	}
}

// synthesizeHash emits a deterministic by-address hash helper `func(p ptr, seed word) word`.
// AttrNoUnwind is omitted whenever hashing t can panic (e.g. interface fields).
func (e *emitter) synthesizeHash(t goir.Type) string {
	sym := e.hashSym(t)
	if e.seenFuncs[sym] {
		return sym
	}
	e.seenFuncs[sym] = true
	e.ensureTypes()
	if !isRegularMemory(t) {
		e.ensureChildHelpers(t, false)
	}

	var fnAttr lir.FuncAttr
	if !algMayPanic(t) {
		fnAttr = lir.AttrNoUnwind
	}
	if !isRegularMemory(t) && (t.Kind() == goir.TypeStruct || t.Kind() == goir.TypeArray || t.Kind() == goir.TypeVector) {
		fnAttr |= lir.AttrOptSize
	}
	fn := e.cgu.AddFunc(lir.FuncSpec{
		Sym: sym,
		Sig: lir.FuncSig{
			CallConv: e.callConv,
			Params:   []lir.ParamSpec{{TypeID: e.ptrT, Attr: lir.ParamNoCapture | lir.ParamReadOnly}, {TypeID: e.wordT}},
			Results:  []lir.TypeID{e.wordT},
		},
		Linkage: lir.LinkOnceODR, Vis: lir.VisHidden, Attr: fnAttr,
	})
	b0 := fn.NewBlock()
	p := b0.AddValue(lir.OpParam, e.ptrT, 0, "p").ID
	seed := b0.AddValue(lir.OpParam, e.wordT, 1, "seed").ID

	if t.Size() == 0 {
		b0.Set(lir.BlockRet, []lir.ValueID{seed}, nil)
		return sym
	}
	if isRegularMemory(t) {
		b0.Set(lir.BlockRet, []lir.ValueID{e.emitMemHash(b0, t.Size(), p, seed)}, nil)
		return sym
	}

	switch t.Kind() {
	case goir.TypeStruct:
		h := seed
		for i := range t.NumFields() {
			f, ft := t.Field(i), t.FieldType(i)
			if f.Name == "_" || ft.Size() == 0 {
				continue
			}
			fp := b0.AddValue(lir.OpFieldPtr, e.ptrT, f.Offset, "", p).ID
			if t.HasHostLayout() && e.tm.AddrSize == 2 && (ft.Kind() == goir.TypePointer || ft.Kind() == goir.TypeUnsafePtr) {
				h = e.emitMemHash(b0, e.tm.AddrSize, fp, h)
				continue
			}
			h = e.emitValueHash(b0, ft, fp, h)
		}
		b0.Set(lir.BlockRet, []lir.ValueID{h}, nil)

	case goir.TypeArray, goir.TypeVector:
		elem := t.Elem()
		bLoop, bBody, bDone := fn.NewBlock(), fn.NewBlock(), fn.NewBlock()
		zero := b0.AddValue(lir.OpConstInt, e.wordT, 0, "").ID
		limit := b0.AddValue(lir.OpConstInt, e.wordT, t.ArrayLen(), "").ID
		one := b0.AddValue(lir.OpConstInt, e.wordT, 1, "").ID
		b0.Set(lir.BlockPlain, nil, []lir.BlockID{bLoop.BlockID()})

		idxPhi := bLoop.AddValue(lir.OpPhi, e.wordT, 0, "")
		hPhi := bLoop.AddValue(lir.OpPhi, e.wordT, 0, "")
		cond := bLoop.AddValue(lir.OpICmp, e.i1T, lir.ICmpSLT, "", idxPhi.ID, limit).ID
		bLoop.Set(lir.BlockIf, []lir.ValueID{cond}, []lir.BlockID{bBody.BlockID(), bDone.BlockID()})

		ep := bBody.AddValue(lir.OpGEP, e.ptrT, elem.Size(), "", p, idxPhi.ID).ID
		nextH := e.emitValueHash(bBody, elem, ep, hPhi.ID)
		nextIdx := bBody.AddValue(lir.OpIAdd, e.wordT, 0, "", idxPhi.ID, one).ID
		bBody.Set(lir.BlockPlain, nil, []lir.BlockID{bLoop.BlockID()})
		idxPhi.SetArgs(zero, nextIdx)
		hPhi.SetArgs(seed, nextH)

		bDone.Set(lir.BlockRet, []lir.ValueID{hPhi.ID}, nil)

	default:
		b0.Set(lir.BlockRet, []lir.ValueID{e.emitValueHash(b0, t, p, seed)}, nil)
	}
	return sym
}

var hashHelperByKind = map[goir.TypeKind]string{
	goir.TypeFloat32:    "runtime.f32hash",
	goir.TypeFloat64:    "runtime.f64hash",
	goir.TypeComplex64:  "runtime.c64hash",
	goir.TypeComplex128: "runtime.c128hash",
	goir.TypeString:     "runtime.strhash",
}

func (e *emitter) emitValueHash(blk *lir.Block, t goir.Type, p, h lir.ValueID) lir.ValueID {
	if helper, ok := hashHelperByKind[t.Kind()]; ok {
		return addCall(blk, e.wordT, helper, true, p, h)
	}
	if t.Kind() == goir.TypeInterface {
		helper := "runtime.interhash"
		if t.IsEmptyInterface() {
			helper = "runtime.nilinterhash"
		}
		// Interface hashing can panic on unhashable dynamic types.
		return addCall(blk, e.wordT, helper, false, p, h)
	}
	if (t.Kind() == goir.TypeStruct || t.Kind() == goir.TypeArray || t.Kind() == goir.TypeVector) && !isRegularMemory(t) {
		return addCall(blk, e.wordT, e.hashSym(t), !algMayPanic(t), p, h)
	}
	return e.emitMemHash(blk, t.Size(), p, h)
}

// emitMemHash dispatches 4-byte and 8-byte regular-memory hashing to
// runtime.memhash32 / runtime.memhash64 (matching Go's ALG_MEM32/ALG_MEM64
// and SwissMap fast32/fast64 lookup hashing on AES-enabled targets).
func (e *emitter) emitMemHash(blk *lir.Block, size int64, p, seed lir.ValueID) lir.ValueID {
	switch size {
	case 4:
		return addCall(blk, e.wordT, "runtime.memhash32", true, p, seed)
	case 8:
		return addCall(blk, e.wordT, "runtime.memhash64", true, p, seed)
	default:
		sz := blk.AddValue(lir.OpConstInt, e.wordT, size, "").ID
		return addCall(blk, e.wordT, "runtime.memhash", true, p, seed, sz)
	}
}

func (e *emitter) scalarPhysType(t goir.Type) lir.TypeID {
	switch t.Kind() {
	case goir.TypeBool:
		return e.i1T
	case goir.TypeInt8, goir.TypeUint8:
		return e.i8T
	case goir.TypeInt16, goir.TypeUint16:
		return e.i16T
	case goir.TypeInt32, goir.TypeUint32:
		return e.i32T
	case goir.TypeInt64, goir.TypeUint64:
		return e.i64T
	case goir.TypeInt, goir.TypeUint, goir.TypeUintptr:
		return e.wordT
	case goir.TypeFloat32:
		return e.f32T
	case goir.TypeFloat64:
		return e.f64T
	default:
		return e.ptrT
	}
}
