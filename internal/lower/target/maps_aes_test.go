package targetlower

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func newTestEmitter(t *testing.T, spec *target.Spec, goFnSym string) (*Emitter, *lir.CGU, *lir.Func, ssa.BlockID) {
	t.Helper()
	wordSize := spec.WordSize()
	addrSize := spec.PtrSize()
	cgu := lir.NewCGU("internal/runtime/maps", addrSize)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i16T := cgu.AddType(lir.PhysI16, 2, 2)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	wordT := i64T
	if wordSize == 4 {
		wordT = i32T
	}
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)

	var v16i8T, v8i16T, v4i32T, v2i64T, u64PairT lir.TypeID

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     goFnSym,
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			CallConv: lir.CCGo,
			Params: []lir.ParamSpec{
				{TypeID: ptrT},
				{TypeID: i64T},
				{TypeID: i64T},
				{TypeID: i32T},
				{TypeID: i32T},
			},
			Results: []lir.TypeID{i64T},
		},
	})
	b0 := fn.AddBlock()

	e := &Emitter{
		Target:    spec,
		PkgPath:   "internal/runtime/maps",
		WordSize:  wordSize,
		AddrSize:  addrSize,
		GoFnSym:   goFnSym,
		CGU:       cgu,
		SeenFuncs: map[string]bool{goFnSym: true},
		LIRFn:     fn,
		CurBlk:    b0,
		I1T:       i1T,
		I8T:       i8T,
		I16T:      i16T,
		I32T:      i32T,
		I64T:      i64T,
		WordT:     wordT,
		PtrT:      ptrT,
		F32T:      f32T,
		F64T:      f64T,
		V16I8: func() lir.TypeID {
			if v16i8T == 0 {
				v16i8T = cgu.AddVecType(i8T, 16)
			}
			return v16i8T
		},
		V8I16: func() lir.TypeID {
			if v8i16T == 0 {
				v8i16T = cgu.AddVecType(i16T, 8)
			}
			return v8i16T
		},
		V4I32: func() lir.TypeID {
			if v4i32T == 0 {
				v4i32T = cgu.AddVecType(i32T, 4)
			}
			return v4i32T
		},
		V2I64: func() lir.TypeID {
			if v2i64T == 0 {
				v2i64T = cgu.AddVecType(i64T, 2)
			}
			return v2i64T
		},
		U64Pair: func() lir.TypeID {
			if u64PairT == 0 {
				u64PairT = cgu.AddStructType(16, 8, false, i64T, i64T)
			}
			return u64PairT
		},
	}
	return e, cgu, fn, b0
}

func makeGoIRCallVal(t *testing.T, wordSize, addrSize int64, sym string, paramKinds, retKinds []goir.TypeKind) (goir.Value, []ssa.ValueID) {
	t.Helper()
	pkg := goir.NewPackage("example.com/test", wordSize, addrSize)
	pTypes := make([]goir.TypeID, len(paramKinds))
	for i, k := range paramKinds {
		pTypes[i] = pkg.AddBasicType(k)
	}
	rTypes := make([]goir.TypeID, len(retKinds))
	for i, k := range retKinds {
		rTypes[i] = pkg.AddBasicType(k)
	}
	sig := pkg.AddFuncType(pTypes, rTypes, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/test.Caller", sig)
	b := fb.NewBlock()
	args := make([]ssa.ValueID, len(pTypes))
	for i := range pTypes {
		args[i] = fb.Param(i)
	}
	callSym := pkg.AddSymbol(sym)
	res, _ := b.AddCall(fb.InitMem(), callSym, rTypes, args...)
	var retArgs []ssa.ValueID
	for _, r := range res {
		retArgs = append(retArgs, r.ID())
	}
	b.Set(goir.Ret(retArgs...))
	fn := pkg.AddFunc(fb)
	var callVal goir.Value
	for vi := range fn.BlockAt(0).NumValues() {
		v := fn.BlockAt(0).Value(vi)
		if v.Op() == goir.OpCall {
			callVal = v
			break
		}
	}
	if !callVal.Valid() {
		t.Fatalf("missing OpCall for %s", sym)
	}
	return callVal, args
}

func TestTargetHelpersAndFeatureDedup(t *testing.T) {
	darwinARM64, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxAMD64, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	linuxAMD64AES := *linuxAMD64
	linuxAMD64AES.Features = "+sse4.2, +aes"

	if (&Emitter{}).targetAlwaysHasAES() {
		t.Fatal("nil target must not report always-has-AES")
	}
	if !(&Emitter{Target: darwinARM64}).targetAlwaysHasAES() {
		t.Fatal("darwin/arm64 must report always-has-AES")
	}
	if (&Emitter{Target: linuxAMD64}).targetAlwaysHasAES() {
		t.Fatal("baseline linux/amd64 must not report always-has-AES")
	}
	if !(&Emitter{Target: &linuxAMD64AES}).targetAlwaysHasAES() {
		t.Fatal("explicit +aes feature must report always-has-AES")
	}
	if !IsAMD64(linuxAMD64) || IsAMD64(darwinARM64) || IsAMD64(nil) {
		t.Fatal("IsAMD64 mismatch")
	}

	e, _, fn, _ := newTestEmitter(t, linuxAMD64, "example.com/test.F")
	e.addTargetFeature("+aes")
	e.addTargetFeature("+aes") // duplicate ignored
	e.addTargetFeature("+sse4.2")
	if got := fn.Spec.Platform.TargetFeatures; got != "+aes,+sse4.2" {
		t.Fatalf("TargetFeatures = %q, want +aes,+sse4.2", got)
	}
}

func TestLowerMapsAES64And32AcrossTargets(t *testing.T) {
	darwinARM64, _ := target.Resolve("darwin", "arm64", "")
	linuxARM64, _ := target.Resolve("linux", "arm64", "")
	linuxAMD64, _ := target.Resolve("linux", "amd64", "")
	linuxAMD64AES := *linuxAMD64
	linuxAMD64AES.Features = "+aes"

	cases := []struct {
		name         string
		spec         *target.Spec
		sym          string
		argKinds     []goir.TypeKind
		wantInline   bool
		wantHelper   string
		wantFeat     string
		wantIntrPart string
	}{
		{
			name:       "darwin_arm64_hash64_inline",
			spec:       darwinARM64,
			sym:        "internal/runtime/maps.memHash64AES",
			argKinds:   []goir.TypeKind{goir.TypeUint64, goir.TypeUint64},
			wantInline: true,
			wantFeat:   "+aes",
		},
		{
			name:       "linux_arm64_hash64_helper",
			spec:       linuxARM64,
			sym:        "internal/runtime/maps.memHash64AES",
			argKinds:   []goir.TypeKind{goir.TypeUint64, goir.TypeUint64},
			wantHelper: "internal/runtime/maps.$memHash64AES_hw",
		},
		{
			name:       "linux_amd64_aes_hash64_inline",
			spec:       &linuxAMD64AES,
			sym:        "internal/runtime/maps.memHash64AES",
			argKinds:   []goir.TypeKind{goir.TypeUint64, goir.TypeUint64},
			wantInline: true,
			wantFeat:   "+aes",
		},
		{
			name:       "linux_amd64_baseline_hash64_helper",
			spec:       linuxAMD64,
			sym:        "internal/runtime/maps.memHash64AES",
			argKinds:   []goir.TypeKind{goir.TypeUint64, goir.TypeUint64},
			wantHelper: "internal/runtime/maps.$memHash64AES_hw",
		},
		{
			name:       "darwin_arm64_hash32_inline",
			spec:       darwinARM64,
			sym:        "internal/runtime/maps.memHash32AES",
			argKinds:   []goir.TypeKind{goir.TypeUint32, goir.TypeUint64},
			wantInline: true,
			wantFeat:   "+aes",
		},
		{
			name:       "linux_arm64_hash32_helper",
			spec:       linuxARM64,
			sym:        "internal/runtime/maps.memHash32AES",
			argKinds:   []goir.TypeKind{goir.TypeUint32, goir.TypeUint64},
			wantHelper: "internal/runtime/maps.$memHash64AES_hw",
		},
		{
			name:       "linux_amd64_aes_hash32_inline",
			spec:       &linuxAMD64AES,
			sym:        "internal/runtime/maps.memHash32AES",
			argKinds:   []goir.TypeKind{goir.TypeUint32, goir.TypeUint64},
			wantInline: true,
			wantFeat:   "+aes",
		},
		{
			name:       "linux_amd64_baseline_hash32_helper",
			spec:       linuxAMD64,
			sym:        "internal/runtime/maps.memHash32AES",
			argKinds:   []goir.TypeKind{goir.TypeUint32, goir.TypeUint64},
			wantHelper: "internal/runtime/maps.$memHash64AES_hw",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, cgu, fn, b0 := newTestEmitter(t, tc.spec, "runtime.mapaccess1_fast64")
			pK64 := fn.AddValue(b0, lir.OpParam, e.I64T, 1, "k")
			pSeed := fn.AddValue(b0, lir.OpParam, e.I64T, 2, "seed")
			pK32 := fn.AddValue(b0, lir.OpParam, e.I32T, 3, "k32")

			callVal, goArgs := makeGoIRCallVal(t, 8, 8, tc.sym, tc.argKinds, []goir.TypeKind{goir.TypeUint64})
			argMap := map[ssa.ValueID]ssa.ValueID{
				goArgs[1]: pSeed,
			}
			if tc.argKinds[0] == goir.TypeUint32 {
				argMap[goArgs[0]] = pK32
			} else {
				argMap[goArgs[0]] = pK64
			}
			var bound ssa.ValueID
			e.GetVal = func(id ssa.ValueID) ssa.ValueID { return argMap[id] }
			e.Bind = func(_ goir.Value, id ssa.ValueID) { bound = id }

			if !e.TryLowerStdIntrinsic(callVal, tc.sym) {
				t.Fatalf("TryLowerStdIntrinsic(%s) returned false", tc.sym)
			}
			// Second call in helper mode verifies SeenFuncs reuse without duplicate helper.
			if tc.wantHelper != "" {
				if !e.TryLowerStdIntrinsic(callVal, tc.sym) {
					t.Fatalf("second TryLowerStdIntrinsic(%s) returned false", tc.sym)
				}
			}
			fn.SetBlock(e.CurBlk, lir.BlockRet, []ssa.ValueID{bound}, nil)
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			if tc.wantInline {
				if fn.Spec.Platform.TargetFeatures != tc.wantFeat {
					t.Fatalf("TargetFeatures = %q, want %q", fn.Spec.Platform.TargetFeatures, tc.wantFeat)
				}
			}
			if tc.wantHelper != "" {
				hf := cgu.Func(tc.wantHelper)
				if hf == nil {
					t.Fatalf("missing helper %s", tc.wantHelper)
				}
				if hf.Spec.Platform.TargetFeatures != "+aes" || !hf.Spec.HasAttr(lir.AttrNoInline) {
					t.Fatalf("helper %s missing +aes or noinline: %+v", tc.wantHelper, hf.Spec)
				}
				if fn.Spec.Platform.TargetFeatures != "" {
					t.Fatalf("caller must not inherit +aes in helper mode, got %q", fn.Spec.Platform.TargetFeatures)
				}
			}
		})
	}
}

func TestLowerMapsAESFastStrAndGuards(t *testing.T) {
	darwinARM64, _ := target.Resolve("darwin", "arm64", "")
	linuxARM64, _ := target.Resolve("linux", "arm64", "")
	linuxAMD64, _ := target.Resolve("linux", "amd64", "")
	linux386, _ := target.Resolve("linux", "386", "")

	// 1. Inline faststr body on darwin/arm64 + helper on linux/arm64.
	for _, tc := range []struct {
		name       string
		spec       *target.Spec
		callerSym  string
		wantInline bool
	}{
		{"darwin_arm64_inline", darwinARM64, "runtime.mapaccess1_faststr", true},
		{"linux_arm64_helper", linuxARM64, "(*internal/runtime/maps.Map).getWithoutKeySmallFastStr", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, cgu, fn, b0 := newTestEmitter(t, tc.spec, tc.callerSym)
			pPtr := fn.AddValue(b0, lir.OpParam, e.PtrT, 0, "p")
			pSeed := fn.AddValue(b0, lir.OpParam, e.I64T, 1, "seed")
			pSize := fn.AddValue(b0, lir.OpParam, e.I64T, 2, "size")

			callVal, goArgs := makeGoIRCallVal(t, 8, 8, "internal/runtime/maps.memHashAES",
				[]goir.TypeKind{goir.TypeUnsafePtr, goir.TypeUint64, goir.TypeUint64},
				[]goir.TypeKind{goir.TypeUint64})
			argMap := map[ssa.ValueID]ssa.ValueID{
				goArgs[0]: pPtr,
				goArgs[1]: pSeed,
				goArgs[2]: pSize,
			}
			var bound ssa.ValueID
			e.GetVal = func(id ssa.ValueID) ssa.ValueID { return argMap[id] }
			e.Bind = func(_ goir.Value, id ssa.ValueID) { bound = id }

			if !e.TryLowerStdIntrinsic(callVal, "internal/runtime/maps.memHashAES") {
				t.Fatal("expected memHashAES lowering to succeed")
			}
			if !tc.wantInline {
				// Second call exercises SeenFuncs reuse on helper path.
				if !e.TryLowerStdIntrinsic(callVal, "internal/runtime/maps.memHashAES") {
					t.Fatal("expected second memHashAES helper call to succeed")
				}
			}
			fn.SetBlock(e.CurBlk, lir.BlockRet, []ssa.ValueID{bound}, nil)
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
			if tc.wantInline && fn.NumBlocks() < 10 {
				t.Fatalf("expected multi-block inline faststr body, got %d blocks", fn.NumBlocks())
			}
			if !tc.wantInline && cgu.Func("internal/runtime/maps.$memHashAES_fast_hw") == nil {
				t.Fatal("expected $memHashAES_fast_hw helper on linux/arm64")
			}
		})
	}

	// 2. Guard rejections: 32-bit target, disallowed caller, non-arm64 memHashAES,
	//    wrong arg count, wrong arg type, and self-recursion.
	e32, _, _, _ := newTestEmitter(t, linux386, "runtime.mapaccess1_fast64")
	call64, goArgs64 := makeGoIRCallVal(t, 8, 8, "internal/runtime/maps.memHash64AES",
		[]goir.TypeKind{goir.TypeUint64, goir.TypeUint64}, []goir.TypeKind{goir.TypeUint64})
	if e32.TryLowerStdIntrinsic(call64, "internal/runtime/maps.memHash64AES") {
		t.Fatal("32-bit target must reject memHash64AES")
	}

	eDisallowed, _, fnD, bD := newTestEmitter(t, darwinARM64, "example.com/other.Fn")
	pPtr := fnD.AddValue(bD, lir.OpParam, eDisallowed.PtrT, 0, "p")
	pSeed := fnD.AddValue(bD, lir.OpParam, eDisallowed.I64T, 1, "seed")
	pSize := fnD.AddValue(bD, lir.OpParam, eDisallowed.I64T, 2, "size")
	p32 := fnD.AddValue(bD, lir.OpParam, eDisallowed.I32T, 3, "i32")

	callStr, goArgsStr := makeGoIRCallVal(t, 8, 8, "internal/runtime/maps.memHashAES",
		[]goir.TypeKind{goir.TypeUnsafePtr, goir.TypeUint64, goir.TypeUint64}, []goir.TypeKind{goir.TypeUint64})
	eDisallowed.GetVal = func(id ssa.ValueID) ssa.ValueID {
		switch id {
		case goArgsStr[0]:
			return pPtr
		case goArgsStr[1]:
			return pSeed
		case goArgsStr[2]:
			return pSize
		default:
			return p32
		}
	}
	if eDisallowed.TryLowerStdIntrinsic(callStr, "internal/runtime/maps.memHashAES") {
		t.Fatal("disallowed caller must not inline memHashAES")
	}

	eAMD64, _, _, _ := newTestEmitter(t, linuxAMD64, "runtime.mapaccess1_faststr")
	if eAMD64.TryLowerStdIntrinsic(callStr, "internal/runtime/maps.memHashAES") {
		t.Fatal("amd64 must not emit arm64 faststr memHashAES")
	}

	// Wrong arg types on memHash64AES, memHash32AES, memHashAES.
	eBadType, _, fnB, bB := newTestEmitter(t, darwinARM64, "runtime.mapaccess1_faststr")
	bI32 := fnB.AddValue(bB, lir.OpParam, eBadType.I32T, 3, "bad")
	eBadType.GetVal = func(_ ssa.ValueID) ssa.ValueID { return bI32 }
	if eBadType.TryLowerStdIntrinsic(call64, "internal/runtime/maps.memHash64AES") {
		t.Fatal("wrong arg type must reject memHash64AES")
	}
	call32, _ := makeGoIRCallVal(t, 8, 8, "internal/runtime/maps.memHash32AES",
		[]goir.TypeKind{goir.TypeUint32, goir.TypeUint64}, []goir.TypeKind{goir.TypeUint64})
	if eBadType.TryLowerStdIntrinsic(call32, "internal/runtime/maps.memHash32AES") {
		t.Fatal("wrong arg type must reject memHash32AES")
	}
	if eBadType.TryLowerStdIntrinsic(callStr, "internal/runtime/maps.memHashAES") {
		t.Fatal("wrong arg type must reject memHashAES")
	}

	// Wrong arg counts.
	call1Arg, _ := makeGoIRCallVal(t, 8, 8, "internal/runtime/maps.memHash64AES",
		[]goir.TypeKind{goir.TypeUint64}, []goir.TypeKind{goir.TypeUint64})
	if eBadType.TryLowerStdIntrinsic(call1Arg, "internal/runtime/maps.memHash64AES") {
		t.Fatal("1-arg call must reject memHash64AES")
	}
	if eBadType.TryLowerStdIntrinsic(call1Arg, "internal/runtime/maps.memHash32AES") {
		t.Fatal("1-arg call must reject memHash32AES")
	}
	if eBadType.TryLowerStdIntrinsic(call1Arg, "internal/runtime/maps.memHashAES") {
		t.Fatal("1-arg call must reject memHashAES")
	}

	// Unsupported 64-bit arch (wasm64) returns false cleanly.
	wasm64, err := target.Resolve("wasip1", "wasm", "")
	if err == nil {
		wSpec := *wasm64
		wSpec.GOARCH = "riscv64"
		eOther, _, fnO, bO := newTestEmitter(t, &wSpec, "runtime.mapaccess1_fast64")
		eOther.WordSize, eOther.AddrSize = 8, 8
		o64 := fnO.AddValue(bO, lir.OpParam, eOther.I64T, 1, "k")
		o32 := fnO.AddValue(bO, lir.OpParam, eOther.I32T, 3, "k32")
		eOther.GetVal = func(id ssa.ValueID) ssa.ValueID {
			if id == goArgs64[0] || id == goArgs64[1] {
				return o64
			}
			return o32
		}
		if eOther.TryLowerStdIntrinsic(call64, "internal/runtime/maps.memHash64AES") {
			t.Fatal("unsupported arch must reject memHash64AES")
		}
		eOther.GetVal = func(id ssa.ValueID) ssa.ValueID {
			if id == call32.ArgID(0) {
				return o32
			}
			return o64
		}
		if eOther.TryLowerStdIntrinsic(call32, "internal/runtime/maps.memHash32AES") {
			t.Fatal("unsupported arch must reject memHash32AES")
		}
	}
}

func TestLowerUMulFullIntrinsics(t *testing.T) {
	darwinARM64, _ := target.Resolve("darwin", "arm64", "")
	linux386, _ := target.Resolve("linux", "386", "")

	for _, tc := range []struct {
		name     string
		spec     *target.Spec
		sym      string
		kind     goir.TypeKind
		wantPair bool
	}{
		{"mul64", darwinARM64, "math/bits.Mul64", goir.TypeUint64, true},
		{"mul32", darwinARM64, "math/bits.Mul32", goir.TypeUint32, false},
		{"mul_word64", darwinARM64, "math/bits.Mul", goir.TypeUint, true},
		{"mul_word32", linux386, "math/bits.Mul", goir.TypeUint, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, cgu, fn, b0 := newTestEmitter(t, tc.spec, "example.com/test.Mul")
			var px, py ssa.ValueID
			if tc.wantPair {
				px = fn.AddValue(b0, lir.OpParam, e.I64T, 1, "x")
				py = fn.AddValue(b0, lir.OpParam, e.I64T, 2, "y")
			} else {
				px = fn.AddValue(b0, lir.OpParam, e.I32T, 3, "x")
				py = fn.AddValue(b0, lir.OpParam, e.I32T, 4, "y")
			}
			callVal, goArgs := makeGoIRCallVal(t, tc.spec.WordSize(), tc.spec.PtrSize(),
				tc.sym, []goir.TypeKind{tc.kind, tc.kind}, []goir.TypeKind{tc.kind, tc.kind})
			var tuple []ssa.ValueID
			e.GetVal = func(id ssa.ValueID) ssa.ValueID {
				if id == goArgs[0] {
					return px
				}
				return py
			}
			e.DataResultType = func(v goir.Value) []goir.Type {
				return []goir.Type{v.Arg(0).Type(), v.Arg(1).Type()}
			}
			e.BindTuple = func(_ goir.Value, vals []ssa.ValueID) { tuple = vals }

			if !e.TryLowerStdIntrinsic(callVal, tc.sym) {
				t.Fatalf("TryLowerStdIntrinsic(%s) returned false", tc.sym)
			}
			if len(tuple) != 2 {
				t.Fatalf("expected 2 tuple results, got %d", len(tuple))
			}
			retVal := tuple[0]
			if !tc.wantPair {
				retVal = fn.AddValue(b0, lir.OpZExt, e.I64T, 0, "", retVal)
			}
			fn.SetBlock(b0, lir.BlockRet, []ssa.ValueID{retVal}, nil)
			if err := cgu.Verify(); err != nil {
				t.Fatalf("cgu.Verify: %v", err)
			}
		})
	}

	// Negative guards for emitUMulFull.
	e, _, fn, b0 := newTestEmitter(t, darwinARM64, "example.com/test.MulGuard")
	px64 := fn.AddValue(b0, lir.OpParam, e.I64T, 1, "x")
	px32 := fn.AddValue(b0, lir.OpParam, e.I32T, 3, "x32")
	callSingle, _ := makeGoIRCallVal(t, 8, 8, "math/bits.Mul64",
		[]goir.TypeKind{goir.TypeUint64, goir.TypeUint64}, []goir.TypeKind{goir.TypeUint64})
	e.DataResultType = func(v goir.Value) []goir.Type { return []goir.Type{v.Arg(0).Type()} }
	if e.emitUMulFull(callSingle, 64) {
		t.Fatal("single-result call must be rejected")
	}
	call1ArgMul, _ := makeGoIRCallVal(t, 8, 8, "math/bits.Mul64",
		[]goir.TypeKind{goir.TypeUint64}, []goir.TypeKind{goir.TypeUint64, goir.TypeUint64})
	if e.emitUMulFull(call1ArgMul, 64) {
		t.Fatal("1-arg call must be rejected")
	}
	callTuple, goArgs := makeGoIRCallVal(t, 8, 8, "math/bits.Mul64",
		[]goir.TypeKind{goir.TypeUint64, goir.TypeUint64}, []goir.TypeKind{goir.TypeUint64, goir.TypeUint64})
	e.DataResultType = func(v goir.Value) []goir.Type { return []goir.Type{v.Arg(0).Type(), v.Arg(1).Type()} }
	if e.emitUMulFull(callTuple, 128) {
		t.Fatal("unsupported bit width 128 must be rejected")
	}
	e.GetVal = func(id ssa.ValueID) ssa.ValueID {
		if id == goArgs[0] {
			return px32
		}
		return px64
	}
	if e.emitUMulFull(callTuple, 64) {
		t.Fatal("mismatched operand LIR type must be rejected")
	}
	e.GetVal = func(_ ssa.ValueID) ssa.ValueID { return fn.AddValue(b0, lir.OpConstInt, e.I16T, 1, "") }
	if e.emitUMulFull(callTuple, 16) {
		t.Fatal("unsupported 16-bit umul must be rejected")
	}
}
