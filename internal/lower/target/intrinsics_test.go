package targetlower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	targetlower "github.com/xgo-dev/llgo/internal/lower/target"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func buildRuntimeIntrinsicTestEmitter(t *testing.T, spec *target.Spec) (
	*goir.Package, *lir.CGU, *lir.Func, ssa.BlockID, *targetlower.Emitter,
	map[ssa.ValueID]ssa.ValueID, *int,
) {
	t.Helper()
	addrSize := spec.PtrSize()
	wordSize := spec.WordSize()
	pkg := goir.NewPackage("runtime", wordSize, addrSize)
	cgu := lir.NewCGU("runtime", addrSize)
	voidT := cgu.AddType(lir.PhysVoid, 0, 1)
	ptrT := cgu.AddType(lir.PhysPtr, addrSize, addrSize)
	i1T := cgu.AddType(lir.PhysI1, 1, 1)
	i8T := cgu.AddType(lir.PhysI8, 1, 1)
	i16T := cgu.AddType(lir.PhysI16, 2, 2)
	i32T := cgu.AddType(lir.PhysI32, 4, 4)
	i64T := cgu.AddType(lir.PhysI64, 8, 8)
	wordT := i64T
	if wordSize == 4 {
		wordT = i32T
	}
	f32T := cgu.AddType(lir.PhysF32, 4, 4)
	f64T := cgu.AddType(lir.PhysF64, 8, 8)

	fn := cgu.AddFunc(lir.FuncSpec{
		Sym:     "runtime.testCaller",
		Linkage: lir.LinkExternal,
		Sig: lir.FuncSig{
			Params: []lir.ParamSpec{
				{TypeID: ptrT},
				{TypeID: i32T},
				{TypeID: i32T},
				{TypeID: i64T},
				{TypeID: i64T},
				{TypeID: ptrT},
				{TypeID: ptrT},
				{TypeID: wordT},
			},
		},
	})
	b0 := fn.AddBlock()
	valMap := make(map[ssa.ValueID]ssa.ValueID)
	gcRoots := 0

	em := &targetlower.Emitter{
		Target:   spec,
		WordSize: wordSize,
		GoFnSym:  "runtime.testCaller",
		LIRFn:    fn,
		CurBlk:   b0,
		VoidT:    voidT,
		PtrT:     ptrT,
		I1T:      i1T,
		I8T:      i8T,
		I16T:     i16T,
		I32T:     i32T,
		I64T:     i64T,
		WordT:    wordT,
		F32T:     f32T,
		F64T:     f64T,
		GetVal: func(id ssa.ValueID) ssa.ValueID {
			return valMap[id]
		},
		Bind: func(v goir.Value, lid ssa.ValueID) {
			valMap[v.ID()] = lid
		},
		CoerceToWord: func(_ goir.Value, lid ssa.ValueID) ssa.ValueID {
			return lid
		},
		DataResultType: func(v goir.Value) []goir.Type {
			rt := v.Type()
			if rt.IsMemory() || rt.Kind() == goir.TypeVoid {
				return nil
			}
			if rt.IsTuple() {
				out := make([]goir.Type, 0, rt.NumTupleElems())
				for i := range rt.NumTupleElems() {
					et := rt.TupleElem(i)
					if !et.IsMemory() {
						out = append(out, et)
					}
				}
				return out
			}
			return []goir.Type{rt}
		},
		RegisterGCRoot: func(_ ssa.ValueID, _ goir.TypeID) {
			gcRoots++
		},
	}
	return pkg, cgu, fn, b0, em, valMap, &gcRoots
}

func TestTryLowerRuntimeAtomicAndPauseIntrinsics(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg, _, lirFn, b0, em, valMap, gcRoots := buildRuntimeIntrinsicTestEmitter(t, spec)

	ptrGoT := pkg.AddPointerType(pkg.AddBasicType(goir.TypeUint8))
	u32T := pkg.AddBasicType(goir.TypeUint32)
	u64T := pkg.AddBasicType(goir.TypeUint64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	sigT := pkg.AddFuncType([]goir.TypeID{ptrGoT, u32T, u32T, u64T, u64T, ptrGoT, ptrGoT}, nil, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("runtime.testCaller", sigT)
	gb0 := fb.NewBlock()

	// Map GoIR params 0..6 onto LIR params 0..6.
	for i := range 7 {
		ps := lirFn.Spec.Sig.Params[i]
		valMap[fb.Param(i)] = lirFn.AddValue(b0, lir.OpParam, ps.TypeID, int64(i), "")
	}
	mem := fb.InitMem()
	callOp := func(sym string, res []goir.TypeID, args ...ssa.ValueID) ssa.ValueID {
		s := pkg.AddSymbol(sym)
		_, m2 := gb0.AddCall(mem, s, res, args...)
		mem = m2.ID()
		if m2.Op() == goir.OpCall {
			return m2.ID()
		}
		return m2.ArgID(0)
	}

	p, i32a, i32b, i64a, i64b, pa, pb := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3), fb.Param(4), fb.Param(5), fb.Param(6)
	calls := []struct {
		sym  string
		res  []goir.TypeID
		args []ssa.ValueID
	}{
		{"runtime.rtAtomicLoad32", []goir.TypeID{u32T}, []ssa.ValueID{p}},
		{"runtime.rtAtomicLoadSeq32", []goir.TypeID{u32T}, []ssa.ValueID{p}},
		{"runtime.rtAtomicLoadRelaxed32", []goir.TypeID{u32T}, []ssa.ValueID{p}},
		{"runtime.rtAtomicStore32", nil, []ssa.ValueID{p, i32a}},
		{"runtime.rtAtomicStoreSeq32", nil, []ssa.ValueID{p, i32a}},
		{"runtime.rtAtomicStoreRelaxed32", nil, []ssa.ValueID{p, i32a}},
		{"runtime.rtAtomicCas32", []goir.TypeID{boolT}, []ssa.ValueID{p, i32a, i32b}},
		{"runtime.rtAtomicXadd32", []goir.TypeID{u32T}, []ssa.ValueID{p, i32a}},
		{"runtime.rtAtomicXchg32", []goir.TypeID{u32T}, []ssa.ValueID{p, i32a}},
		{"runtime.rtAtomicLoad64", []goir.TypeID{u64T}, []ssa.ValueID{p}},
		{"runtime.rtAtomicLoadSeq64", []goir.TypeID{u64T}, []ssa.ValueID{p}},
		{"runtime.rtAtomicLoadRelaxed64", []goir.TypeID{u64T}, []ssa.ValueID{p}},
		{"runtime.rtAtomicStore64", nil, []ssa.ValueID{p, i64a}},
		{"runtime.rtAtomicStoreSeq64", nil, []ssa.ValueID{p, i64a}},
		{"runtime.rtAtomicStoreRelaxed64", nil, []ssa.ValueID{p, i64a}},
		{"runtime.rtAtomicCas64", []goir.TypeID{boolT}, []ssa.ValueID{p, i64a, i64b}},
		{"runtime.rtAtomicXadd64", []goir.TypeID{u64T}, []ssa.ValueID{p, i64a}},
		{"runtime.rtAtomicXchg64", []goir.TypeID{u64T}, []ssa.ValueID{p, i64a}},
		{"runtime.rtAtomicLoadPtr", []goir.TypeID{ptrGoT}, []ssa.ValueID{p}},
		{"runtime.rtAtomicStorePtr", nil, []ssa.ValueID{p, pa}},
		{"runtime.rtAtomicStoreRelaxedPtr", nil, []ssa.ValueID{p, pa}},
		{"runtime.rtAtomicCasPtr", []goir.TypeID{boolT}, []ssa.ValueID{p, pa, pb}},
		{"runtime.rtAtomicXchgPtr", []goir.TypeID{ptrGoT}, []ssa.ValueID{p, pa}},
		{"runtime.rtAtomicFence", nil, nil},
		{"runtime.rtProcPause", nil, nil},
	}

	callIDs := make([]ssa.ValueID, len(calls))
	for i, c := range calls {
		callIDs[i] = callOp(c.sym, c.res, c.args...)
	}
	badID := callOp("runtime.rtAtomicLoad32", []goir.TypeID{u32T}, p, i32a)
	gb0.Set(goir.Ret())
	pkg.AddFunc(fb)
	pkg.Freeze()

	fn := pkg.Func("runtime.testCaller")
	for i, c := range calls {
		v := fn.Value(callIDs[i])
		if v.Op() != goir.OpCall {
			t.Fatalf("expected OpCall for %s, got %s", c.sym, v.Op())
		}
		if !em.TryLowerStdIntrinsic(v, c.sym) {
			t.Fatalf("TryLowerStdIntrinsic(%s) returned false", c.sym)
		}
	}
	if em.TryLowerStdIntrinsic(fn.Value(badID), "runtime.rtAtomicLoad32") {
		t.Fatal("wrong-arity rtAtomicLoad32 unexpectedly lowered")
	}
	if *gcRoots != 2 {
		t.Fatalf("expected 2 GC roots registered (rtAtomicLoadPtr + rtAtomicXchgPtr), got %d", *gcRoots)
	}

	// Verify expected LIR ops were emitted.
	counts := make(map[lir.Op]int)
	blk := lirFn.Block(b0)
	var sawYield, sawSeqLoad bool
	var relaxedStores int
	for i := range blk.NumValues() {
		v := lirFn.Value(blk.ValueID(i))
		counts[v.Op]++
		if v.Op == lir.OpAtomicLoad && v.AuxInt == lir.AtomicSeqCst {
			sawSeqLoad = true
		}
		if v.Op == lir.OpAtomicStore && v.AuxInt == lir.AtomicMonotonic {
			relaxedStores++
		}
		if v.Op == lir.OpInlineAsm && strings.HasPrefix(v.AuxSym, "yield\x00") {
			sawYield = true
		}
	}
	if counts[lir.OpAtomicLoad] != 7 || counts[lir.OpAtomicStore] != 8 ||
		counts[lir.OpAtomicCmpXchg] != 3 || counts[lir.OpAtomicRMW] != 5 ||
		counts[lir.OpFence] != 1 || !sawYield || !sawSeqLoad || relaxedStores != 3 {
		t.Fatalf("unexpected LIR atomic op counts: %+v sawYield=%v sawSeqLoad=%v relaxedStores=%d", counts, sawYield, sawSeqLoad, relaxedStores)
	}

	// On amd64, rtProcPause must emit "pause".
	amdSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, amdFn, amdB0, amdEm, _, _ := buildRuntimeIntrinsicTestEmitter(t, amdSpec)
	if !amdEm.TryLowerStdIntrinsic(fn.Value(callIDs[len(callIDs)-1]), "runtime.rtProcPause") {
		t.Fatal("rtProcPause failed on linux/amd64")
	}
	vPause := amdFn.Value(amdFn.Block(amdB0).ValueID(0))
	if vPause.Op != lir.OpInlineAsm || !strings.HasPrefix(vPause.AuxSym, "pause\x00") {
		t.Fatalf("expected pause inline asm on amd64, got %v %q", vPause.Op, vPause.AuxSym)
	}

	// On Wasm and bare-metal targets, runtime atomics must NOT lower to hardware
	// atomic libcalls (pure-Go fallback executes directly).
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, _, wasmEm, _, _ := buildRuntimeIntrinsicTestEmitter(t, wasmSpec)
	if wasmEm.TryLowerStdIntrinsic(fn.Value(callIDs[0]), "runtime.rtAtomicLoad32") {
		t.Fatal("rtAtomicLoad32 must not lower on wasm")
	}
	bmSpec, err := target.Resolve("", "", "cortex-m0")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, _, bmEm, _, _ := buildRuntimeIntrinsicTestEmitter(t, bmSpec)
	if bmEm.TryLowerStdIntrinsic(fn.Value(callIDs[0]), "runtime.rtAtomicLoad32") {
		t.Fatal("rtAtomicLoad32 must not lower on bare-metal cortex-m0")
	}
}

func TestTryLowerLinuxCloneThread(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
		wantOK       bool
		wantSubstr   string
	}{
		{"linux", "amd64", true, "pushq $$0\n\tjmp *%rax"},
		{"linux", "arm64", true, "mov x30, #0\n\tldp x1, x0, [sp], #16\n\tbr x1"},
		{"linux", "386", false, ""},
		{"darwin", "arm64", false, ""},
	} {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatalf("resolve %s/%s: %v", tc.goos, tc.goarch, err)
		}
		pkg, _, lirFn, b0, em, valMap, _ := buildRuntimeIntrinsicTestEmitter(t, spec)
		uptrT := pkg.AddBasicType(goir.TypeUintptr)
		sigT := pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{uptrT}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("runtime.testCaller", sigT)
		gb0 := fb.NewBlock()
		for i := range 3 {
			valMap[fb.Param(i)] = lirFn.AddValue(b0, lir.OpParam, em.WordT, int64(i), "")
		}
		sym := pkg.AddSymbol("runtime.linuxCloneThread")
		vals, m1 := gb0.AddCall(fb.InitMem(), sym, []goir.TypeID{uptrT}, fb.Param(0), fb.Param(1), fb.Param(2))
		callID := m1.ArgID(0)
		gb0.Set(goir.Ret(vals[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		vCall := pkg.Func("runtime.testCaller").Value(callID)
		gotOK := em.TryLowerStdIntrinsic(vCall, "runtime.linuxCloneThread")
		if gotOK != tc.wantOK {
			t.Fatalf("%s/%s: TryLowerStdIntrinsic(linuxCloneThread) = %v, want %v", tc.goos, tc.goarch, gotOK, tc.wantOK)
		}
		if !tc.wantOK {
			continue
		}
		blk := lirFn.Block(b0)
		found := false
		for i := range blk.NumValues() {
			v := lirFn.Value(blk.ValueID(i))
			if v.Op == lir.OpInlineAsm && strings.Contains(v.AuxSym, tc.wantSubstr) {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s/%s: missing expected inline asm %q", tc.goos, tc.goarch, tc.wantSubstr)
		}
	}
}

func TestTryLowerRuntimeFrameAddress(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch, cpu string
		wantOK            bool
	}{
		{"darwin", "arm64", "", true},
		{"linux", "amd64", "", true},
		{"linux", "arm64", "", true},
		{"wasip1", "wasm", "", false},
		{"", "", "cortex-m0", false},
	} {
		spec, err := target.Resolve(tc.goos, tc.goarch, tc.cpu)
		if err != nil {
			t.Fatalf("resolve %s/%s/%s: %v", tc.goos, tc.goarch, tc.cpu, err)
		}
		pkg, _, lirFn, b0, em, _, _ := buildRuntimeIntrinsicTestEmitter(t, spec)
		uptrT := pkg.AddBasicType(goir.TypeUintptr)
		sigT := pkg.AddFuncType(nil, []goir.TypeID{uptrT}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("runtime.testFP", sigT)
		gb0 := fb.NewBlock()
		sym := pkg.AddSymbol("runtime.rtFrameAddress")
		vals, m1 := gb0.AddCall(fb.InitMem(), sym, []goir.TypeID{uptrT})
		callID := m1.ArgID(0)
		gb0.Set(goir.Ret(vals[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		vCall := pkg.Func("runtime.testFP").Value(callID)
		gotOK := em.TryLowerStdIntrinsic(vCall, "runtime.rtFrameAddress")
		if gotOK != tc.wantOK {
			t.Fatalf("%s/%s/%s: TryLowerStdIntrinsic(rtFrameAddress) = %v, want %v", tc.goos, tc.goarch, tc.cpu, gotOK, tc.wantOK)
		}
		if !tc.wantOK {
			continue
		}
		blk := lirFn.Block(b0)
		foundIntrinsic, foundPtrToInt := false, false
		for i := range blk.NumValues() {
			v := lirFn.Value(blk.ValueID(i))
			if v.Op == lir.OpLLVMIntrinsic && v.AuxSym == "llvm.frameaddress.p0" {
				foundIntrinsic = true
			}
			if v.Op == lir.OpPtrToInt {
				foundPtrToInt = true
			}
		}
		if !foundIntrinsic || !foundPtrToInt {
			t.Fatalf("%s/%s: expected llvm.frameaddress.p0 + ptrtoint, got intrinsic=%v ptrtoint=%v",
				tc.goos, tc.goarch, foundIntrinsic, foundPtrToInt)
		}
	}
}

func TestLowerLinuxSigreturnPtrIntrinsic(t *testing.T) {
	cases := []struct {
		goos   string
		goarch string
		wantOK bool
	}{
		{goos: "linux", goarch: "amd64", wantOK: true},
		{goos: "linux", goarch: "arm64", wantOK: false},
		{goos: "linux", goarch: "386", wantOK: false},
		{goos: "darwin", goarch: "arm64", wantOK: false},
		{goos: "windows", goarch: "amd64", wantOK: false},
	}
	for _, tc := range cases {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatalf("resolve %s/%s: %v", tc.goos, tc.goarch, err)
		}
		pkg, _, lirFn, b0, em, _, _ := buildRuntimeIntrinsicTestEmitter(t, spec)
		uptrT := pkg.AddBasicType(goir.TypeUintptr)
		sigT := pkg.AddFuncType(nil, []goir.TypeID{uptrT}, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("runtime.testSigreturnCaller", sigT)
		gb0 := fb.NewBlock()
		sym := pkg.AddSymbol("runtime.linuxSigreturnPtr")
		vals, m1 := gb0.AddCall(fb.InitMem(), sym, []goir.TypeID{uptrT})
		callID := m1.ArgID(0)
		gb0.Set(goir.Ret(vals[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		vCall := pkg.Func("runtime.testSigreturnCaller").Value(callID)
		gotOK := em.TryLowerStdIntrinsic(vCall, "runtime.linuxSigreturnPtr")
		if gotOK != tc.wantOK {
			t.Fatalf("%s/%s: TryLowerStdIntrinsic(linuxSigreturnPtr) = %v, want %v", tc.goos, tc.goarch, gotOK, tc.wantOK)
		}
		if !tc.wantOK {
			continue
		}
		blk := lirFn.Block(b0)
		found := false
		for i := range blk.NumValues() {
			v := lirFn.Value(blk.ValueID(i))
			if v.Op == lir.OpInlineAsm &&
				strings.Contains(v.AuxSym, "leaq 1f(%rip), $0") &&
				strings.Contains(v.AuxSym, "movq $$15, %rax") &&
				strings.Contains(v.AuxSym, "=r,~{rax},~{rcx},~{r11},~{memory},~{dirflag},~{fpsr},~{flags}") {
				if !v.HasFlag(lir.FlagSideEffect) {
					t.Fatalf("%s/%s: rt_sigreturn inline asm missing FlagSideEffect", tc.goos, tc.goarch)
				}
				found = true
			}
		}
		if !found {
			t.Fatalf("%s/%s: missing expected rt_sigreturn trampoline inline asm and clobbers", tc.goos, tc.goarch)
		}
	}
}

func TestLowerStdAtomicIntrinsics(t *testing.T) {
	armSpec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg, _, lirFn, b0, em, valMap, _ := buildRuntimeIntrinsicTestEmitter(t, armSpec)
	u32T := pkg.AddBasicType(goir.TypeUint32)
	u64T := pkg.AddBasicType(goir.TypeUint64)
	boolT := pkg.AddBasicType(goir.TypeBool)
	ptrGoT := pkg.AddPointerType(pkg.AddBasicType(goir.TypeUint8))
	sigT := pkg.AddFuncType(
		[]goir.TypeID{ptrGoT, u32T, u32T, u64T, u64T, ptrGoT, ptrGoT},
		nil, directive.CallConvGo, false,
	)
	fb := pkg.NewFuncBuilder("example.atomicCaller", sigT)
	gb0 := fb.NewBlock()
	var paramIDs [7]ssa.ValueID
	for i := range 7 {
		paramIDs[i] = fb.Param(i)
	}
	bindParams := func(fn *lir.Func, blk ssa.BlockID, vm map[ssa.ValueID]ssa.ValueID) {
		for i := range 7 {
			ps := fn.Spec.Sig.Params[i]
			vm[paramIDs[i]] = fn.AddValue(blk, lir.OpParam, ps.TypeID, int64(i), "")
		}
	}
	bindParams(lirFn, b0, valMap)

	mem := fb.InitMem()
	callOp := func(sym string, res []goir.TypeID, args ...ssa.ValueID) ssa.ValueID {
		s := pkg.AddSymbol(sym)
		_, m2 := gb0.AddCall(mem, s, res, args...)
		mem = m2.ID()
		if m2.Op() == goir.OpCall {
			return m2.ID()
		}
		return m2.ArgID(0)
	}
	p, a32, b32, a64, b64 := fb.Param(0), fb.Param(1), fb.Param(2), fb.Param(3), fb.Param(4)

	calls := []struct {
		sym  string
		res  []goir.TypeID
		args []ssa.ValueID
		is64 bool
	}{
		{"sync/atomic.LoadInt32", []goir.TypeID{u32T}, []ssa.ValueID{p}, false},
		{"sync/atomic.StoreInt32", nil, []ssa.ValueID{p, a32}, false},
		{"sync/atomic.AddInt32", []goir.TypeID{u32T}, []ssa.ValueID{p, a32}, false},
		{"sync/atomic.SwapInt32", []goir.TypeID{u32T}, []ssa.ValueID{p, a32}, false},
		{"sync/atomic.CompareAndSwapInt32", []goir.TypeID{boolT}, []ssa.ValueID{p, a32, b32}, false},
		{"internal/runtime/atomic.Cas", []goir.TypeID{boolT}, []ssa.ValueID{p, a32, b32}, false},
		{"sync/atomic.AddUint64", []goir.TypeID{u64T}, []ssa.ValueID{p, a64}, true},
		{"sync/atomic.CompareAndSwapUint64", []goir.TypeID{boolT}, []ssa.ValueID{p, a64, b64}, true},
	}
	ids := make([]ssa.ValueID, len(calls))
	for i, c := range calls {
		ids[i] = callOp(c.sym, c.res, c.args...)
	}
	gb0.Set(goir.Ret())
	pkg.AddFunc(fb)
	pkg.Freeze()
	fn := pkg.Func("example.atomicCaller")

	for i, c := range calls {
		if !em.TryLowerStdIntrinsic(fn.Value(ids[i]), c.sym) {
			t.Fatalf("darwin/arm64: TryLowerStdIntrinsic(%s) = false, want true", c.sym)
		}
	}
	if lirFn.Block(b0).NumValues() < len(calls) {
		t.Fatalf("expected >= %d LIR values, got %d", len(calls), lirFn.Block(b0).NumValues())
	}

	// 32-bit targets must keep 64-bit stdlib atomics out-of-line for alignment checks.
	spec386, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, fn386, b386, em386, vm386, _ := buildRuntimeIntrinsicTestEmitter(t, spec386)
	bindParams(fn386, b386, vm386)
	for i, c := range calls {
		got := em386.TryLowerStdIntrinsic(fn.Value(ids[i]), c.sym)
		if got != !c.is64 {
			t.Fatalf("linux/386: TryLowerStdIntrinsic(%s) = %v, want %v", c.sym, got, !c.is64)
		}
	}

	// Wasm targets must not lower stdlib atomics to hardware ops.
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, fnWasm, bWasm, wasmEm, vmWasm, _ := buildRuntimeIntrinsicTestEmitter(t, wasmSpec)
	bindParams(fnWasm, bWasm, vmWasm)
	if wasmEm.TryLowerStdIntrinsic(fn.Value(ids[0]), calls[0].sym) {
		t.Fatal("wasip1/wasm must not lower sync/atomic.LoadInt32")
	}
}

func TestTryLowerMathBitsDivRemTargetGating(t *testing.T) {
	type targetCase struct {
		goos, goarch string
		want64       bool
		wantWord     bool
		want32       bool
	}
	for _, tc := range []targetCase{
		{"linux", "amd64", true, true, true},
		{"darwin", "arm64", false, false, true},
		{"wasip1", "wasm", false, false, true},
		{"linux", "386", false, true, true},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, sym := range []string{
				"math/bits.Div64", "math/bits.Rem64",
				"math/bits.Div32", "math/bits.Rem32",
				"math/bits.Div", "math/bits.Rem",
			} {
				pkg, cgu, lirFn, b0, em, vm, _ := buildRuntimeIntrinsicTestEmitter(t, spec)
				u64Pair := cgu.AddStructType(16, 8, false, em.I64T, em.I64T)
				em.U64Pair = func() lir.TypeID { return u64Pair }
				tuples := make(map[ssa.ValueID][]ssa.ValueID)
				em.BindTuple = func(v goir.Value, vals []ssa.ValueID) { tuples[v.ID()] = vals }

				u64T := pkg.AddBasicType(goir.TypeUint64)
				u32T := pkg.AddBasicType(goir.TypeUint32)
				uintT := pkg.AddBasicType(goir.TypeUint)
				var argT goir.TypeID
				var lirT lir.TypeID
				var want bool
				isRem := strings.Contains(sym, ".Rem")
				switch sym {
				case "math/bits.Div64", "math/bits.Rem64":
					argT, lirT, want = u64T, em.I64T, tc.want64
				case "math/bits.Div32", "math/bits.Rem32":
					argT, lirT, want = u32T, em.I32T, tc.want32
				default:
					argT, lirT, want = uintT, em.WordT, tc.wantWord
				}
				sig := pkg.AddFuncType([]goir.TypeID{argT, argT, argT}, nil, directive.CallConvGo, false)
				fb := pkg.NewFuncBuilder("example.divCaller", sig)
				gb := fb.NewBlock()
				var resTypes []goir.TypeID
				if isRem {
					resTypes = []goir.TypeID{argT}
				} else {
					resTypes = []goir.TypeID{argT, argT}
				}
				p0, p1, p2 := fb.Param(0), fb.Param(1), fb.Param(2)
				_, _ = gb.AddCall(fb.InitMem(), pkg.AddSymbol(sym), resTypes, p0, p1, p2)
				gb.Set(goir.Ret())
				pkg.AddFunc(fb)
				pkg.Freeze()
				goFn := pkg.Func("example.divCaller")
				var callVal goir.Value
				for vi := range goFn.BlockAt(0).NumValues() {
					if v := goFn.BlockAt(0).Value(vi); v.Op() == goir.OpCall {
						callVal = v
						break
					}
				}
				vm[p0] = lirFn.AddValue(b0, lir.OpParam, lirT, 0, "hi")
				vm[p1] = lirFn.AddValue(b0, lir.OpParam, lirT, 1, "lo")
				vm[p2] = lirFn.AddValue(b0, lir.OpParam, lirT, 2, "y")

				got := em.TryLowerStdIntrinsic(callVal, sym)
				if got != want {
					t.Fatalf("%s/%s TryLowerStdIntrinsic(%s) = %v, want %v", tc.goos, tc.goarch, sym, got, want)
				}
				if !want {
					continue
				}
				var hasDivide, hasOverflow, hasHWDiv, hasUDiv, hasURem bool
				for bi := range lirFn.NumBlocks() {
					blk := lirFn.BlockAt(bi)
					for vi := range blk.NumValues() {
						v := blk.Value(vi)
						if v.Op == lir.OpCall && v.AuxSym == "runtime.panicdivide" {
							hasDivide = true
						}
						if v.Op == lir.OpCall && v.AuxSym == "runtime.panicoverflow" {
							hasOverflow = true
						}
						if v.Op == lir.OpHWIntrinsic && lir.HWIntrinsic(v.AuxInt) == lir.HWUDivRemFull {
							hasHWDiv = true
						}
						if v.Op == lir.OpUDiv {
							hasUDiv = true
						}
						if v.Op == lir.OpURem {
							hasURem = true
						}
					}
				}
				if !hasDivide {
					t.Fatalf("%s/%s %s missing runtime.panicdivide guard", tc.goos, tc.goarch, sym)
				}
				if isRem && hasOverflow {
					t.Fatalf("%s/%s %s must NOT emit runtime.panicoverflow", tc.goos, tc.goarch, sym)
				}
				if !isRem && !hasOverflow {
					t.Fatalf("%s/%s %s missing runtime.panicoverflow guard", tc.goos, tc.goarch, sym)
				}
				is64Op := lirT == em.I64T
				if is64Op && !hasHWDiv {
					t.Fatalf("%s/%s %s expected HWUDivRemFull", tc.goos, tc.goarch, sym)
				}
				if !is64Op && (hasHWDiv || !hasURem || (!isRem && !hasUDiv)) {
					t.Fatalf("%s/%s %s expected portable i64 udiv/urem (hw=%v udiv=%v urem=%v)", tc.goos, tc.goarch, sym, hasHWDiv, hasUDiv, hasURem)
				}
			}
		})
	}
}
