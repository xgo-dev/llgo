package lower

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

// Core normalized Wasm signatures always emitted when reflect is linked so
// common zero-arg, Stringer/error/Closer, Reader/Writer, and scalar calls work
// even if invoked exclusively through dynamic adapters.
var wasmCoreMakeFuncSigs = []string{
	"_v",
	"i_v",
	"ii_v",
	"iii_v",
	"iiijj_v",
	"j_j",
	"jj_j",
}

// WasmSigHash computes the canonical FNV-1a 64-bit hash used to sort and
// binary-search normalized Wasm signature keys in runtime.rtWasmSigTable.
func WasmSigHash(sig string) uint64 {
	const (
		offset64 uint64 = 14695981039346656037
		prime64  uint64 = 1099511628211
	)
	h := offset64
	for i := range len(sig) {
		h ^= uint64(sig[i])
		h *= prime64
	}
	return h
}

// emitWasmMakeFuncReturnPatch injects a call right before BlockRet in
// unmodified GOROOT reflect.MakeFunc, reflect.makeMethodValue, and
// reflect.funcLayout on Wasm targets to patch returned closure code pointers
// to the matching normalized Wasm signature adapter and register
// reflect.callReflect / reflect.callMethod / frametype->funcType mappings
// without modifying GOROOT sources.
func (fl *funcLowerer) emitWasmMakeFuncReturnPatch(gb goir.Block) {
	if fl.pl.opts.Target == nil || !fl.pl.opts.Target.IsWasm() {
		return
	}
	if fl.goFn.Sym() == "reflect.funcLayout" {
		if gb.NumControls() < 1 {
			return
		}
		var tParam, rcvrParam ssa.ValueID
		gb0 := fl.goFn.BlockAt(0)
		for vi := range gb0.NumValues() {
			v := gb0.Value(vi)
			if v.Op() != goir.OpParam {
				continue
			}
			switch v.AuxInt() {
			case 0:
				tParam = fl.getVal(v.ID())
			case 1:
				rcvrParam = fl.getVal(v.ID())
			}
		}
		if tParam == ssa.NoValue || rcvrParam == ssa.NoValue {
			return
		}
		frameType := fl.getVal(gb.Control(0))
		callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, "runtime.rtWasmRegisterFuncLayout", frameType, tParam, rcvrParam)
		fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
		return
	}
	if gb.NumControls() != 1 {
		return
	}
	var patchSym, cbSym string
	switch fl.goFn.Sym() {
	case "reflect.MakeFunc":
		patchSym = "runtime.rtWasmPatchMakeFunc"
		cbSym = "reflect.callReflect"
	case "reflect.makeMethodValue":
		patchSym = "runtime.rtWasmPatchMethodValue"
		cbSym = "reflect.callMethod"
	default:
		return
	}
	if fl.pl.facts != nil && !fl.pl.facts.Func(cbSym).Reachable() {
		return
	}
	rv := fl.getVal(gb.Control(0))
	rt := fl.goFn.Sig().Result(0)
	var typPtr, implPtr ssa.ValueID
	if isLargeAggregate(rt) {
		typPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", rv)
		implAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpFieldPtr, fl.tl.ptrT, fl.tl.wordSize, "", rv)
		implPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpLoad, fl.tl.ptrT, fl.tl.addrSize, "", implAddr)
	} else {
		ptrMemT := fl.tl.tm.GoPtrMemT
		typField := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, ptrMemT, 0, "", rv)
		ptrField := fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, ptrMemT, 1, "", rv)
		typPtr, implPtr = typField, ptrField
		if fl.tl.addrSize < fl.tl.wordSize {
			typPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", typField)
			implPtr = fl.lirFn.AddValue(fl.curBlk, lir.OpSelectN, fl.tl.ptrT, 0, "", ptrField)
		}
	}
	cbAddr := fl.lirFn.AddValue(fl.curBlk, lir.OpSymAddr, fl.tl.ptrT, 0, cbSym)
	callID := fl.lirFn.AddValue(fl.curBlk, lir.OpCall, fl.tl.voidT, 0, patchSym, typPtr, implPtr, cbAddr)
	fl.lirFn.Value(callID).AddFlags(lir.FlagNoUnwind)
}

func wasmPtrChar(addrSize int64) byte {
	if addrSize == 8 {
		return 'j'
	}
	return 'i'
}

func flattenLIRTypeToWasm(cgu *lir.CGU, tid lir.TypeID, addrSize int64, out *[]byte) bool {
	if !cgu.ValidTypeID(tid) {
		return false
	}
	t := cgu.Type(tid)
	switch t.Kind() {
	case lir.PhysVoid:
		return true
	case lir.PhysI1, lir.PhysI8, lir.PhysI16, lir.PhysI32:
		*out = append(*out, 'i')
		return true
	case lir.PhysI64:
		*out = append(*out, 'j')
		return true
	case lir.PhysF32:
		*out = append(*out, 'f')
		return true
	case lir.PhysF64:
		*out = append(*out, 'd')
		return true
	case lir.PhysPtr:
		*out = append(*out, wasmPtrChar(addrSize))
		return true
	case lir.PhysArray:
		n := t.ArrayLen()
		if n <= 0 {
			return true
		}
		if n > 256 {
			return false
		}
		elem := t.Elem().ID()
		for range n {
			if !flattenLIRTypeToWasm(cgu, elem, addrSize, out) {
				return false
			}
		}
		return true
	case lir.PhysStruct:
		nf := t.NumFields()
		for i := range nf {
			if !flattenLIRTypeToWasm(cgu, t.FieldID(i), addrSize, out) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func wasmSigKeyFromLIRFuncSig(cgu *lir.CGU, sig lir.FuncSig, addrSize int64) (string, bool) {
	if sig.CallConv != lir.CCGo || sig.Variadic {
		return "", false
	}
	var retLeaves []byte
	for _, rt := range sig.Results {
		if !flattenLIRTypeToWasm(cgu, rt, addrSize, &retLeaves) {
			return "", false
		}
	}
	var params []byte
	var retChar byte = 'v'
	if len(retLeaves) == 1 {
		retChar = retLeaves[0]
	} else if len(retLeaves) >= 2 {
		// LLVM Wasm demotes multi-leaf aggregates/tuples to a hidden leading sret pointer.
		params = append(params, wasmPtrChar(addrSize))
		retChar = 'v'
	}
	for _, p := range sig.Params {
		if p.IsSRet() || p.IsByVal() {
			params = append(params, wasmPtrChar(addrSize))
			continue
		}
		if !flattenLIRTypeToWasm(cgu, p.TypeID, addrSize, &params) {
			return "", false
		}
	}
	if len(params) > 64 {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(params) + 2)
	b.Write(params)
	b.WriteByte('_')
	b.WriteByte(retChar)
	return b.String(), true
}

func wasmSigKeyFromIndirectCall(cgu *lir.CGU, fn *lir.Func, v *lir.Value, addrSize int64) (string, bool) {
	if v.NumArgs() < 1 {
		return "", false
	}
	callSig, hasCallSig := fn.CallSig(v.ID)
	cc := lir.CallConv(v.AuxInt)
	if hasCallSig && callSig.CallConv != lir.CCGo {
		cc = callSig.CallConv
	}
	if cc != lir.CCGo || (hasCallSig && callSig.Variadic) {
		return "", false
	}
	var retLeaves []byte
	if !flattenLIRTypeToWasm(cgu, v.TypeID, addrSize, &retLeaves) {
		return "", false
	}
	var params []byte
	var retChar byte = 'v'
	if len(retLeaves) == 1 {
		retChar = retLeaves[0]
	} else if len(retLeaves) >= 2 {
		params = append(params, wasmPtrChar(addrSize))
		retChar = 'v'
	}
	for i := 1; i < v.NumArgs(); i++ {
		if hasCallSig && i-1 < len(callSig.Params) && (callSig.Params[i-1].IsSRet() || callSig.Params[i-1].IsByVal()) {
			params = append(params, wasmPtrChar(addrSize))
			continue
		}
		if !flattenLIRTypeToWasm(cgu, v.Arg(i).TypeID, addrSize, &params) {
			return "", false
		}
	}
	if len(params) > 64 {
		return "", false
	}
	var b strings.Builder
	b.Grow(len(params) + 2)
	b.Write(params)
	b.WriteByte('_')
	b.WriteByte(retChar)
	return b.String(), true
}

// CollectWasmCallSigs extracts all normalized Wasm CCGo call signatures from
// defined functions and OpCallIndirect sites in cgu so the Wasm MakeFunc
// adapter unit covers direct MakeFunc closures, dynamic interface methods,
// method values, and reflect.Value.Call targets with exact Wasm signatures.
func CollectWasmCallSigs(cgu *lir.CGU, spec *target.Spec) []string {
	if cgu == nil || spec == nil || !spec.IsWasm() {
		return nil
	}
	addrSize := cgu.AddrSize
	seen := make(map[string]struct{})
	for _, fn := range cgu.Funcs {
		if fn == nil || fn.NumBlocks() == 0 {
			continue
		}
		if sk, ok := wasmSigKeyFromLIRFuncSig(cgu, fn.Spec.Sig, addrSize); ok {
			seen[sk] = struct{}{}
		}
		for bi := range fn.NumBlocks() {
			b := fn.Block(ssa.BlockID(bi))
			for vi := range b.NumValues() {
				v := fn.Value(b.ValueID(vi))
				if v.Op != lir.OpCallIndirect {
					continue
				}
				if sk, ok := wasmSigKeyFromIndirectCall(cgu, fn, v, addrSize); ok {
					seen[sk] = struct{}{}
				}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for sk := range seen {
		out = append(out, sk)
	}
	slices.Sort(out)
	return out
}

func isValidWasmSigKey(sig string) bool {
	us := strings.IndexByte(sig, '_')
	if us < 0 || us+2 != len(sig) {
		return false
	}
	for i := range us {
		switch sig[i] {
		case 'i', 'j', 'f', 'd':
		default:
			return false
		}
	}
	switch sig[us+1] {
	case 'v', 'i', 'j', 'f', 'd':
		return true
	default:
		return false
	}
}

type wasmSigEntryMeta struct {
	sig    string
	hash   uint64
	sigSym string
	mfSym  string
	mvSym  string
	rcSym  string
}

type wasmAdapterTypes struct {
	voidT lir.TypeID
	i1T   lir.TypeID
	i8T   lir.TypeID
	i32T  lir.TypeID
	i64T  lir.TypeID
	f32T  lir.TypeID
	f64T  lir.TypeID
	ptrT  lir.TypeID
}

func (t wasmAdapterTypes) forChar(ch byte) (lir.TypeID, error) {
	switch ch {
	case 'v':
		return t.voidT, nil
	case 'i':
		return t.i32T, nil
	case 'j':
		return t.i64T, nil
	case 'f':
		return t.f32T, nil
	case 'd':
		return t.f64T, nil
	default:
		return 0, fmt.Errorf("lower: invalid wasm sig type char %q", ch)
	}
}

func wasmPackScalarToI64(fn *lir.Func, b ssa.BlockID, t wasmAdapterTypes, ch byte, v ssa.ValueID) ssa.ValueID {
	switch ch {
	case 'i':
		return fn.AddValue(b, lir.OpZExt, t.i64T, 0, "", v)
	case 'j':
		return v
	case 'f':
		bits := fn.AddValue(b, lir.OpBitCast, t.i32T, 0, "", v)
		return fn.AddValue(b, lir.OpZExt, t.i64T, 0, "", bits)
	case 'd':
		return fn.AddValue(b, lir.OpBitCast, t.i64T, 0, "", v)
	default:
		return v
	}
}

func wasmUnpackI64ToScalar(fn *lir.Func, b ssa.BlockID, t wasmAdapterTypes, ch byte, v ssa.ValueID) ssa.ValueID {
	switch ch {
	case 'i':
		return fn.AddValue(b, lir.OpTrunc, t.i32T, 0, "", v)
	case 'j':
		return v
	case 'f':
		bits := fn.AddValue(b, lir.OpTrunc, t.i32T, 0, "", v)
		return fn.AddValue(b, lir.OpBitCast, t.f32T, 0, "", bits)
	case 'd':
		return fn.AddValue(b, lir.OpBitCast, t.f64T, 0, "", v)
	default:
		return v
	}
}

func emitWasmMakeFuncAdapter(cgu *lir.CGU, t wasmAdapterTypes, sym, sig string, isMethod bool) error {
	us := strings.IndexByte(sig, '_')
	paramChars := sig[:us]
	retChar := sig[us+1]
	retT, err := t.forChar(retChar)
	if err != nil {
		return err
	}
	params := make([]lir.ParamSpec, len(paramChars))
	for i := range len(paramChars) {
		pt, err := t.forChar(paramChars[i])
		if err != nil {
			return err
		}
		params[i] = lir.ParamSpec{TypeID: pt}
	}
	var results []lir.TypeID
	if retChar != 'v' {
		results = []lir.TypeID{retT}
	}
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     sym,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params:   params,
			Results:  results,
		},
	})
	b0 := fn.AddBlock()
	ctx := fn.AddValue(b0, lir.OpCall, t.ptrT, 0, "runtime.getClosureCtx")
	fn.Value(ctx).AddFlags(lir.FlagNoUnwind)

	retBuf := fn.AddValue(b0, lir.OpStackAlloc, t.ptrT, 8, "rawRet")
	fn.Value(retBuf).AddFlags(lir.EncodeAlignFlag(8))
	z64 := fn.AddValue(b0, lir.OpConstInt, t.i64T, 0, "")
	_ = fn.AddValue(b0, lir.OpStore, t.voidT, 8, "", retBuf, z64)

	var argsBuf ssa.ValueID
	if len(paramChars) > 0 {
		argsBuf = fn.AddValue(b0, lir.OpStackAlloc, t.ptrT, int64(len(paramChars)*8), "rawArgs")
		fn.Value(argsBuf).AddFlags(lir.EncodeAlignFlag(8))
		for i := range len(paramChars) {
			pv := fn.AddValue(b0, lir.OpParam, params[i].TypeID, int64(i), "")
			v64 := wasmPackScalarToI64(fn, b0, t, paramChars[i], pv)
			slot := argsBuf
			if i > 0 {
				slot = fn.AddValue(b0, lir.OpFieldPtr, t.ptrT, int64(i*8), "", argsBuf)
			}
			_ = fn.AddValue(b0, lir.OpStore, t.voidT, 8, "", slot, v64)
		}
	} else {
		argsBuf = fn.AddValue(b0, lir.OpConstNull, t.ptrT, 0, "")
	}
	nArgs := fn.AddValue(b0, lir.OpConstInt, t.i32T, int64(len(paramChars)), "")
	mVal := int64(0)
	if isMethod {
		mVal = 1
	}
	isM := fn.AddValue(b0, lir.OpConstInt, t.i1T, mVal, "")
	_ = fn.AddValue(b0, lir.OpCall, t.voidT, 0, "runtime.rtWasmMakeFuncCall", ctx, argsBuf, nArgs, retBuf, isM)

	if retChar == 'v' {
		fn.SetBlock(b0, lir.BlockRet, nil, nil)
		return nil
	}
	r64 := fn.AddValue(b0, lir.OpLoad, t.i64T, 8, "", retBuf)
	rv := wasmUnpackI64ToScalar(fn, b0, t, retChar, r64)
	fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{rv}, nil)
	return nil
}

func emitWasmReflectCallInvoker(cgu *lir.CGU, t wasmAdapterTypes, sym, sig string) error {
	us := strings.IndexByte(sig, '_')
	paramChars := sig[:us]
	retChar := sig[us+1]
	retT, err := t.forChar(retChar)
	if err != nil {
		return err
	}
	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     sym,
		Linkage: lir.LinkInternal,
		Vis:     lir.VisHidden,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params: []lir.ParamSpec{
				{TypeID: t.ptrT},
				{TypeID: t.ptrT},
				{TypeID: t.ptrT},
				{TypeID: t.ptrT},
			},
		},
	})
	b0 := fn.AddBlock()
	codePtr := fn.AddValue(b0, lir.OpParam, t.ptrT, 0, "codePtr")
	ctx := fn.AddValue(b0, lir.OpParam, t.ptrT, 1, "ctx")
	rawArgs := fn.AddValue(b0, lir.OpParam, t.ptrT, 2, "rawArgs")
	rawRet := fn.AddValue(b0, lir.OpParam, t.ptrT, 3, "rawRet")

	setCtx := fn.AddValue(b0, lir.OpCall, t.voidT, 0, "runtime.setClosureCtx", ctx)
	fn.Value(setCtx).AddFlags(lir.FlagNoUnwind)

	callArgs := make([]ssa.ValueID, 0, 1+len(paramChars))
	callArgs = append(callArgs, codePtr)
	for i := range len(paramChars) {
		slot := rawArgs
		if i > 0 {
			slot = fn.AddValue(b0, lir.OpFieldPtr, t.ptrT, int64(i*8), "", rawArgs)
		}
		v64 := fn.AddValue(b0, lir.OpLoad, t.i64T, 8, "", slot)
		callArgs = append(callArgs, wasmUnpackI64ToScalar(fn, b0, t, paramChars[i], v64))
	}
	res := fn.AddValue(b0, lir.OpCallIndirect, retT, int64(lir.CCGo), "", callArgs...)
	if retChar != 'v' {
		r64 := wasmPackScalarToI64(fn, b0, t, retChar, res)
		_ = fn.AddValue(b0, lir.OpStore, t.voidT, 8, "", rawRet, r64)
	}
	fn.SetBlock(b0, lir.BlockRet, nil, nil)
	return nil
}

// BuildWasmMakeFuncCGU synthesizes the frozen Wasm MakeFunc / methodValue /
// reflectcall normalized-signature adapter unit plus its sorted lookup table
// and strong runtime table accessors (`runtime.rtWasmSigTablePtr` /
// `runtime.rtWasmSigTableLen`).
func BuildWasmMakeFuncCGU(spec *target.Spec, sigs []string) (*lir.CGU, error) {
	if spec == nil || !spec.IsWasm() {
		return nil, fmt.Errorf("lower: BuildWasmMakeFuncCGU requires wasm target")
	}
	uniq := make(map[string]struct{}, len(sigs)+len(wasmCoreMakeFuncSigs))
	for _, s := range wasmCoreMakeFuncSigs {
		uniq[s] = struct{}{}
	}
	for _, s := range sigs {
		if isValidWasmSigKey(s) {
			uniq[s] = struct{}{}
		}
	}
	entries := make([]wasmSigEntryMeta, 0, len(uniq))
	for s := range uniq {
		entries = append(entries, wasmSigEntryMeta{
			sig:  s,
			hash: WasmSigHash(s),
		})
	}
	slices.SortFunc(entries, func(a, b wasmSigEntryMeta) int {
		return cmp.Or(cmp.Compare(a.hash, b.hash), cmp.Compare(a.sig, b.sig))
	})

	addrSize := spec.PtrSize()
	cgu := lir.NewCGU("llgo.wasm.makefunc", addrSize)
	t := wasmAdapterTypes{
		voidT: cgu.AddType(lir.PhysVoid, 0, 1),
		i1T:   cgu.AddType(lir.PhysI1, 1, 1),
		i8T:   cgu.AddType(lir.PhysI8, 1, 1),
		i32T:  cgu.AddType(lir.PhysI32, 4, 4),
		i64T:  cgu.AddType(lir.PhysI64, 8, 8),
		f32T:  cgu.AddType(lir.PhysF32, 4, 4),
		f64T:  cgu.AddType(lir.PhysF64, 8, 8),
		ptrT:  cgu.AddType(lir.PhysPtr, addrSize, addrSize),
	}

	// Declare runtime bridge helpers called by generated adapters.
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.getClosureCtx",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Results: []lir.TypeID{t.ptrT}},
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.setClosureCtx",
		Linkage: lir.LinkExternal,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Params: []lir.ParamSpec{{TypeID: t.ptrT}}},
	})
	cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.rtWasmMakeFuncCall",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params: []lir.ParamSpec{
				{TypeID: t.ptrT},
				{TypeID: t.ptrT},
				{TypeID: t.i32T},
				{TypeID: t.ptrT},
				{TypeID: t.i1T},
			},
		},
	})

	const entryBytes = 48 // {hash u64, sigPtr GoPtr8, sigLen u64, mfAddr GoPtr8, mvAddr GoPtr8, rcAddr GoPtr8}
	tableData := make([]byte, len(entries)*entryBytes)
	tableRelocs := make([]lir.Reloc, 0, len(entries)*4)

	for i := range entries {
		e := &entries[i]
		e.sigSym = fmt.Sprintf("__llgo.wasm.sig.%d", i)
		e.mfSym = "__llgo.wasm.mf." + e.sig
		e.mvSym = "__llgo.wasm.mv." + e.sig
		e.rcSym = "__llgo.wasm.rc." + e.sig

		sigArrT := cgu.AddArrayType(t.i8T, int64(len(e.sig)))
		cgu.Globals = append(cgu.Globals, lir.Global{
			Sym:         e.sigSym,
			TypeID:      sigArrT,
			Linkage:     lir.LinkPrivate,
			Const:       true,
			UnnamedAddr: true,
			Align:       1,
			Data:        []byte(e.sig),
		})
		if err := emitWasmMakeFuncAdapter(cgu, t, e.mfSym, e.sig, false); err != nil {
			return nil, err
		}
		if err := emitWasmMakeFuncAdapter(cgu, t, e.mvSym, e.sig, true); err != nil {
			return nil, err
		}
		if err := emitWasmReflectCallInvoker(cgu, t, e.rcSym, e.sig); err != nil {
			return nil, err
		}

		base := int64(i * entryBytes)
		binary.LittleEndian.PutUint64(tableData[base:base+8], e.hash)
		tableRelocs = append(tableRelocs, lir.Reloc{Offset: base + 8, Sym: e.sigSym, Kind: 1})
		binary.LittleEndian.PutUint64(tableData[base+16:base+24], uint64(len(e.sig)))
		tableRelocs = append(tableRelocs, lir.Reloc{Offset: base + 24, Sym: e.mfSym, Kind: 1})
		tableRelocs = append(tableRelocs, lir.Reloc{Offset: base + 32, Sym: e.mvSym, Kind: 1})
		tableRelocs = append(tableRelocs, lir.Reloc{Offset: base + 40, Sym: e.rcSym, Kind: 1})
	}

	tblArrT := cgu.AddArrayType(t.i8T, int64(len(tableData)))
	cgu.Globals = append(cgu.Globals, lir.Global{
		Sym:     "__llgo.wasm.sigTable",
		TypeID:  tblArrT,
		Linkage: lir.LinkPrivate,
		Const:   true,
		Align:   8,
		Data:    tableData,
		Relocs:  tableRelocs,
	})

	// Strong overrides for weak defaults in runtime/wasm_reflect.go.
	fnPtr := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.rtWasmSigTablePtr",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Results: []lir.TypeID{t.ptrT}},
	})
	bp := fnPtr.AddBlock()
	tblAddr := fnPtr.AddValue(bp, lir.OpSymAddr, t.ptrT, 0, "__llgo.wasm.sigTable")
	fnPtr.SetBlock(bp, lir.BlockRet, []ssa.ValueID{tblAddr}, nil)

	fnLen := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.rtWasmSigTableLen",
		Linkage: lir.LinkExternal,
		Attr:    lir.AttrNoUnwind,
		Sig:     lir.FuncSig{CallConv: lir.CCGo, Results: []lir.TypeID{t.i32T}},
	})
	bl := fnLen.AddBlock()
	tblLen := fnLen.AddValue(bl, lir.OpConstInt, t.i32T, int64(len(entries)), "")
	fnLen.SetBlock(bl, lir.BlockRet, []ssa.ValueID{tblLen}, nil)

	if err := cgu.VerifyAndFreeze(); err != nil {
		return nil, fmt.Errorf("lower: verify llgo.wasm.makefunc CGU: %w", err)
	}
	return cgu, nil
}
