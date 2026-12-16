package cl

import (
	"go/types"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/optlevel"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	"golang.org/x/tools/go/ssa"
)

func TestSIMDIntrinsicInlineCost(t *testing.T) {
	arch, caller := buildCallerFrameSSAProgram(t, "simd/archsimd", `package archsimd
type v128 struct { _ [0]func() }
type Int32x4 struct { tag v128; vals [4]int32 }
type Uint32x4 struct { tag v128; vals [4]uint32 }
type Mask32x4 struct { tag v128; vals [4]int32 }
func LoadInt32x4Array(p *[4]int32) Int32x4
func (x Int32x4) StoreArray(p *[4]int32)
func (x Int32x4) ToBits() Uint32x4
func (x Int32x4) ShiftAllLeft(n uint64) Int32x4
func (x Int32x4) Xor(y Int32x4) Int32x4
func (x Int32x4) Greater(y Int32x4) Mask32x4
func (x Mask32x4) ToBits() uint8
func (x Int32x4) ConvertToUint32() Uint32x4
func ClearAVXUpperBits()
//go:noinline
func (x Uint32x4) BitsToInt32() Int32x4 { return Int32x4{} }
func Cast(x Int32x4) Uint32x4 { return x.ToBits() }
func Copy(dst, src *[4]int32) { LoadInt32x4Array(src).StoreArray(dst) }
func Compare(x, y Int32x4) Mask32x4 { return x.Xor(y.ShiftAllLeft(31)).Greater(y) }
func Pack(x Mask32x4) uint8 { return x.ToBits() }
func Convert(x Int32x4) Uint32x4 { return x.ConvertToUint32() }
func Clear() { ClearAVXUpperBits() }
func Body(x Uint32x4) Int32x4 { return x.BitsToInt32() }
`, "example.com/caller", `package caller
import "simd/archsimd"
func External(x archsimd.Int32x4) archsimd.Uint32x4 { return x.ToBits() }
`)
	facts := newInlineFacts()
	if got := facts.cost(arch.Func("Cast")); got != 2 {
		t.Errorf("bitcast and return cost %d, want 2", got)
	}
	if got := facts.cost(arch.Func("Copy")); got != 3 {
		t.Errorf("load, store and return cost %d, want 3", got)
	}
	if got := facts.cost(arch.Func("Compare")); got != 4 {
		t.Errorf("shift, xor, comparison and return cost %d, want 4", got)
	}
	for _, fn := range []*ssa.Function{
		arch.Func("Pack"), arch.Func("Convert"), arch.Func("Clear"),
		arch.Func("Body"), caller.Func("External"),
	} {
		if got := facts.cost(fn); got != inlineCallCost+2 {
			t.Errorf("%s cost %d, want %d", fn, got, inlineCallCost+2)
		}
	}
}

func TestFixedSIMDInlineModuleBudget(t *testing.T) {
	arch, bridge := buildCallerFrameSSAProgram(t, "simd/archsimd", `package archsimd
type v128 struct { _ [0]func() }
type Float32x4 struct { tag v128; vals [4]float32 }
func (x Float32x4) Len() int { return 4 }
func (x Float32x4) Add(y Float32x4) Float32x4
func Add(x,y Float32x4) Float32x4
func (x Float32x4) Mul(y Float32x4) Float32x4
func (x Float32x4) Sub(y Float32x4) Float32x4
func LoadFloat32x4Array(s *[4]float32) Float32x4
func LoadFloat32x4(s []float32) Float32x4 { return LoadFloat32x4Array((*[4]float32)(s)) }
type Float64x2 struct { tag v128; vals [2]float64 }
//go:noinline
func (x Float64x2) Len() int { return 2 }
func Ordinary() int { return 1 }
`, "simd/internal/bridge", `package bridge
import "simd/archsimd"
type Float32x4 archsimd.Float32x4
func Add(x,y Float32x4) Float32x4 { return Float32x4(archsimd.Add(archsimd.Float32x4(x),archsimd.Float32x4(y))) }
func (x Float32x4) Add(y Float32x4) Float32x4 { return Float32x4(archsimd.Float32x4(x).Add(archsimd.Float32x4(y))) }
//go:noinline
func (x Float32x4) Mul(y Float32x4) Float32x4 { return Float32x4(archsimd.Float32x4(x).Mul(archsimd.Float32x4(y))) }
var enabled bool
func (x Float32x4) Sub(y Float32x4) Float32x4 {
    if enabled { return Float32x4(archsimd.Float32x4(x).Sub(archsimd.Float32x4(y))) }
    return x
}
func (x Float32x4) Len() int { return archsimd.Float32x4(x).Len() }
func LoadFloat32x4(s []float32) Float32x4 { return Float32x4(archsimd.LoadFloat32x4(s)) }
// These are not direct same-name forwarders: each one changes which
// operation is called, the argument passed to it, or when it runs.
func LoadAlias(s []float32) Float32x4 { return Float32x4(archsimd.LoadFloat32x4(s)) }
func LoadTail(s []float32) Float32x4 { return Float32x4(archsimd.LoadFloat32x4(s[1:])) }
func LoadIfFull(s []float32) Float32x4 {
    if len(s) >= 4 { return Float32x4(archsimd.LoadFloat32x4(s)) }
    return Float32x4{}
}
type Float32s [1]float32
func (x Float32s) Len() int { return 1 }
`)
	method := func(pkg *ssa.Package, recv, name string) *ssa.Function {
		return pkg.Prog.LookupMethod(pkg.Type(recv).Type(), pkg.Pkg, name)
	}
	// A profile-hot ordinary function still needs room in the module budget.
	profiled := Options{PGO: writeInlineProfile(t, "simd/archsimd.Ordinary", "simd/archsimd.Float64x2.Len")}
	for _, mode := range []struct {
		name    string
		level   optlevel.Level
		options Options
		budget  int
	}{
		{"O2", optlevel.O2, Options{}, inlineModuleBudget},
		{"Os", optlevel.Os, Options{}, inlineModuleBudget},
		{"O2/PGO", optlevel.O2, profiled, inlinePGOModuleBudget},
		{"Os/PGO", optlevel.Os, profiled, inlinePGOModuleBudget},
	} {
		t.Run(mode.name, func(t *testing.T) {
			level := mode.level
			prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64", OptLevel: level})
			defer prog.Dispose()
			root := prog.NewPackage("root", "example.com/root")
			defer root.Module().Dispose()
			ctx := &context{prog: prog, pkg: root, goProg: arch.Prog, inlineFacts: newInlineFacts(),
				loaded:     map[*types.Package]*pkgInfo{arch.Pkg: {kind: PkgNormal}, bridge.Pkg: {kind: PkgNormal}},
				inlineCost: mode.budget, options: mode.options}
			for _, test := range []struct {
				fn    *ssa.Function
				fixed bool
			}{
				{method(arch, "Float32x4", "Len"), true}, {arch.Func("LoadFloat32x4"), true},
				{method(bridge, "Float32x4", "Len"), true}, {bridge.Func("LoadFloat32x4"), true},
				{method(arch, "Float64x2", "Len"), false}, {method(bridge, "Float32s", "Len"), false},
				{arch.Func("Ordinary"), false},
				{bridge.Func("LoadAlias"), false}, {bridge.Func("LoadTail"), false}, {bridge.Func("LoadIfFull"), false},
				{method(bridge, "Float32x4", "Add"), true},
				{bridge.Func("Add"), false},
				{method(bridge, "Float32x4", "Mul"), false},
				{method(bridge, "Float32x4", "Sub"), false},
			} {
				ctx.importInlineBody(test.fn)
				if got, want := ctx.inlineImports[test.fn] != 0, test.fixed && level == optlevel.O2; got != want {
					t.Errorf("imported %v = %v, want %v", test.fn, got, want)
				}
			}
			if ctx.inlineCost != mode.budget {
				t.Errorf("fixed wrappers consumed module budget: cost=%d", ctx.inlineCost)
			}
		})
	}
}

func TestFixedSIMDBridgeLoopPhi(t *testing.T) {
	_, bridge := buildCallerFrameSSAProgram(t, "simd/archsimd", `package archsimd
type v128 struct { _ [0]func() }
type Tag128 = v128
type Float32x4 struct { tag v128; vals [4]float32 }
type Float64x2 struct { Tag v128; Lanes [2]float64 }
type Mask32x4 struct { tag v128; vals [4]int32 }
func (x Float32x4) Add(y Float32x4) Float32x4
`, "simd/internal/bridge", `package bridge
import ("simd/archsimd"; "unsafe")
type Float32x4 archsimd.Float32x4
func (x Float32x4) Add(y Float32x4) Float32x4 {
	return Float32x4(archsimd.Float32x4(x).Add(archsimd.Float32x4(y)))
}
//go:noinline
func Keep(x Float32x4) Float32x4 { return x }
func Loop(a, b Float32x4, n int, out *Float32x4) Float32x4 {
	for i := 0; i < n; i++ {
		if i&1 == 0 { a = a.Add(b) } else { a = Keep(b) }
		b = b.Add(a)
	}
	*out = b
	return Keep(a)
}
func Branch(a, b Float32x4, choose bool) Float32x4 {
	if choose { a = b }
	return Keep(a)
}
type Mask32x4 archsimd.Mask32x4
func MaskLoop(a,b Mask32x4, nbytes int) Mask32x4 {
    for i:=0; i<nbytes; i+=int(unsafe.Sizeof(a)) { a,b=b,a }
    return a
}
type Other Float32x4
func OtherLoop(a, b Other, n int) Other {
	for i := 0; i < n; i++ { a, b = b, a }
	return a
}
type Float64x2 struct { Tag archsimd.Tag128; Lanes [2]float64; Extra int32 }
func MismatchLoop(a, b Float64x2, n int) Float64x2 {
	for i := 0; i < n; i++ { a, b = b, a }
	return a
}
`)
	for _, level := range []optlevel.Level{optlevel.O2, optlevel.O3, optlevel.Os} {
		t.Run(level.String(), func(t *testing.T) {
			prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "arm64", OptLevel: level})
			defer prog.Dispose()
			pkg, err := NewPackage(prog, bridge, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer pkg.Module().Dispose()
			mod := pkg.Module()
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"Loop", "Branch", "OtherLoop", "MaskLoop", "MismatchLoop"} {
				fn := mustNamedFunction(t, mod, "simd/internal/bridge."+name)
				var vectorHeader llvm.BasicBlock
				if name == "Loop" && (level == optlevel.O2 || level == optlevel.O3) {
					// Loop enters the for header unconditionally before branching on i.
					entryBranch := fn.EntryBasicBlock().LastInstruction()
					if entryBranch.InstructionOpcode() != llvm.UncondBr || entryBranch.SuccessorsCount() != 1 {
						t.Fatalf("unexpected Loop entry: %s", entryBranch)
					}
					vectorHeader = entryBranch.Successor(0)
				}
				for _, block := range fn.BasicBlocks() {
					want := 0
					if block == vectorHeader {
						want = 2 // a and b
					}
					got := 0
					for phi := block.FirstInstruction(); !phi.IsNil() && phi.InstructionOpcode() == llvm.PHI; phi = llvm.NextInstruction(phi) {
						if phi.Type().TypeKind() == llvm.VectorTypeKind {
							got++
							if phi.Type() != llvm.VectorType(mod.Context().FloatType(), 4) {
								t.Errorf("%s has unexpected vector PHI: %s", name, phi)
							}
						}
					}
					if got != want {
						t.Errorf("%s block %s has %d vector PHIs, want %d", name, block.AsValue().Name(), got, want)
					}
				}
				if strings.Contains(fn.GlobalValueType().String(), "<4 x float>") {
					t.Errorf("%s exposes loop vector representation in its signature", name)
				}
			}
			if !strings.Contains(mustNamedFunction(t, mod, "simd/internal/bridge.Loop").String(), "simd/internal/bridge.Keep") {
				t.Fatal("lost the original non-inlined bridge call")
			}
		})
	}
}
