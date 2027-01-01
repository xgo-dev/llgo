package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerFMAAndExplicitFloatConversionFence(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package fpcontract

func Fused(a, b, c float64) float64 {
	return a*b + c
}

func FusedSub(a, b, c float64) float64 {
	return c - a*b
}

func Unfused64(a, b, c float64) float64 {
	return float64(a*b) + c
}

func Unfused32(a, b, c float32) float32 {
	return float32(a*b) + c
}
`
	pkg := buildMapPkg(t, spec, "example.com/fpcontract", src)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}

	extractFn := func(name string) string {
		marker := `define `
		idx := strings.Index(ir, `@"`+name+`"`)
		if idx < 0 {
			t.Fatalf("missing function %s in IR", name)
		}
		start := strings.LastIndex(ir[:idx], marker)
		end := strings.Index(ir[idx:], "\n}")
		if start < 0 || end < 0 {
			t.Fatalf("failed to slice function %s from IR", name)
		}
		return ir[start : idx+end+2]
	}

	fused := extractFn("example.com/fpcontract.Fused")
	if !strings.Contains(fused, `@"llvm.fmuladd.f64"`) {
		t.Fatalf("expected Fused to emit llvm.fmuladd.f64:\n%s", fused)
	}
	fusedSub := extractFn("example.com/fpcontract.FusedSub")
	if !strings.Contains(fusedSub, `@"llvm.fmuladd.f64"`) {
		t.Fatalf("expected FusedSub to emit llvm.fmuladd.f64:\n%s", fusedSub)
	}
	unfused64 := extractFn("example.com/fpcontract.Unfused64")
	if !strings.Contains(unfused64, `@"llvm.arithmetic.fence.f64"`) {
		t.Fatalf("expected Unfused64 to emit llvm.arithmetic.fence.f64:\n%s", unfused64)
	}
	if strings.Contains(unfused64, `@"llvm.fmuladd.f64"`) {
		t.Fatalf("Unfused64 must not fold explicit float64(a*b)+c into llvm.fmuladd.f64:\n%s", unfused64)
	}
	unfused32 := extractFn("example.com/fpcontract.Unfused32")
	if !strings.Contains(unfused32, `@"llvm.arithmetic.fence.f32"`) {
		t.Fatalf("expected Unfused32 to emit llvm.arithmetic.fence.f32:\n%s", unfused32)
	}
	if strings.Contains(unfused32, `@"llvm.fmuladd.f32"`) {
		t.Fatalf("Unfused32 must not fold explicit float32(a*b)+c into llvm.fmuladd.f32:\n%s", unfused32)
	}
}

func TestLowerInBoundsGEPZeroSizedAndUnsafeAdd(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package gepopt

import "unsafe"

type Pair struct {
	A int64
	B int64
}

var GlobalPair Pair
var GlobalArr [8]int64

func SliceAndSub(s []float64, p *Pair, i int) (float64, int64, []float64) {
	return s[i], p.B, s[i:]
}

func ZeroSized(z []struct{}, i int) *struct{} {
	return &z[i]
}

func RawAdd(p unsafe.Pointer, n uintptr) unsafe.Pointer {
	return unsafe.Add(p, n)
}

func FromIntToPtr(raw uintptr) int64 {
	p := (*Pair)(unsafe.Pointer(raw))
	return p.B
}

func FromUnsafeAddField(p unsafe.Pointer, off uintptr) int64 {
	q := (*Pair)(unsafe.Add(p, off))
	return q.B
}

func FromGlobalAccess(i int) int64 {
	return GlobalPair.B + GlobalArr[i]
}

func FromConstString(s string) bool {
	return s == "abcdefghijk"
}

func FromNegativeUnsafeAdd(p unsafe.Pointer) int64 {
	q := (*Pair)(unsafe.Add(p, -16))
	return q.B
}

func FromPhiUnsafeAdd(p unsafe.Pointer, n int) int64 {
	var sum int64
	cur := (*Pair)(p)
	for i := 0; i < n; i++ {
		sum += cur.B
		cur = (*Pair)(unsafe.Add(unsafe.Pointer(cur), 16))
	}
	return sum
}
`
	pkg := buildMapPkg(t, spec, "example.com/gepopt", src)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	extractBody := func(name string) string {
		idx := strings.Index(ir, `@"`+name+`"`)
		if idx < 0 {
			t.Fatalf("missing %s", name)
		}
		end := strings.Index(ir[idx:], "\n}")
		return ir[idx : idx+end+2]
	}
	for _, fnName := range []string{
		"example.com/gepopt.SliceAndSub",
		"example.com/gepopt.FromGlobalAccess",
		"example.com/gepopt.FromConstString",
	} {
		body := extractBody(fnName)
		if !strings.Contains(body, "getelementptr inbounds") {
			t.Fatalf("expected getelementptr inbounds in %s:\n%s", fnName, body)
		}
	}
	for _, fnName := range []string{
		"example.com/gepopt.RawAdd",
		"example.com/gepopt.FromIntToPtr",
		"example.com/gepopt.FromUnsafeAddField",
		"example.com/gepopt.FromNegativeUnsafeAdd",
		"example.com/gepopt.FromPhiUnsafeAdd",
	} {
		body := extractBody(fnName)
		if strings.Contains(body, "getelementptr inbounds") {
			t.Fatalf("%s must not emit getelementptr inbounds:\n%s", fnName, body)
		}
	}
}

func TestLowerBitsMulAndReadOnlyRuntimeDecls(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Verify math/bits.Mul64 and math/bits.Mul32 lower to widening mul nuw.
	pkg := goir.NewPackage("example.com/bitsmul", spec.WordSize(), spec.PtrSize())
	u64T := pkg.AddBasicType(goir.TypeUint64)
	u32T := pkg.AddBasicType(goir.TypeUint32)
	sig := pkg.AddFuncType([]goir.TypeID{u64T, u64T, u32T, u32T}, []goir.TypeID{u64T}, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/bitsmul.DoMul", sig)
	b := fb.NewBlock()
	m0 := fb.InitMem()
	mul64Sym := pkg.AddSymbol("math/bits.Mul64")
	mul32Sym := pkg.AddSymbol("math/bits.Mul32")
	r64, m1 := b.AddCall(m0, mul64Sym, []goir.TypeID{u64T, u64T}, fb.Param(0), fb.Param(1))
	r32, _ := b.AddCall(m1.ID(), mul32Sym, []goir.TypeID{u32T, u32T}, fb.Param(2), fb.Param(3))
	z32 := b.AddOp(goir.OpConvert, u64T, 0, 0, 0, 0, r32[0].ID())
	x1 := b.AddOp(goir.OpXor, u64T, 0, 0, 0, 0, r64[0].ID(), r64[1].ID())
	x2 := b.AddOp(goir.OpXor, u64T, 0, 0, 0, 0, x1.ID(), z32.ID())
	b.Set(goir.Ret(x2.ID()))
	pkg.AddFunc(fb)

	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run bitsmul: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR bitsmul: %v", err)
	}
	if strings.Contains(ir, `call { i64, i64 } @"math/bits.Mul64"`) {
		t.Fatalf("expected math/bits.Mul64 to lower inline, got call:\n%s", ir)
	}
	if !strings.Contains(ir, "mul nuw i128") || !strings.Contains(ir, "mul i64") {
		t.Fatalf("expected widening mul for bits.Mul64/Mul32:\n%s", ir)
	}

	// Verify runtime.memequal receives memory(read) nounwind declaration attrs.
	strPkg := buildMapPkg(t, spec, "example.com/streq", `package streq

func StrEq(a, b string) bool {
	return a == b
}
`)
	strCGU, err := lower.Run(strPkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run streq: %v", err)
	}
	strIR, err := llvm.EmitIR(strCGU, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR streq: %v", err)
	}
	if !strings.Contains(strIR, `declare i1 @"runtime.memequal"`) || !strings.Contains(strIR, "memory(read)") {
		t.Fatalf("expected runtime.memequal decl with memory(read):\n%s", strIR)
	}
}

func TestLowerMapsAESIntrinsicsARM64AndAMD64(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch     string
		wantIntr         string
		wantInlineCaller bool
	}{
		{"darwin", "arm64", "llvm.aarch64.crypto.aese", true},
		{"linux", "amd64", "llvm.x86.aesni.aesenc", false},
		{"linux", "arm64", "llvm.aarch64.crypto.aese", false},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatal(err)
			}
			pkg := goir.NewPackage("internal/runtime/maps", spec.WordSize(), spec.PtrSize())
			u64T := pkg.AddBasicType(goir.TypeUint64)
			u32T := pkg.AddBasicType(goir.TypeUint32)
			uptrT := pkg.AddBasicType(goir.TypeUintptr)
			rawPtrT := pkg.AddBasicType(goir.TypeUnsafePtr)

			s64 := pkg.AddSymbol("internal/runtime/maps.memHash64AES")
			s32 := pkg.AddSymbol("internal/runtime/maps.memHash32AES")
			sStr := pkg.AddSymbol("internal/runtime/maps.memHashAES")

			callerSig := pkg.AddFuncType([]goir.TypeID{u64T, u32T, rawPtrT, uptrT, uptrT}, []goir.TypeID{uptrT}, directive.CallConvGo, false)
			fb := pkg.NewFuncBuilder("runtime.mapaccess2_faststr", callerSig)
			b := fb.NewBlock()
			m0 := fb.InitMem()
			r1, m1 := b.AddCall(m0, s64, []goir.TypeID{uptrT}, fb.Param(0), fb.Param(3))
			r2, m2 := b.AddCall(m1.ID(), s32, []goir.TypeID{uptrT}, fb.Param(1), fb.Param(3))
			r3, _ := b.AddCall(m2.ID(), sStr, []goir.TypeID{uptrT}, fb.Param(2), fb.Param(3), fb.Param(4))
			x1 := b.AddOp(goir.OpXor, uptrT, 0, 0, 0, 0, r1[0].ID(), r2[0].ID())
			x2 := b.AddOp(goir.OpXor, uptrT, 0, 0, 0, 0, x1.ID(), r3[0].ID())
			b.Set(goir.Ret(x2.ID()))
			pkg.AddFunc(fb)

			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			fn := cgu.Func("runtime.mapaccess2_faststr")
			if fn == nil {
				t.Fatal("missing runtime.mapaccess2_faststr")
			}
			if fn.Spec.HasAttr(lir.AttrPreserveFP) {
				t.Fatal("hot maps lookup should omit AttrPreserveFP")
			}
			if tc.wantInlineCaller {
				if !strings.Contains(fn.Spec.Platform.TargetFeatures, "+aes") {
					t.Fatalf("expected +aes target feature on darwin/arm64 caller, got %q", fn.Spec.Platform.TargetFeatures)
				}
			} else {
				if strings.Contains(fn.Spec.Platform.TargetFeatures, "+aes") {
					t.Fatalf("non-always-AES target %s/%s must NOT add +aes to caller, got %q", tc.goos, tc.goarch, fn.Spec.Platform.TargetFeatures)
				}
				helper := cgu.Func("internal/runtime/maps.$memHash64AES_hw")
				if helper == nil {
					t.Fatalf("expected noinline +aes helper for %s/%s", tc.goos, tc.goarch)
				}
				if !helper.Spec.HasAttr(lir.AttrNoInline) || !strings.Contains(helper.Spec.Platform.TargetFeatures, "+aes") {
					t.Fatalf("helper must have AttrNoInline and +aes, got attr=%x features=%q", helper.Spec.Attr, helper.Spec.Platform.TargetFeatures)
				}
			}
			ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
			if err != nil {
				t.Fatalf("EmitIR: %v", err)
			}
			if !strings.Contains(ir, tc.wantIntr) {
				t.Fatalf("expected %s in IR:\n%s", tc.wantIntr, ir)
			}
			if strings.Contains(ir, `call i64 @"internal/runtime/maps.memHash64AES"`) {
				t.Fatalf("memHash64AES should be lowered via intrinsic/helper, not called:\n%s", ir)
			}
			if strings.Contains(ir, `call i64 @"internal/runtime/maps.memHash32AES"`) {
				t.Fatalf("memHash32AES should be lowered via intrinsic/helper, not called:\n%s", ir)
			}
			if strings.Contains(ir, "getelementptr inbounds") {
				t.Fatalf("AES hash lowering must not emit inbounds GEPs off external global aeskeysched:\n%s", ir)
			}
		})
	}
}

func TestLowerTrapNoReturnTargetGatingAndMismatchedDeclSkip(t *testing.T) {
	// 1. Freestanding/js targets (os_freestanding_other.go no-op osExit) must NOT mark
	// runtime.gopanic / internal/runtime/maps.fatal as noreturn; darwin/linux must.
	for _, tc := range []struct {
		goos, goarch string
		wantNoReturn bool
	}{
		{"darwin", "arm64", true},
		{"linux", "amd64", true},
		{"js", "wasm", false},
	} {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatal(err)
		}
		pkg := goir.NewPackage("example.com/trapgate", spec.WordSize(), spec.PtrSize())
		strT := pkg.AddBasicType(goir.TypeString)
		sig := pkg.AddFuncType([]goir.TypeID{strT}, nil, directive.CallConvGo, false)
		fb := pkg.NewFuncBuilder("example.com/trapgate.Boom", sig)
		b := fb.NewBlock()
		fatalSym := pkg.AddSymbol("internal/runtime/maps.fatal")
		_, _ = b.AddCall(fb.InitMem(), fatalSym, nil, fb.Param(0))
		b.Set(goir.Ret())
		pkg.AddFunc(fb)

		cgu, err := lower.Run(pkg, nil, lower.Options{
			Target: spec,
			GCCaps: gc.GCModeCaps{},
		})
		if err != nil {
			t.Fatalf("lower.Run %s/%s: %v", tc.goos, tc.goarch, err)
		}
		decl := cgu.Func("internal/runtime/maps.fatal")
		if decl == nil {
			t.Fatalf("missing fatal decl on %s/%s", tc.goos, tc.goarch)
		}
		if !decl.Spec.HasAttr(lir.AttrCold) {
			t.Fatalf("expected AttrCold on %s/%s", tc.goos, tc.goarch)
		}
		if got := decl.Spec.HasAttr(lir.AttrNoReturn); got != tc.wantNoReturn {
			t.Fatalf("%s/%s: AttrNoReturn=%v, want %v", tc.goos, tc.goarch, got, tc.wantNoReturn)
		}
	}

	// 2. Mismatched arity across call sites for a runtime helper must skip emitting
	// a fixed-signature declaration rather than binding one site's signature to all.
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/mismatchdecl", spec.WordSize(), spec.PtrSize())
	intT := pkg.AddBasicType(goir.TypeInt)
	sig := pkg.AddFuncType([]goir.TypeID{intT, intT, intT}, nil, directive.CallConvGo, false)
	fb := pkg.NewFuncBuilder("example.com/mismatchdecl.Check", sig)
	b := fb.NewBlock()
	chkSym := pkg.AddSymbol("runtime.checkSliceBounds")
	_, m1 := b.AddCall(fb.InitMem(), chkSym, nil, fb.Param(0), fb.Param(1), fb.Param(2))
	_, _ = b.AddCall(m1.ID(), chkSym, nil, fb.Param(0), fb.Param(1))
	b.Set(goir.Ret())
	pkg.AddFunc(fb)

	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run mismatch: %v", err)
	}
	if cgu.Func("runtime.checkSliceBounds") != nil {
		t.Fatal("mismatched 2-arg and 3-arg call sites must skip emitting a fixed runtime.checkSliceBounds declare")
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR mismatch: %v", err)
	}
	if !strings.Contains(ir, `declare void @"runtime.checkSliceBounds"(...)`) {
		t.Fatalf("expected variadic auto-declaration for mismatched checkSliceBounds:\n%s", ir)
	}
}

func TestLowerFMAVariantsInBoundsAndRuntimeSymAttrs(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	src := `package perfedge

import "unsafe"

type Big struct {
	A [8]int64
	B int64
}

func F32Variants(a, b, c float32) float32 {
	x := a*b + c
	y := c + a*b
	z := a*b - c
	w := c - a*b
	p := a * b
	multi := (p + c) + p
	plainSub := a - b
	fenced := float32(a*b) + c + float32(1.5)
	return x + y + z + w + multi + plainSub + fenced
}

func F64SubVariants(a, b, c float64) float64 {
	return (a*b - c) + (c + a*b) + (a - b) + float64(2.5)
}

func SliceAndStringOps(s string, xs []int64, p unsafe.Pointer, n int, big Big) (byte, int64) {
	subS := s[1:3]
	subX := xs[1:3]
	ts := unsafe.Slice((*int64)(unsafe.Add(p, 8)), n)
	ts = append(ts, 42)
	tstr := unsafe.String((*byte)(unsafe.Add(p, 1)), n)
	return subS[0] + tstr[0], subX[0] + ts[0] + big.B
}
`
	pkg := buildMapPkg(t, spec, "example.com/perfedge", src)
	cgu, err := lower.Run(pkg, nil, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR: %v", err)
	}
	for _, want := range []string{
		`call float @"llvm.fmuladd.f32"`,
		`call float @"llvm.arithmetic.fence.f32"`,
		`call double @"llvm.fmuladd.f64"`,
		`fsub contract float`,
		`fsub contract double`,
		`getelementptr inbounds`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("expected %q in IR:\n%s", want, ir)
		}
	}

	// Verify runtimeDeclAttrs and isReadOnlyNoUnwindSym on declared and defined funcs.
	pkgRT := goir.NewPackage("runtime", spec.WordSize(), spec.PtrSize())
	ptrT := pkgRT.AddBasicType(goir.TypeUnsafePtr)
	uptrT := pkgRT.AddBasicType(goir.TypeUintptr)
	boolT := pkgRT.AddBasicType(goir.TypeBool)
	sigEq := pkgRT.AddFuncType([]goir.TypeID{ptrT, ptrT, uptrT}, []goir.TypeID{boolT}, directive.CallConvGo, false)
	// Declared runtime.memequal8 gets runtimeDeclAttrs; defined runtime.memequal16 gets AttrReadOnly|AttrNoUnwind.
	pkgRT.AddFunc(pkgRT.NewFuncBuilder("runtime.memequal8", sigEq))
	fbDef := pkgRT.NewFuncBuilder("runtime.memequal16", sigEq)
	bd := fbDef.NewBlock()
	cTrue := bd.AddConstInt(boolT, 1)
	bd.Set(goir.Ret(cTrue.ID()))
	pkgRT.AddFunc(fbDef)

	cguRT, err := lower.Run(pkgRT, nil, lower.Options{Target: spec, GCCaps: gc.GCModeCaps{}})
	if err != nil {
		t.Fatalf("lower.Run runtime syms: %v", err)
	}
	d8 := cguRT.Func("runtime.memequal8")
	if d8 == nil || !d8.Spec.HasAttr(lir.AttrReadOnly) || !d8.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatalf("expected AttrReadOnly|AttrNoUnwind on decl runtime.memequal8: %+v", d8)
	}
	d16 := cguRT.Func("runtime.memequal16")
	if d16 == nil || !d16.Spec.HasAttr(lir.AttrReadOnly) || !d16.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatalf("expected AttrReadOnly|AttrNoUnwind on defined runtime.memequal16: %+v", d16)
	}

	// Verify OpSelectN on a large aggregate (>64B) at non-zero field offset emits inbounds GEP.
	pkgSel := goir.NewPackage("example.com/bigsel", spec.WordSize(), spec.PtrSize())
	i64T := pkgSel.AddBasicType(goir.TypeInt64)
	arr8T := pkgSel.AddArrayType(i64T, 8)
	bigT := pkgSel.AddStructType("Big", []goir.FieldDesc{
		{Name: "A", TypeID: arr8T, Offset: 0},
		{Name: "B", TypeID: i64T, Offset: 64},
	})
	sigSel := pkgSel.AddFuncType([]goir.TypeID{bigT}, []goir.TypeID{i64T}, directive.CallConvGo, false)
	fbSel := pkgSel.NewFuncBuilder("example.com/bigsel.FieldB", sigSel)
	bs := fbSel.NewBlock()
	selB := bs.AddOp(goir.OpSelectN, i64T, ssa.NoValue, 1, 0, 0, fbSel.Param(0))
	bs.Set(goir.Ret(selB.ID()))
	pkgSel.AddFunc(fbSel)
	cguSel, err := lower.Run(pkgSel, nil, lower.Options{Target: spec, GCCaps: gc.GCModeCaps{}})
	if err != nil {
		t.Fatalf("lower.Run bigsel: %v", err)
	}
	irSel, err := llvm.EmitIR(cguSel, backend.Options{Target: spec, OptLevel: backend.OptO2})
	if err != nil {
		t.Fatalf("EmitIR bigsel: %v", err)
	}
	if !strings.Contains(irSel, "getelementptr inbounds") {
		t.Fatalf("expected inbounds GEP for large-aggregate OpSelectN:\n%s", irSel)
	}
}

func TestLowerWriteBarrierLeafTLSAndCoroFrameOpt(t *testing.T) {
	spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := goir.NewPackage("example.com/wbopt", spec.WordSize(), spec.PtrSize())
	i64T := pkg.AddBasicType(goir.TypeInt64)
	i32T := pkg.AddBasicType(goir.TypeInt32)
	uptrT := pkg.AddBasicType(goir.TypeUnsafePtr)
	strT := pkg.AddBasicType(goir.TypeString)
	ptrI64 := pkg.AddPointerType(i64T)
	ptrPtrI64 := pkg.AddPointerType(ptrI64)
	sliceT := pkg.AddSliceType(ptrI64)
	anyT := pkg.AddInterfaceType("", nil)
	onePtrT := pkg.AddStructType("example.com/wbopt.One", []goir.FieldDesc{{Name: "W", TypeID: i64T}, {Name: "P", TypeID: ptrI64}})
	twoPtrT := pkg.AddStructType("example.com/wbopt.Pair", []goir.FieldDesc{{Name: "A", TypeID: ptrI64}, {Name: "B", TypeID: ptrI64}})

	// 1. Single-pointer aggregates emit 1 gcWriteBarrier each (0 gcWriteBarrierRange).
	sigH := pkg.AddFuncType([]goir.TypeID{
		pkg.AddPointerType(strT), strT, pkg.AddPointerType(sliceT), sliceT,
		pkg.AddPointerType(anyT), anyT, pkg.AddPointerType(onePtrT), onePtrT,
	}, nil, directive.CallConvGo, false)
	fbH := pkg.NewFuncBuilder("example.com/wbopt.HeapSinglePtr", sigH)
	hb := fbH.NewBlock()
	_, m1 := hb.AddMemOp(goir.OpStore, fbH.InitMem(), 0, 0, 0, nil, fbH.Param(0), fbH.Param(1))
	_, m2 := hb.AddMemOp(goir.OpStore, m1.ID(), 0, 0, 0, nil, fbH.Param(2), fbH.Param(3))
	_, m3 := hb.AddMemOp(goir.OpStore, m2.ID(), 0, 0, 0, nil, fbH.Param(4), fbH.Param(5))
	_, _ = hb.AddMemOp(goir.OpStore, m3.ID(), 0, 0, 0, nil, fbH.Param(6), fbH.Param(7))
	hb.Set(goir.Ret())
	pkg.AddFunc(fbH)

	// 2. Leaf WB-only function drops dead TLS arg (2-arg WB hooks) and emits 0 runtime.tlsPtr.
	sigL := pkg.AddFuncType([]goir.TypeID{ptrPtrI64, ptrI64, pkg.AddPointerType(twoPtrT), twoPtrT, sliceT, sliceT}, nil, directive.CallConvGo, false)
	fbL := pkg.NewFuncBuilder("example.com/wbopt.LeafWB", sigL)
	lb := fbL.NewBlock()
	_, lm1 := lb.AddMemOp(goir.OpStore, fbL.InitMem(), 0, 0, 0, nil, fbL.Param(0), fbL.Param(1))
	_, lm2 := lb.AddMemOp(goir.OpStore, lm1.ID(), 0, 0, 0, nil, fbL.Param(2), fbL.Param(3))
	_, lm3 := lb.AddMemOp(goir.OpSliceCopy, lm2.ID(), 0, 0, 0, []goir.TypeID{i64T}, fbL.Param(4), fbL.Param(5))
	_, _ = lb.AddMemOp(goir.OpMemZero, lm3.ID(), 0, 0, 0, nil, fbL.Param(4))
	lb.Set(goir.Ret())
	pkg.AddFunc(fbL)

	// 3. Coroutine frame + $resume spills emit 0 write barriers.
	frameT := pkg.AddStructType("example.com/wbopt.Frame", []goir.FieldDesc{{Name: "C", TypeID: uptrT}, {Name: "S", TypeID: strT}})
	ptrFrame := pkg.AddPointerType(frameT)
	fbP := pkg.NewFuncBuilder("example.com/wbopt.CoroParent", pkg.AddFuncType([]goir.TypeID{strT}, nil, directive.CallConvGo, false))
	pb := fbP.NewBlock()
	cf, pm1 := pb.AddMemOp(goir.OpCoroAllocFrame, fbP.InitMem(), 64, 0, 0, []goir.TypeID{ptrFrame})
	fS := pb.AddOp(goir.OpFieldAddr, pkg.AddPointerType(strT), 0, 1, 0, 0, cf[0].ID())
	_, _ = pb.AddMemOp(goir.OpStore, pm1.ID(), 0, 0, 0, nil, fS.ID(), fbP.Param(0))
	pb.Set(goir.Ret())
	pkg.AddFunc(fbP)

	fbR := pkg.NewFuncBuilder("example.com/wbopt.CoroParent$resume", pkg.AddFuncType([]goir.TypeID{uptrT, uptrT, uptrT}, []goir.TypeID{i32T}, directive.CallConvGo, false))
	fbR.SetPolicy(goir.PolicyCoroResume)
	rb := fbR.NewBlock()
	fPtr := rb.AddOp(goir.OpConvert, ptrFrame, 0, 0, 0, ptrFrame, fbR.Param(1))
	rfS := rb.AddOp(goir.OpFieldAddr, pkg.AddPointerType(strT), 0, 1, 0, 0, fPtr.ID())
	zStr := rb.AddOp(goir.OpConstZero, strT, 0, 0, 0, 0)
	_, rm1 := rb.AddMemOp(goir.OpStore, fbR.InitMem(), 0, 0, 0, nil, rfS.ID(), zStr.ID())
	_, _ = rb.AddMemOp(goir.OpStore, rm1.ID(), 0, 0, 0, nil, rb.AddOp(goir.OpConvert, pkg.AddPointerType(strT), 0, 0, 0, pkg.AddPointerType(strT), fbR.Param(2)).ID(), zStr.ID())
	rb.Set(goir.Ret(rb.AddConstInt(i32T, 0).ID()))
	pkg.AddFunc(fbR)
	pkg.Freeze()

	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps(), InlineRuntimeHooks: true})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	fnH := cgu.Func("example.com/wbopt.HeapSinglePtr")
	singleWBs := countCallSym(fnH, "__llgo.inline.gcWriteBarrier") + countCallSym(fnH, "__llgo.inline.gcWriteBarrierCond") + countCallSym(fnH, "__llgo.pm.gcWriteBarrierCheck")
	rangeWBs := countCallSym(fnH, "__llgo.inline.gcWriteBarrierRange") + countCallSym(fnH, "__llgo.inline.gcWriteBarrierRangeCond") + countCallSym(fnH, "__llgo.pm.gcWriteBarrierRangeCheck")
	if singleWBs != 4 || rangeWBs != 0 {
		t.Fatalf("HeapSinglePtr WB counts = (%d, %d), want (4, 0)", singleWBs, rangeWBs)
	}
	fnL := cgu.Func("example.com/wbopt.LeafWB")
	if countCallSym(fnL, "runtime.tlsPtr") != 0 {
		t.Fatalf("LeafWB emitted unexpected runtime.tlsPtr")
	}
	wantWBArity := 2
	if lower.TargetSupportsSwiftSelfTLS(spec) {
		wantWBArity = 3
	}
	for bi := range fnL.NumBlocks() {
		b := fnL.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := fnL.Value(b.ValueID(vi))
			if v.Op == lir.OpCall && (v.AuxSym == "__llgo.inline.gcWriteBarrier" || v.AuxSym == "__llgo.inline.gcWriteBarrierRange" ||
				v.AuxSym == "__llgo.pm.gcWriteBarrierCheck" || v.AuxSym == "__llgo.pm.gcWriteBarrierRangeCheck") && v.NumArgs() != wantWBArity {
				t.Fatalf("%s arity = %d, want %d", v.AuxSym, v.NumArgs(), wantWBArity)
			}
		}
	}
	for _, sym := range []string{"example.com/wbopt.CoroParent", "example.com/wbopt.CoroParent$resume"} {
		fn := cgu.Func(sym)
		if countCallSym(fn, "__llgo.inline.gcWriteBarrier")+countCallSym(fn, "__llgo.inline.gcWriteBarrierCond")+
			countCallSym(fn, "__llgo.inline.gcWriteBarrierRange")+countCallSym(fn, "__llgo.inline.gcWriteBarrierRangeCond")+
			countCallSym(fn, "__llgo.pm.gcWriteBarrierCheck")+countCallSym(fn, "__llgo.pm.gcWriteBarrierRangeCheck") != 0 {
			t.Fatalf("%s emitted unexpected WB on coro frame/retOut store", sym)
		}
	}
}

func TestLowerMathBitsIntrinsicsAndFastMapLeaf(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch            string
		wantRoundFP, wantARM64F bool
	}{
		{"darwin", "arm64", true, true},
		{"linux", "amd64", false, false},
		{"wasip1", "wasm", true, false},
	} {
		spec, err := target.Resolve(tc.goos, tc.goarch, "")
		if err != nil {
			t.Fatal(err)
		}
		pkg := goir.NewPackage("example.com/intr", spec.WordSize(), spec.PtrSize())
		f64T, u64T, u32T, intT := pkg.AddBasicType(goir.TypeFloat64), pkg.AddBasicType(goir.TypeUint64), pkg.AddBasicType(goir.TypeUint32), pkg.AddBasicType(goir.TypeInt)
		fb := pkg.NewFuncBuilder("example.com/intr.All", pkg.AddFuncType([]goir.TypeID{f64T, u64T, u32T, intT}, []goir.TypeID{f64T}, directive.CallConvGo, false))
		b, m := fb.NewBlock(), fb.InitMem()
		call1 := func(sym string, resT goir.TypeID, arg ssa.ValueID) ssa.ValueID {
			res, nm := b.AddCall(m, pkg.AddSymbol(sym), []goir.TypeID{resT}, arg)
			m = nm.ID()
			return res[0].ID()
		}
		r1 := call1("math.Sqrt", f64T, fb.Param(0))
		r2 := call1("math.Abs", f64T, r1)
		r3 := call1("math.Floor", f64T, r2)
		_ = call1("math.Float64frombits", f64T, call1("math.Float64bits", u64T, r3))
		_ = call1("math/bits.TrailingZeros32", intT, fb.Param(2))
		_ = call1("math/bits.LeadingZeros64", intT, fb.Param(1))
		_ = call1("math/bits.OnesCount32", intT, fb.Param(2))
		_ = call1("math/bits.ReverseBytes64", u64T, fb.Param(1))
		_ = call1("math/bits.Reverse32", u32T, fb.Param(2))
		_, mRot := b.AddCall(m, pkg.AddSymbol("math/bits.RotateLeft32"), []goir.TypeID{u32T}, fb.Param(2), fb.Param(3))
		fmaRes, _ := b.AddCall(mRot.ID(), pkg.AddSymbol("math.FMA"), []goir.TypeID{f64T}, r3, fb.Param(0), r1)
		b.Set(goir.Ret(fmaRes[0].ID()))
		pkg.AddFunc(fb)
		pkg.Freeze()

		cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
		if err != nil {
			t.Fatalf("lower.Run: %v", err)
		}
		ir, err := llvm.EmitIR(cgu, backend.Options{Target: spec})
		if err != nil {
			t.Fatalf("EmitIR: %v", err)
		}
		for _, want := range []string{`@"llvm.sqrt.f64"`, `@"llvm.fabs.f64"`, `bitcast double`, `@"llvm.cttz.i32"`, `@"llvm.ctlz.i64"`, `@"llvm.ctpop.i32"`, `@"llvm.bswap.i64"`, `@"llvm.bitreverse.i32"`, `@"llvm.fshl.i32"`} {
			if !strings.Contains(ir, want) {
				t.Errorf("%s/%s missing %s", tc.goos, tc.goarch, want)
			}
		}
		if strings.Contains(ir, `@"llvm.floor.f64"`) != tc.wantRoundFP || strings.Contains(ir, `@"llvm.fma.f64"`) != tc.wantARM64F {
			t.Errorf("%s/%s unexpected floor/fma target gating", tc.goos, tc.goarch)
		}
	}

	// Read-only fast map lookup needs no shadow frame.
	spec, _ := target.Resolve("darwin", "arm64", "")
	pkg := buildMapPkg(t, spec, "example.com/mapleaf", `package mapleaf
func LookupOnly(ms map[string]int, mi map[int]int, k string, id int) int { return ms[k] + mi[id] }`)
	cgu, err := lower.Run(pkg, nil, lower.Options{Target: spec, GCCaps: gc.ProfilePrecise.Caps()})
	if err != nil {
		t.Fatalf("lower.Run mapleaf: %v", err)
	}
	fn := cgu.Func("example.com/mapleaf.LookupOnly")
	if countCallPrefix(fn, "runtime.gcPush") != 0 || countCallSym(fn, "runtime.mapaccess1_faststr") != 1 || countCallSym(fn, "runtime.mapaccess1_fast64") != 1 {
		t.Fatalf("LookupOnly unexpected shadow/fastmap counts: gcPush=%d faststr=%d fast64=%d",
			countCallPrefix(fn, "runtime.gcPush"), countCallSym(fn, "runtime.mapaccess1_faststr"), countCallSym(fn, "runtime.mapaccess1_fast64"))
	}
}
