package goir

import (
	"encoding/binary"
	"go/ast"
	"go/constant"
	"go/token"
	gotypes "go/types"
	"math"
	"slices"
	"strconv"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/types"
)

type staticInitEncoder struct {
	b                    *pkgBuilder
	pending              []Global
	nextSeq              int
	nextFuncSeq          int
	needZerobs           bool
	allowPkgVarRead      bool
	disallowFreshMutable bool
	u8TID                TypeID
	hasU8TID             bool
	pendingCstr          map[string]string
	pendingStr           map[string]string
	pendingIfaceBox      map[string]string
	pendingBoxed         []pendingStaticBoxed
	funcValSigs          map[string]TypeID
	pendingFuncLits      []pendingStaticFuncLit
	pendingMethodThunks  []pendingStaticMethodThunk
	pendingGenericInsts  []pendingStaticGenericInst
}

func (b *pkgBuilder) newStaticInitEncoder(allowPkgVarRead, disallowFreshMutable bool) staticInitEncoder {
	return staticInitEncoder{
		b:                    b,
		nextSeq:              b.staticInitCount,
		nextFuncSeq:          b.staticFuncCount,
		allowPkgVarRead:      allowPkgVarRead,
		disallowFreshMutable: disallowFreshMutable,
	}
}

func (e *staticInitEncoder) commit() []Global {
	b := e.b
	b.staticInitCount = e.nextSeq
	b.staticFuncCount = e.nextFuncSeq
	for cstr, sym := range e.pendingCstr {
		b.staticCstrSyms[cstr] = sym
	}
	if len(e.pendingStr) > 0 {
		if b.staticIface.strSyms == nil {
			b.staticIface.strSyms = make(map[string]string, len(e.pendingStr))
		}
		for s, sym := range e.pendingStr {
			b.staticIface.strSyms[s] = sym
		}
	}
	if len(e.pendingIfaceBox) > 0 {
		if b.staticIface.boxSyms == nil {
			b.staticIface.boxSyms = make(map[string]string, len(e.pendingIfaceBox))
		}
		for k, sym := range e.pendingIfaceBox {
			b.staticIface.boxSyms[k] = sym
		}
	}
	if len(e.pendingFuncLits) > 0 {
		b.staticFuncLits = append(b.staticFuncLits, e.pendingFuncLits...)
	}
	if len(e.pendingMethodThunks) > 0 {
		b.staticMethodThunks = append(b.staticMethodThunks, e.pendingMethodThunks...)
	}
	for _, gi := range e.pendingGenericInsts {
		b.enqueueGenericFuncOrExternal(gi.orig, gi.targs, gi.sig)
	}
	if e.needZerobs && !b.zerobaseEmitted {
		b.zerobaseEmitted = true
		zb := Global{
			Sym:      b.pkg.PkgPath() + ".$zerobase",
			TypeID:   e.uint8TID(),
			Const:    true,
			Internal: true,
			Align:    1,
		}
		zb.SetData([]byte{0})
		e.pending = append(e.pending, zb)
	}
	return e.pending
}

func (b *pkgBuilder) encodeTopLevelStaticInit(expr ast.Expr, dstType gotypes.Type, allowPkgVarRead bool) ([]byte, []GlobalReloc, []Global, map[string]TypeID, []pendingStaticBoxed, bool) {
	enc := b.newStaticInitEncoder(allowPkgVarRead, false)
	data, relocs, ok := enc.encode(expr, dstType, true)
	if !ok {
		return nil, nil, nil, nil, nil, false
	}
	backing := enc.commit()
	return data, relocs, backing, enc.funcValSigs, enc.pendingBoxed, true
}

func (e *staticInitEncoder) allocSym() string {
	sym := e.b.pkg.PkgPath() + ".$static." + strconv.Itoa(e.nextSeq)
	e.nextSeq++
	return sym
}

func (e *staticInitEncoder) uint8TID() TypeID {
	if !e.hasU8TID {
		e.u8TID = e.b.pkg.AddBasicType(TypeUint8)
		e.hasU8TID = true
	}
	return e.u8TID
}

func (e *staticInitEncoder) zerobaseSym() string {
	e.needZerobs = true
	return e.b.pkg.PkgPath() + ".$zerobase"
}

func (e *staticInitEncoder) putWord(dst []byte, v uint64) {
	if e.b.pkg.WordSize() == 8 {
		binary.LittleEndian.PutUint64(dst, v)
	} else {
		binary.LittleEndian.PutUint32(dst, uint32(v))
	}
}

func (e *staticInitEncoder) encode(expr ast.Expr, dstType gotypes.Type, topLevel bool) ([]byte, []GlobalReloc, bool) {
	expr = ast.Unparen(expr)
	if expr == nil {
		return nil, nil, false
	}
	b := e.b
	tid := b.types.lower(dstType)
	t := b.pkg.Type(tid)

	if t.Kind() == TypeInterface {
		return e.encodeInterface(expr, dstType, t)
	}

	if cl, ok := expr.(*ast.CompositeLit); ok {
		// Elided pointer composite literal element (e.g. []*T{{...}}).
		if t.Kind() == TypePointer {
			return e.encodePtrComposite(cl, dstType, t)
		}
		return e.encodeComposite(cl, dstType, t, topLevel)
	}

	// &CompositeLit -> pointer to synthetic static backing global (e.g. unicode.RangeTable).
	if ue, ok := expr.(*ast.UnaryExpr); ok && ue.Op == token.AND && t.Kind() == TypePointer {
		if cl, ok := ast.Unparen(ue.X).(*ast.CompositeLit); ok {
			return e.encodePtrComposite(cl, dstType, t)
		}
	}

	if data, relocs, ok := e.encodeAddrOrFunc(expr, t); ok {
		return data, relocs, true
	}

	if _, op := e.lookupVarBuiltin(expr); op != 0 {
		return e.encodeVarBuiltin(op, expr.Pos(), t)
	}

	// Fold reads of earlier statically initialized same-package variables during
	// the clean initialization prefix (e.g. unicode.Lu = _Lu, map entries).
	if e.allowPkgVarRead {
		if id, ok := expr.(*ast.Ident); ok {
			if v, ok := b.info.Uses[id].(*gotypes.Var); ok && v != nil && isPackageVar(v) && v.Pkg() == b.rawPkg && b.varBuiltin(v) == 0 {
				if payload, ok := b.staticVarPayloads[v]; ok && payload.typeID == tid && int64(len(payload.data)) == t.Size() {
					for sym, sigTID := range payload.funcValSigs {
						e.recordFuncValSig(sym, sigTID)
					}
					e.pendingBoxed = append(e.pendingBoxed, payload.boxed...)
					return slices.Clone(payload.data), slices.Clone(payload.relocs), true
				}
			}
		}
	}

	// Slice type conversions: []T(nil), []byte("..."), and []byte("").
	if call, ok := expr.(*ast.CallExpr); ok && len(call.Args) == 1 && !call.Ellipsis.IsValid() && t.Kind() == TypeSlice {
		if funTV, ok := b.info.Types[call.Fun]; ok && funTV.IsType() {
			if argTV, ok := b.info.Types[call.Args[0]]; ok {
				if argTV.IsNil() {
					if topLevel {
						return nil, nil, true
					}
					return make([]byte, t.Size()), nil, true
				}
				if t.Elem().Kind() == TypeUint8 && argTV.Value != nil && argTV.Value.Kind() == constant.String {
					if e.disallowFreshMutable {
						return nil, nil, false
					}
					s := constant.StringVal(argTV.Value)
					ws := b.pkg.WordSize()
					if len(s) == 0 {
						return make([]byte, 3*ws), []GlobalReloc{{Offset: 0, Sym: e.zerobaseSym()}}, true
					}
					if topLevel {
						return []byte(s), nil, true
					}
					sym := e.allocSym()
					bg := Global{
						Sym:       sym,
						TypeID:    e.uint8TID(),
						ElemCount: int64(len(s)),
						Internal:  true,
						Align:     1,
					}
					bg.SetData([]byte(s))
					e.pending = append(e.pending, bg)
					hdr := make([]byte, 3*ws)
					e.putWord(hdr[ws:2*ws], uint64(len(s)))
					e.putWord(hdr[2*ws:3*ws], uint64(len(s)))
					return hdr, []GlobalReloc{{Offset: 0, Sym: sym}}, true
				}
			}
		}
		return nil, nil, false
	}

	tv, ok := b.info.Types[expr]
	if !ok {
		return nil, nil, false
	}
	if tv.IsNil() {
		switch t.Kind() {
		case TypePointer, TypeUnsafePtr, TypeMap, TypeChan, TypeFunc, TypeInterface:
			return make([]byte, t.Size()), nil, true
		case TypeSlice:
			if topLevel {
				return nil, nil, true
			}
			return make([]byte, t.Size()), nil, true
		}
		return nil, nil, false
	}
	if tv.Value == nil {
		return nil, nil, false
	}
	switch t.Kind() {
	case TypeBool:
		if constant.BoolVal(tv.Value) {
			return []byte{1}, nil, true
		}
		return []byte{0}, nil, true
	case TypeInt8:
		v, _ := constant.Int64Val(constant.ToInt(tv.Value))
		return []byte{byte(int8(v))}, nil, true
	case TypeUint8:
		v, _ := constant.Uint64Val(constant.ToInt(tv.Value))
		return []byte{byte(v)}, nil, true
	case TypeInt16:
		v, _ := constant.Int64Val(constant.ToInt(tv.Value))
		var buf [2]byte
		binary.LittleEndian.PutUint16(buf[:], uint16(int16(v)))
		return buf[:], nil, true
	case TypeUint16:
		v, _ := constant.Uint64Val(constant.ToInt(tv.Value))
		var buf [2]byte
		binary.LittleEndian.PutUint16(buf[:], uint16(v))
		return buf[:], nil, true
	case TypeInt32:
		v, _ := constant.Int64Val(constant.ToInt(tv.Value))
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], uint32(int32(v)))
		return buf[:], nil, true
	case TypeUint32:
		v, _ := constant.Uint64Val(constant.ToInt(tv.Value))
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], uint32(v))
		return buf[:], nil, true
	case TypeInt64:
		v, _ := constant.Int64Val(constant.ToInt(tv.Value))
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		return buf[:], nil, true
	case TypeUint64:
		v, _ := constant.Uint64Val(constant.ToInt(tv.Value))
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], v)
		return buf[:], nil, true
	case TypeInt:
		v, _ := constant.Int64Val(constant.ToInt(tv.Value))
		buf := make([]byte, b.pkg.WordSize())
		e.putWord(buf, uint64(v))
		return buf, nil, true
	case TypeUint, TypeUintptr:
		v, _ := constant.Uint64Val(constant.ToInt(tv.Value))
		buf := make([]byte, b.pkg.WordSize())
		e.putWord(buf, v)
		return buf, nil, true
	case TypeFloat32:
		f, _ := constant.Float32Val(constant.ToFloat(tv.Value))
		var buf [4]byte
		binary.LittleEndian.PutUint32(buf[:], math.Float32bits(f))
		return buf[:], nil, true
	case TypeFloat64:
		f, _ := constant.Float64Val(constant.ToFloat(tv.Value))
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], math.Float64bits(f))
		return buf[:], nil, true
	case TypeComplex64:
		r, _ := constant.Float32Val(constant.Real(tv.Value))
		im, _ := constant.Float32Val(constant.Imag(tv.Value))
		var buf [8]byte
		binary.LittleEndian.PutUint32(buf[0:4], math.Float32bits(r))
		binary.LittleEndian.PutUint32(buf[4:8], math.Float32bits(im))
		return buf[:], nil, true
	case TypeComplex128:
		r, _ := constant.Float64Val(constant.Real(tv.Value))
		im, _ := constant.Float64Val(constant.Imag(tv.Value))
		var buf [16]byte
		binary.LittleEndian.PutUint64(buf[0:8], math.Float64bits(r))
		binary.LittleEndian.PutUint64(buf[8:16], math.Float64bits(im))
		return buf[:], nil, true
	case TypeString:
		s := constant.StringVal(tv.Value)
		if topLevel {
			return []byte(s), nil, true
		}
		ws := b.pkg.WordSize()
		hdr := make([]byte, 2*ws)
		if len(s) == 0 {
			return hdr, nil, true
		}
		e.putWord(hdr[ws:2*ws], uint64(len(s)))
		if sym, found := e.pendingStr[s]; found {
			return hdr, []GlobalReloc{{Offset: 0, Sym: sym}}, true
		}
		if sym, found := b.staticIface.strSyms[s]; found {
			return hdr, []GlobalReloc{{Offset: 0, Sym: sym}}, true
		}
		sym := e.allocSym()
		bg := Global{
			Sym:       sym,
			TypeID:    e.uint8TID(),
			ElemCount: int64(len(s)),
			Const:     true,
			Internal:  true,
			Align:     1,
		}
		bg.SetData([]byte(s))
		e.pending = append(e.pending, bg)
		if e.pendingStr == nil {
			e.pendingStr = make(map[string]string)
		}
		e.pendingStr[s] = sym
		return hdr, []GlobalReloc{{Offset: 0, Sym: sym}}, true
	}
	return nil, nil, false
}

// encodeAddrOrFunc folds nil pointers, Go function values (package funcs,
// method expressions, generic instantiations, zero-capture func literals),
// native C function references (//llgo:cdecl types), &globalVar addresses, and
// constant address casts (e.g., unsafe.Pointer(uintptr(0x20010000))) into
// static initializer bytes and GlobalReloc entries so tables require zero init().
func (e *staticInitEncoder) encodeAddrOrFunc(expr ast.Expr, t Type) ([]byte, []GlobalReloc, bool) {
	b := e.b
	k := t.Kind()
	if k != TypePointer && k != TypeUnsafePtr && k != TypeUintptr && k != TypeFunc {
		return nil, nil, false
	}
	if id, ok := expr.(*ast.Ident); ok {
		if _, isNil := b.info.Uses[id].(*gotypes.Nil); isNil {
			return make([]byte, t.Size()), nil, true
		}
	}

	// Unwrap nested non-panicking, representation-preserving conversions
	// (pointer/unsafe.Pointer/pointer-width integer/same-ABI func). Never strip
	// slice-to-array-pointer conversions (which may panic), narrowing integer
	// conversions (which truncate address bits), or Go-to-native callback
	// conversions (which require hasCCallback tracking and a trampoline).
	inner := expr
	for {
		call, ok := inner.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			break
		}
		ftv, ok := b.info.Types[ast.Unparen(call.Fun)]
		if !ok || !ftv.IsType() {
			break
		}
		arg := ast.Unparen(call.Args[0])
		atv, ok := b.info.Types[arg]
		if !ok || atv.Type == nil {
			break
		}
		if atv.Value != nil {
			inner = arg
			break
		}
		if !atv.IsNil() {
			argU := gotypes.Unalias(atv.Type).Underlying()
			if k == TypeFunc {
				if _, isSig := argU.(*gotypes.Signature); !isSig {
					return nil, nil, false
				}
				if b.tpkg != nil {
					argT := b.tpkg.Type(atv.Type)
					if argT.IsNativeFunc() != t.IsNativeFunc() || argT.CallConv() != t.CallConv() {
						return nil, nil, false
					}
				}
			} else {
				dstT := b.pkg.Type(b.types.lower(ftv.Type))
				if isIntKind(dstT.Kind()) && dstT.Size() < b.pkg.AddrSize() {
					return nil, nil, false
				}
				switch bu := argU.(type) {
				case *gotypes.Pointer:
				case *gotypes.Basic:
					if bu.Kind() == gotypes.UnsafePointer {
						// Representation-preserving pointer conversion.
					} else if bu.Info()&gotypes.IsInteger != 0 {
						argT := b.pkg.Type(b.types.lower(atv.Type))
						if argT.Size() < b.pkg.AddrSize() {
							return nil, nil, false
						}
					} else {
						return nil, nil, false
					}
				default:
					return nil, nil, false
				}
			}
		}
		inner = arg
	}

	if id, ok := inner.(*ast.Ident); ok {
		if _, isNil := b.info.Uses[id].(*gotypes.Nil); isNil {
			return make([]byte, t.Size()), nil, true
		}
	}

	if _, op := e.lookupVarBuiltin(inner); op != 0 {
		return e.encodeVarBuiltin(op, inner.Pos(), t)
	}

	// Go function value (package func, method expression, generic inst, zero-capture FuncLit).
	if k == TypeFunc && !t.IsNativeFunc() {
		return e.encodeGoFuncVal(inner, t)
	}

	// Native C function pointer (//llgo:cdecl or //llgo:stdcall ISR handler /
	// external native symbol). Only fold directly when fn itself already has
	// the exact target native CallConv; ordinary Go funcs must decline static
	// folding so emitAssignConvert marks hasCCallback and emits a trampoline.
	if k == TypeFunc && t.IsNativeFunc() {
		var fn *gotypes.Func
		switch x := inner.(type) {
		case *ast.Ident:
			fn, _ = b.info.Uses[x].(*gotypes.Func)
		case *ast.SelectorExpr:
			fn, _ = b.info.Uses[x.Sel].(*gotypes.Func)
		}
		if fn != nil {
			if obj := b.lookupObject(fn); obj != nil {
				if ls, ok := obj.LinkSpec(); ok {
					if srcCC, ok := directive.CallConvFromLinkOrigin(ls.Origin); ok && srcCC == t.CallConv() {
						sym := b.funcSym(fn)
						return make([]byte, t.Size()), []GlobalReloc{{Offset: 0, Sym: sym, Kind: GlobalRelocFuncAddr}}, true
					}
				}
			}
		}
		return nil, nil, false
	}

	// Address of package-level global variable (&g, unsafe.Pointer(&g), uintptr(unsafe.Pointer(&g))).
	if un, ok := inner.(*ast.UnaryExpr); ok && un.Op == token.AND {
		if k == TypeUintptr && b.pkg.WordSize() != b.pkg.AddrSize() {
			return nil, nil, false
		}
		var v *gotypes.Var
		switch x := ast.Unparen(un.X).(type) {
		case *ast.Ident:
			v, _ = b.info.Uses[x].(*gotypes.Var)
		case *ast.SelectorExpr:
			v, _ = b.info.Uses[x.Sel].(*gotypes.Var)
		}
		if v != nil && isPackageVar(v) {
			// Zero-sized global addresses lower to runtime.gcZeroBase at runtime;
			// decline static relocations to v's own symbol so &z == s[0] holds.
			if b.pkg.Type(b.types.lower(v.Type())).Size() == 0 {
				return nil, nil, false
			}
			sym := b.globalSym(v)
			// Thread-local addresses vary per thread and cannot be encoded as
			// absolute static relocations; fall back to runtime init().
			if sym == "runtime.gTLS" {
				return nil, nil, false
			}
			if obj := b.tpkg.Object(v); obj != nil && obj.StorageClass() == types.StorageTLS {
				return nil, nil, false
			}
			return make([]byte, t.Size()), []GlobalReloc{{Offset: 0, Sym: sym}}, true
		}
	}

	// Constant integer converted to pointer/unsafe.Pointer (e.g. MMIO base address).
	if k == TypePointer || k == TypeUnsafePtr {
		if tv, ok := b.info.Types[inner]; ok && tv.Value != nil {
			if uv, ok := constant.Uint64Val(constant.ToInt(tv.Value)); ok {
				buf := make([]byte, t.Size())
				switch len(buf) {
				case 2:
					binary.LittleEndian.PutUint16(buf[:2], uint16(uv))
				case 4:
					binary.LittleEndian.PutUint32(buf[:4], uint32(uv))
				case 8:
					binary.LittleEndian.PutUint64(buf[:8], uv)
				default:
					return nil, nil, false
				}
				return buf, nil, true
			}
		}
	}

	return nil, nil, false
}

// encodeComposite folds pure-constant array, slice, and struct composite
// literals (including empty []T{}, nested static slices, strings, and
// &CompositeLit tables) directly into static global byte payloads and
// relocations.
func (e *staticInitEncoder) encodeComposite(cl *ast.CompositeLit, dstType gotypes.Type, t Type, topLevel bool) ([]byte, []GlobalReloc, bool) {
	if cl == nil {
		return nil, nil, false
	}
	b := e.b
	switch t.Kind() {
	case TypeVector:
		if len(cl.Elts) == 0 && t.Size() > 0 {
			return make([]byte, t.Size()), nil, true
		}
		return nil, nil, false

	case TypeArray:
		arrU, ok := gotypes.Unalias(dstType).Underlying().(*gotypes.Array)
		if !ok {
			return nil, nil, false
		}
		arrLen := t.ArrayLen()
		elemSz := t.Elem().Size()
		if arrLen < 0 || elemSz < 0 || arrLen*elemSz > 16<<20 {
			return nil, nil, false
		}
		buf := make([]byte, arrLen*elemSz)
		var relocs []GlobalReloc
		elemGoT := arrU.Elem()
		var idx int64
		for _, elt := range cl.Elts {
			valExpr := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				ktv, ok := b.info.Types[kv.Key]
				if !ok || ktv.Value == nil {
					return nil, nil, false
				}
				k, ok := constant.Int64Val(constant.ToInt(ktv.Value))
				if !ok || k < 0 || k >= arrLen {
					return nil, nil, false
				}
				idx = k
				valExpr = kv.Value
			}
			if idx < 0 || idx >= arrLen {
				return nil, nil, false
			}
			eb, er, ok := e.encode(valExpr, elemGoT, false)
			if !ok || int64(len(eb)) != elemSz {
				return nil, nil, false
			}
			off := idx * elemSz
			copy(buf[off:off+elemSz], eb)
			for _, r := range er {
				r.Offset += off
				relocs = append(relocs, r)
			}
			idx++
		}
		return buf, relocs, true

	case TypeSlice:
		slU, ok := gotypes.Unalias(dstType).Underlying().(*gotypes.Slice)
		if !ok {
			return nil, nil, false
		}
		elemGoT := slU.Elem()
		elemT := t.Elem()
		elemSz := elemT.Size()
		ws := b.pkg.WordSize()
		if len(cl.Elts) == 0 {
			// Empty slice literal []T{} must be non-nil (ptr = &$zerobase, len = 0, cap = 0).
			return make([]byte, 3*ws), []GlobalReloc{{Offset: 0, Sym: e.zerobaseSym()}}, true
		}
		if e.disallowFreshMutable {
			return nil, nil, false
		}
		if elemSz <= 0 {
			return nil, nil, false
		}
		var maxLen int64
		var curIdx int64
		for _, elt := range cl.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				ktv, ok := b.info.Types[kv.Key]
				if !ok || ktv.Value == nil {
					return nil, nil, false
				}
				k, ok := constant.Int64Val(constant.ToInt(ktv.Value))
				if !ok || k < 0 {
					return nil, nil, false
				}
				curIdx = k
			}
			if curIdx+1 > maxLen {
				maxLen = curIdx + 1
			}
			curIdx++
		}
		if maxLen <= 0 || maxLen*elemSz > 16<<20 {
			return nil, nil, false
		}
		buf := make([]byte, maxLen*elemSz)
		var relocs []GlobalReloc
		curIdx = 0
		for _, elt := range cl.Elts {
			valExpr := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				ktv := b.info.Types[kv.Key]
				k, _ := constant.Int64Val(constant.ToInt(ktv.Value))
				curIdx = k
				valExpr = kv.Value
			}
			eb, er, ok := e.encode(valExpr, elemGoT, false)
			if !ok || int64(len(eb)) != elemSz {
				return nil, nil, false
			}
			off := curIdx * elemSz
			copy(buf[off:off+elemSz], eb)
			for _, r := range er {
				r.Offset += off
				relocs = append(relocs, r)
			}
			curIdx++
		}
		// Keep legacy raw-bytes top-level slice format when pointer-free and reloc-free;
		// pointer-bearing or reloc-bearing top-level slices use an explicit writable
		// backing global so emitGlobalGCRoots registers their mutable elements.
		if topLevel && !elemT.HasPointers() && len(relocs) == 0 {
			return buf, nil, true
		}
		sym := e.allocSym()
		bg := Global{
			Sym:       sym,
			TypeID:    elemT.ID(),
			ElemCount: maxLen,
			Internal:  true,
			Align:     int32(max(elemT.Align(), 1)),
		}
		bg.SetData(buf)
		bg.SetRelocs(relocs)
		e.pending = append(e.pending, bg)
		hdr := make([]byte, 3*ws)
		e.putWord(hdr[ws:2*ws], uint64(maxLen))
		e.putWord(hdr[2*ws:3*ws], uint64(maxLen))
		return hdr, []GlobalReloc{{Offset: 0, Sym: sym}}, true

	case TypeStruct:
		stU, ok := gotypes.Unalias(dstType).Underlying().(*gotypes.Struct)
		if !ok || stU.NumFields() != t.NumFields() {
			return nil, nil, false
		}
		sz := t.Size()
		if sz < 0 || sz > 16<<20 {
			return nil, nil, false
		}
		buf := make([]byte, sz)
		var relocs []GlobalReloc
		for i, elt := range cl.Elts {
			fi := i
			valExpr := elt
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				id, ok := kv.Key.(*ast.Ident)
				if !ok {
					return nil, nil, false
				}
				fi = -1
				for j := range stU.NumFields() {
					if stU.Field(j).Name() == id.Name {
						fi = j
						break
					}
				}
				if fi < 0 {
					return nil, nil, false
				}
				valExpr = kv.Value
			}
			if fi < 0 || fi >= t.NumFields() {
				return nil, nil, false
			}
			fDesc := t.Field(fi)
			fGoT := stU.Field(fi).Type()
			fType := t.FieldType(fi)
			if fDesc.Name == "_" {
				if !e.isPureBlankFieldExpr(valExpr, fGoT) {
					return nil, nil, false
				}
				continue
			}
			fSz := fType.Size()
			if t.HasHostLayout() && b.pkg.AddrSize() == 2 && (fType.Kind() == TypePointer || fType.Kind() == TypeUnsafePtr) {
				fSz = b.pkg.AddrSize()
			}
			fb, fr, ok := e.encode(valExpr, fGoT, false)
			if ok && int64(len(fb)) == fType.Size() && fSz < fType.Size() {
				fb = fb[:fSz]
				for _, r := range fr {
					if r.Offset < 0 || r.Offset > fSz-b.pkg.AddrSize() {
						ok = false
						break
					}
				}
			}
			if !ok || int64(len(fb)) != fSz || fDesc.Offset+fSz > sz {
				return nil, nil, false
			}
			copy(buf[fDesc.Offset:fDesc.Offset+fSz], fb)
			for _, r := range fr {
				r.Offset += fDesc.Offset
				relocs = append(relocs, r)
			}
		}
		return buf, relocs, true
	}
	return nil, nil, false
}
