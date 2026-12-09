package cl

import (
	"go/types"
	"testing"

	"github.com/xgo-dev/llgo/internal/optlevel"
	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/ssa"
)

func TestFixedSIMDInlineModuleBudget(t *testing.T) {
	arch, bridge := buildCallerFrameSSAProgram(t, "simd/archsimd", `package archsimd
type v128 struct { _ [0]func() }
type Float32x4 struct { tag v128; vals [4]float32 }
func (x Float32x4) Len() int { return 4 }
func LoadFloat32x4Array(s *[4]float32) Float32x4
func LoadFloat32x4(s []float32) Float32x4 { return LoadFloat32x4Array((*[4]float32)(s)) }
type Float64x2 struct { tag v128; vals [2]float64 }
//go:noinline
func (x Float64x2) Len() int { return 2 }
func Ordinary() int { return 1 }
`, "simd/internal/bridge", `package bridge
import "simd/archsimd"
type Float32x4 archsimd.Float32x4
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
	method := func(pkg *ssa.Package, recv string) *ssa.Function {
		return pkg.Prog.LookupMethod(pkg.Type(recv).Type(), pkg.Pkg, "Len")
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
				{method(arch, "Float32x4"), true}, {arch.Func("LoadFloat32x4"), true},
				{method(bridge, "Float32x4"), true}, {bridge.Func("LoadFloat32x4"), true},
				{method(arch, "Float64x2"), false}, {method(bridge, "Float32s"), false},
				{arch.Func("Ordinary"), false},
				{bridge.Func("LoadAlias"), false}, {bridge.Func("LoadTail"), false}, {bridge.Func("LoadIfFull"), false},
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
