package dag_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/lir"
)

// TestE2E_StdlibCompilerParity compiles and executes a native Go binary covering:
//  1. complex128 arithmetic (+, -, *, /, unary -), comparisons (==, !=),
//     signed zeros, extreme Smith-scaled magnitudes, Inf, and NaN cases.
//  2. complex64 arithmetic, comparisons, builtins (real, imag, complex), and
//     conversions (complex64 <-> complex128).
//  3. math/cmplx functions (Abs, Phase, Conj, Sqrt, Exp, Log, Sin, Cos, Tan, Cot, Pow, IsInf, IsNaN).
//  4. strconv.ParseComplex and strconv.FormatComplex (64-bit and 128-bit).
//  5. encoding/binary early bounds checks and panicking leaf defer/recover unwind protection.
//  6. sort.Interface embedded-slice wrapper + elided pointer composite literals (Example_sortWrapper).
//  7. math/bits intrinsic and full-width arithmetic parity vs stock Go.
func TestE2E_StdlibCompilerParity(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/stdlib-compiler-parity\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", stdlibCompilerParityMainSrc)

	wantOut := string(runStockGoRunRaw(t, modDir))

	binPath := filepath.Join(t.TempDir(), "stdlib-compiler-parity")
	cfg := build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}

	res, err := drv.Build(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("dag Build failed: %v", err)
	}
	gotOut := string(runNativeBinaryRaw(t, res.OutputPath))
	if gotOut != wantOut {
		t.Fatalf("native output mismatch vs stock Go:\n--- want (stock go) ---\n%s\n--- got (llgo) ---\n%s", wantOut, gotOut)
	}

	// Verify lowered LIR CGU for encoding/binary early bounds checks under defer/recover:
	// panicking leaf calls (__llgo_spec_binary_le_uint64, inlined PutUint64's checkBounds,
	// and leafShl) must use BlockInvoke (never FlagNoUnwind) so runtime panics are caught
	// by defer recover().
	arts, _, err := drv.InspectPackages(context.Background(), cfg, false, ".")
	if err != nil {
		t.Fatalf("dag InspectPackages failed: %v", err)
	}
	mainArt := arts["main"]
	if mainArt == nil {
		mainArt = arts["example.com/stdlib-compiler-parity"]
	}
	if mainArt == nil || mainArt.CGU == nil || mainArt.IR == "" {
		t.Fatalf("missing inspected CGU/IR for main package")
	}
	assertCGUFuncInvokes(t, mainArt.CGU, "main.testBinaryEarlyBoundsUint64", "__llgo_spec_binary_le_uint64")
	assertCGUFuncInvokes(t, mainArt.CGU, "main.testBinaryEarlyBoundsPutUint64", "checkBounds")
	assertCGUFuncInvokes(t, mainArt.CGU, "main.testLeafShiftRecover", "leafShl")
}

func assertCGUFuncInvokes(t *testing.T, cgu *lir.CGU, fnSym, calleeSubstr string) {
	t.Helper()
	fn := cgu.Func(fnSym)
	if fn == nil {
		t.Fatalf("missing LIR function %s in CGU", fnSym)
	}
	wantLower := strings.ToLower(calleeSubstr)
	invoked := 0
	var seen []string
	for bi := range fn.NumBlocks() {
		b := fn.BlockAt(bi)
		var invokeCtrlID int
		if b.Kind() == lir.BlockInvoke && b.NumControls() == 1 {
			cv := fn.Value(b.Control(0))
			invokeCtrlID = int(cv.ID)
			seen = append(seen, cv.AuxSym)
			if strings.Contains(strings.ToLower(cv.AuxSym), wantLower) {
				if cv.HasFlag(lir.FlagNoUnwind) {
					t.Fatalf("%s invoked %s with FlagNoUnwind set", fnSym, cv.AuxSym)
				}
				invoked++
			}
		}
		for vi := range b.NumValues() {
			v := b.Value(vi)
			if v.Op == lir.OpCall && int(v.ID) != invokeCtrlID && strings.Contains(strings.ToLower(v.AuxSym), wantLower) {
				t.Fatalf("%s called %s without BlockInvoke (flags=%#x)", fnSym, v.AuxSym, v.Flags)
			}
		}
	}
	if invoked == 0 {
		t.Fatalf("%s had no BlockInvoke matching callee %q (seen invokes: %v)", fnSym, calleeSubstr, seen)
	}
}

const stdlibCompilerParityMainSrc = `package main

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"math/cmplx"
	"sort"
	"strconv"
)

func fmtF64(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	return fmt.Sprintf("0x%016x", math.Float64bits(f))
}

func fmtF32(f float32) string {
	if math.IsNaN(float64(f)) {
		return "NaN"
	}
	return fmt.Sprintf("0x%08x", math.Float32bits(f))
}

//go:noinline
func c128Ops(a, b complex128) (complex128, complex128, complex128, complex128, complex128, bool, bool) {
	return a + b, a - b, a * b, a / b, -a, a == b, a != b
}

//go:noinline
func c64Ops(a, b complex64) (complex64, complex64, complex64, complex64, complex64, bool, bool) {
	return a + b, a - b, a * b, a / b, -a, a == b, a != b
}

//go:noinline
func leafShl(x uint64, n int) uint64 { return x << n }

//go:noinline
func leafShr(x int64, n int) int64 { return x >> n }

//go:noinline
func testLeafShiftRecover() (panicked bool) {
	defer func() {
		panicked = recover() != nil
	}()
	_ = leafShl(1, -1)
	return false
}

//go:noinline
func testLeafShrRecover() (panicked bool) {
	defer func() {
		panicked = recover() != nil
	}()
	_ = leafShr(-1, -1)
	return false
}

//go:noinline
func testBinaryEarlyBoundsUint64(short bool) (panicked bool) {
	defer func() {
		panicked = recover() != nil
	}()
	b := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	if short {
		_ = binary.LittleEndian.Uint64(b[:4])
	} else {
		if binary.LittleEndian.Uint64(b[:8]) != 0x0807060504030201 {
			panic("bad little-endian uint64")
		}
	}
	return false
}

//go:noinline
func testBinaryEarlyBoundsPutUint64(short bool) (panicked bool) {
	defer func() {
		panicked = recover() != nil
	}()
	var b [8]byte
	if short {
		binary.LittleEndian.PutUint64(b[:4], 0x0102030405060708)
	} else {
		binary.LittleEndian.PutUint64(b[:8], 0x0102030405060708)
		if binary.BigEndian.Uint64(b[:8]) != 0x0807060504030201 {
			panic("bad big-endian roundtrip")
		}
	}
	return false
}

type Grams int

func (g Grams) String() string { return fmt.Sprintf("%dg", int(g)) }

type Organ struct {
	Name   string
	Weight Grams
}

type Organs []*Organ

func (s Organs) Len() int      { return len(s) }
func (s Organs) Swap(i, j int) { s[i], s[j] = s[j], s[i] }

type ByName struct{ Organs }

func (s ByName) Less(i, j int) bool { return s.Organs[i].Name < s.Organs[j].Name }

type ByWeight struct{ Organs }

func (s ByWeight) Less(i, j int) bool { return s.Organs[i].Weight < s.Organs[j].Weight }

func main() {
	// 1. Complex128 arithmetic, comparisons, conversions, Inf/NaN/zero/Smith scaling
	negZero := math.Copysign(0, -1)
	c128Pairs := [][2]complex128{
		{complex(3, 4), complex(1, -2)},
		{complex(-2.5, 1.5), complex(0.5, 0.5)},
		{complex(1, 2), complex(0, 0)},
		{complex(1, 2), complex(negZero, 0)},
		{complex(0, 0), complex(0, 0)},
		{complex(math.Inf(1), 0), complex(1, 2)},
		{complex(math.Inf(1), math.NaN()), complex(1, 0)},
		{complex(1, 2), complex(math.Inf(1), 0)},
		{complex(1, 2), complex(math.Inf(1), math.NaN())},
		{complex(math.Inf(1), 0), complex(math.Inf(1), 0)},
		{complex(math.NaN(), 1), complex(math.NaN(), 1)},
		{complex(0, negZero), complex(negZero, 0)},
	}
	for i, p := range c128Pairs {
		add, sub, mul, div, neg, eq, ne := c128Ops(p[0], p[1])
		fmt.Printf("c128[%d] add=(%s,%s) sub=(%s,%s) mul=(%s,%s) div=(%s,%s) neg=(%s,%s) eq=%v ne=%v\n",
			i,
			fmtF64(real(add)), fmtF64(imag(add)),
			fmtF64(real(sub)), fmtF64(imag(sub)),
			fmtF64(real(mul)), fmtF64(imag(mul)),
			fmtF64(real(div)), fmtF64(imag(div)),
			fmtF64(real(neg)), fmtF64(imag(neg)),
			eq, ne)
	}
	// Smith-scaled overflow/underflow-free complex128/complex64 division (avoiding FMA-dependent mul).
	_, _, _, divHuge128, _, _, _ := c128Ops(complex(1e300, 1e300), complex(1e300, 1e300))
	_, _, _, divTiny128, _, _, _ := c128Ops(complex(1e-300, -1e-300), complex(1e-300, 1e-300))
	_, _, _, divMax32, _, _, _ := c64Ops(complex(float32(math.MaxFloat32), float32(math.MaxFloat32)), complex(float32(math.MaxFloat32), float32(math.MaxFloat32)))
	fmt.Printf("smithDiv huge=(%s,%s) tiny=(%s,%s) c64=(%s,%s)\n",
		fmtF64(real(divHuge128)), fmtF64(imag(divHuge128)),
		fmtF64(real(divTiny128)), fmtF64(imag(divTiny128)),
		fmtF32(real(divMax32)), fmtF32(imag(divMax32)))

	// 2. Complex64 arithmetic, comparisons, conversions
	c64Pairs := [][2]complex64{
		{complex(float32(3), float32(4)), complex(float32(1), float32(-2))},
		{complex(float32(1), float32(2)), complex(float32(0), float32(0))},
		{complex(float32(1), float32(2)), complex(float32(math.Inf(1)), float32(0))},
		{complex(float32(math.Inf(-1)), float32(0)), complex(float32(2), float32(-1))},
		{complex(float32(math.NaN()), float32(1)), complex(float32(math.NaN()), float32(1))},
	}
	for i, p := range c64Pairs {
		add, sub, mul, div, neg, eq, ne := c64Ops(p[0], p[1])
		fmt.Printf("c64[%d] add=(%s,%s) sub=(%s,%s) mul=(%s,%s) div=(%s,%s) neg=(%s,%s) eq=%v ne=%v\n",
			i,
			fmtF32(real(add)), fmtF32(imag(add)),
			fmtF32(real(sub)), fmtF32(imag(sub)),
			fmtF32(real(mul)), fmtF32(imag(mul)),
			fmtF32(real(div)), fmtF32(imag(div)),
			fmtF32(real(neg)), fmtF32(imag(neg)),
			eq, ne)
	}
	cConv64 := complex64(complex(1.25, -2.5))
	cConv128 := complex128(cConv64)
	fmt.Printf("conv64=(%s,%s) conv128=(%s,%s)\n",
		fmtF32(real(cConv64)), fmtF32(imag(cConv64)),
		fmtF64(real(cConv128)), fmtF64(imag(cConv128)))

	// 3. math/cmplx functions (formatted to 12 digits so cross-target FMA rounding is deterministic)
	z := complex(1.25, -0.75)
	fmt.Printf("cmplx abs=%.12f phase=%.12f conj=(%.6f,%.6f) sqrt=(%.12f,%.12f)\n",
		cmplx.Abs(z), cmplx.Phase(z), real(cmplx.Conj(z)), imag(cmplx.Conj(z)),
		real(cmplx.Sqrt(z)), imag(cmplx.Sqrt(z)))
	fmt.Printf("cmplx exp=(%.12f,%.12f) log=(%.12f,%.12f) sin=(%.12f,%.12f) cos=(%.12f,%.12f)\n",
		real(cmplx.Exp(z)), imag(cmplx.Exp(z)),
		real(cmplx.Log(z)), imag(cmplx.Log(z)),
		real(cmplx.Sin(z)), imag(cmplx.Sin(z)),
		real(cmplx.Cos(z)), imag(cmplx.Cos(z)))
	fmt.Printf("cmplx tan=(%.12f,%.12f) cot=(%.12f,%.12f) pow=(%.12f,%.12f) inf=%v nan=%v\n",
		real(cmplx.Tan(z)), imag(cmplx.Tan(z)),
		real(cmplx.Cot(z)), imag(cmplx.Cot(z)),
		real(cmplx.Pow(z, complex(2, 1))), imag(cmplx.Pow(z, complex(2, 1))),
		cmplx.IsInf(cmplx.Inf()), cmplx.IsNaN(cmplx.NaN()))

	// 4. strconv ParseComplex & FormatComplex
	for _, s := range []string{"1+2i", "-3.5-4.25i", "NaN+Infi", "-0-0i", "1e20-2e-20i"} {
		c128, err128 := strconv.ParseComplex(s, 128)
		c64, err64 := strconv.ParseComplex(s, 64)
		fmt.Printf("strconv(%q) 128=(%s,%s,%v,%s) 64=(%s,%s,%v,%s)\n",
			s,
			fmtF64(real(c128)), fmtF64(imag(c128)), err128, strconv.FormatComplex(c128, 'g', -1, 128),
			fmtF64(real(c64)), fmtF64(imag(c64)), err64, strconv.FormatComplex(c64, 'g', -1, 64))
	}

	// 5. Panicking leaf recovery + encoding/binary happy and panicking early-bounds paths
	fmt.Printf("recover leafShl=%v leafShr=%v binOK=%v,%v binPanic=%v,%v\n",
		testLeafShiftRecover(), testLeafShrRecover(),
		testBinaryEarlyBoundsUint64(false), testBinaryEarlyBoundsPutUint64(false),
		testBinaryEarlyBoundsUint64(true), testBinaryEarlyBoundsPutUint64(true))

	// 6. sort.Example_sortWrapper + elided pointer composite literals
	s := []*Organ{
		{"brain", 1340},
		{"heart", 290},
		{"liver", 1494},
		{"pancreas", 131},
		{"prostate", 62},
		{"spleen", 162},
	}
	sort.Sort(ByWeight{s})
	for _, o := range s {
		fmt.Printf("byWeight:%s:%v\n", o.Name, o.Weight)
	}
	sort.Sort(ByName{s})
	for _, o := range s {
		fmt.Printf("byName:%s:%v\n", o.Name, o.Weight)
	}
	arrPtrs := [2]*Organ{{"alpha", 10}, {}}
	mapPtrs := map[string]*Organ{"k": {"beta", 20}}
	sliceArrPtrs := []*[2]int{{11, 22}, {33, 44}}
	fmt.Printf("elided:%s:%v:%v:%s:%v:%d:%d\n",
		arrPtrs[0].Name, arrPtrs[0].Weight, arrPtrs[1] != nil,
		mapPtrs["k"].Name, mapPtrs["k"].Weight,
		sliceArrPtrs[0][1], sliceArrPtrs[1][0])

	// 7. math/bits parity
	hi64, lo64 := bits.Mul64(0x123456789abcdef0, 0xfedcba9876543210)
	q64, r64 := bits.Div64(hi64, lo64+7, 0xfedcba9876543210)
	rem64 := bits.Rem64(hi64, lo64+7, 0xfedcba9876543210)
	hi32, lo32 := bits.Mul32(0x12345678, 0x9abcdef0)
	q32, r32 := bits.Div32(hi32, lo32+5, 0x9abcdef0)
	rem32 := bits.Rem32(hi32, lo32+5, 0x9abcdef0)
	add64, c64 := bits.Add64(math.MaxUint64, 5, 1)
	sub64, b64 := bits.Sub64(3, 5, 1)
	fmt.Printf("bits64:%x:%x:%x:%x:%x:%x:%x:%x:%x\n", hi64, lo64, q64, r64, rem64, add64, c64, sub64, b64)
	fmt.Printf("bits32:%x:%x:%x:%x:%x\n", hi32, lo32, q32, r32, rem32)
	fmt.Printf("bitsOps:%d:%d:%d:%x:%x:%x:%x:%d\n",
		bits.LeadingZeros64(0x00012345),
		bits.TrailingZeros64(0x12340000),
		bits.OnesCount64(0xdeadbeefcafebabe),
		bits.RotateLeft64(0x123456789abcdef0, 13),
		bits.RotateLeft64(0x123456789abcdef0, -13),
		bits.Reverse64(0x123456789abcdef0),
		bits.ReverseBytes64(0x123456789abcdef0),
		bits.Len64(0x00100000))
}
`
