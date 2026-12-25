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
