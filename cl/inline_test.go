package cl

import (
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/pprof/profile"
	"github.com/xgo-dev/llgo/cl/blocks"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/pgo"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
	gossa "golang.org/x/tools/go/ssa"
)

func TestCrossPackageInlineBodies(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", `package dep
func add(x, y uint64) uint64 { return x + y }
func Sum(x, y uint64) uint64 { return add(x, y) + 2 }
func Split(x uint64) (uint64, bool) { return x + 1, x > 3 }
func Branch(x int) int { if x < 0 { return -x }; return x + 5 }
//go:noinline
func Kept(x uint64) uint64 { return x + 1 }
func Recursive(x uint64) uint64 { if x == 0 { return 0 }; return Recursive(x-1) }
`, "example.com/root", `package root
import "example.com/dep"
func Sum(x, y uint64) uint64 { return dep.Sum(x, y) }
func Split(x uint64) (uint64, bool) { return dep.Split(x) }
func Branch(x int) int { return dep.Branch(x) }
func Kept(x uint64) uint64 { return dep.Kept(x) }
func Recursive(x uint64) uint64 { return dep.Recursive(x) }
var Value = dep.Sum
var KeptValue = dep.Kept
`)
	for _, target := range []llssa.Target{
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "windows", GOARCH: "386"},
		{GOOS: "linux", GOARCH: "arm64"},
		{GOOS: "wasip1", GOARCH: "wasm"},
	} {
		t.Run(target.GOOS+"/"+target.GOARCH, func(t *testing.T) {
			prog := newLLSSAProgForTarget(t, &target)
			defer prog.Dispose()
			tracking := NewCallerTracking()
			tracking.Precompute([]*gossa.Package{dep, root})
			owner, _, err := NewPackageExWithEmbed(prog, tracking, nil, nil, dep, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Module().Dispose()
			pkg, _, err := NewPackageExWithEmbed(prog, tracking, nil, nil, root, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			mod := pkg.Module()
			defer mod.Dispose()
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"Sum", "Split", "Branch", "add"} {
				fn := mustNamedFunction(t, mod, "example.com/dep."+name)
				if fn.IsDeclaration() || fn.Linkage() != llvm.AvailableExternallyLinkage {
					t.Fatalf("missing optimization-only definition: %s", fn.String())
				}
			}
			for _, name := range []string{"Kept", "Recursive"} {
				if !mustNamedFunction(t, mod, "example.com/dep."+name).IsDeclaration() {
					t.Fatalf("ineligible body %s imported", name)
				}
			}
			noinline := llvm.AttributeKindID("noinline")
			for _, m := range []llvm.Module{owner.Module(), mod} {
				if mustNamedFunction(t, m, "example.com/dep.Kept").GetEnumFunctionAttribute(noinline).IsNil() {
					t.Fatal("go:noinline missing on definition or importing declaration")
				}
			}
			if fn := mustNamedFunction(t, owner.Module(), "example.com/dep.Sum"); fn.IsDeclaration() || fn.Linkage() != llvm.ExternalLinkage {
				t.Fatal("import changed defining package's real entry")
			}
			if !strings.Contains(mod.NamedGlobal("example.com/root.Value").String(), "example.com/dep.Sum") {
				t.Fatal("function value lost canonical entry")
			}
			runModulePasses(t, prog, mod, "default<O2>")
			for _, name := range []string{"Sum", "Split", "Branch"} {
				if ir := mustNamedFunction(t, mod, "example.com/root."+name).String(); strings.Contains(ir, "call ") {
					t.Fatalf("cross-package call survived optimization:\n%s", ir)
				}
			}
			for _, name := range []string{"Kept", "Recursive"} {
				if ir := mustNamedFunction(t, mod, "example.com/root."+name).String(); !strings.Contains(ir, "example.com/dep."+name) {
					t.Fatalf("ineligible call disappeared:\n%s", ir)
				}
			}
			// Link copies of both package modules, then run the full LTO
			// optimizer: noinline must hold after the real body becomes visible.
			owner.Module().SetDataLayout(prog.DataLayout())
			owner.Module().SetTarget(target.Spec().Triple)
			clone := func(input llvm.Module) llvm.Module {
				path := filepath.Join(t.TempDir(), "module.ll")
				if err := os.WriteFile(path, []byte(input.String()), 0600); err != nil {
					t.Fatal(err)
				}
				buf, err := llvm.NewMemoryBufferFromFile(path)
				if err != nil {
					t.Fatal(err)
				}
				ctx := input.Context()
				copy, err := ctx.ParseIR(buf)
				if err != nil {
					t.Fatal(err)
				}
				return copy
			}
			linked := clone(mod)
			defer linked.Dispose()
			if err := llvm.LinkModules(linked, clone(owner.Module())); err != nil {
				t.Fatal(err)
			}
			runModulePasses(t, prog, linked, "lto<O2>")
			if ir := mustNamedFunction(t, linked, "example.com/root.Kept").String(); !strings.Contains(ir, "example.com/dep.Kept") {
				t.Fatalf("LTO inlined go:noinline function:\n%s", ir)
			}
			buf, err := prog.TargetMachine().EmitToMemoryBuffer(mod, llvm.AssemblyFile)
			if err != nil {
				t.Fatal(err)
			}
			buf.Dispose()
		})
	}
}

func TestCrossPackageInlineDeferredToLTO(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", `package dep
type T int64
func Add(x int64) int64 { return x + 1 }
func (x T) Add() int64 { return int64(x) + 2 }
//go:noinline
func (x T) Kept() int64 { return int64(x) + 3 }
`, "example.com/root", `package root
import "example.com/dep"
func Function(x int64) int64 { return dep.Add(x) }
func Method(x dep.T) int64 { return x.Add() }
func Kept(x dep.T) int64 { return x.Kept() }
`)
	prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64"})
	defer prog.Dispose()
	options := Options{DisableInlineBodyImports: true, PGO: writeInlineProfile(t, "example.com/dep.Add")}
	pkg, _, err := NewPackageExWithEmbedMetaOptions(prog, nil, nil, nil, root, nil, nil, false, options)
	if err != nil {
		t.Fatal(err)
	}
	mod := pkg.Module()
	defer mod.Dispose()
	for _, name := range []string{"Add", "T.Add", "T.Kept"} {
		if fn := mustNamedFunction(t, mod, "example.com/dep."+name); !fn.IsDeclaration() {
			t.Fatalf("body imported before LTO: %s", fn.String())
		}
	}
	runModulePasses(t, prog, mod, "lto-pre-link<O2>")
	owner, _, err := NewPackageExWithEmbedMetaOptions(prog, nil, nil, nil, dep, nil, nil, false, options)
	if err != nil {
		t.Fatal(err)
	}
	if fn := mustNamedFunction(t, owner.Module(), "example.com/dep.Add"); !fn.GetEnumFunctionAttribute(llvm.AttributeKindID("alwaysinline")).IsNil() {
		t.Fatalf("PGO forced an owning definition under Full LTO:\n%s", fn)
	}
	runModulePasses(t, prog, owner.Module(), "lto-pre-link<O2>")
	// LinkModules consumes the source module, including on failure.
	if err := llvm.LinkModules(mod, owner.Module()); err != nil {
		t.Fatal(err)
	}
	runModulePasses(t, prog, mod, "lto<O2>")
	for _, name := range []string{"Function", "Method"} {
		if ir := mustNamedFunction(t, mod, "example.com/root."+name).String(); strings.Contains(ir, "call ") {
			t.Fatalf("LTO did not inline %s:\n%s", name, ir)
		}
	}
	if ir := mustNamedFunction(t, mod, "example.com/root.Kept").String(); !strings.Contains(ir, "example.com/dep.T.Kept") {
		t.Fatalf("LTO inlined go:noinline method:\n%s", ir)
	}
}

func runModulePasses(t *testing.T, prog llssa.Program, mod llvm.Module, passes string) {
	t.Helper()
	mod.SetDataLayout(prog.DataLayout())
	mod.SetTarget(prog.Target().Spec().Triple)
	opts := llvm.NewPassBuilderOptions()
	defer opts.Dispose()
	opts.SetVerifyEach(true)
	if err := mod.RunPasses(passes, prog.TargetMachine(), opts); err != nil {
		t.Fatal(err)
	}
}

func TestCrossPackageInlineOptimizationLevel(t *testing.T) {
	_, root := buildCallerFrameSSAProgram(t, "example.com/dep", `package dep
func Sum(x, y uint64) uint64 { return x + y }
`, "example.com/root", `package root
import "example.com/dep"
func Sum(x, y uint64) uint64 { return dep.Sum(x, y) }
`)
	for _, level := range []optlevel.Level{optlevel.O0, optlevel.O2, optlevel.Os} {
		t.Run(level.String(), func(t *testing.T) {
			prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64", OptLevel: level})
			defer prog.Dispose()
			pkg, _, err := NewPackageExWithEmbed(prog, NewCallerTracking(), nil, nil, root, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer pkg.Module().Dispose()
			fn := mustNamedFunction(t, pkg.Module(), "example.com/dep.Sum")
			if fn.IsDeclaration() != (level == optlevel.O0) {
				t.Fatalf("unexpected dependency body at %s:\n%s", level, fn.String())
			}
		})
	}
}

func TestCrossPackageInlineSimpleLoop(t *testing.T) {
	_, root := buildCallerFrameSSAProgram(t, "example.com/dep", `package dep
func Sum(s []int) int {
	var n int
	for _, v := range s { n += v }
	return n
}
func SkipNegative(s []int) int {
	sum := 0
	for _, v := range s { if v < 0 { continue }; sum += v }
	return sum
}
`, "example.com/root", `package root
import "example.com/dep"
func Score(s []int) int { return dep.Sum(s) + 1 }
func Positive(s []int) int { return dep.SkipNegative(s) + 1 }
`)
	prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64", OptLevel: optlevel.Os})
	defer prog.Dispose()
	pkg, err := NewPackage(prog, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	mod := pkg.Module()
	defer mod.Dispose()
	tests := []struct{ caller, callee string }{
		{"Score", "Sum"},
		{"Positive", "SkipNegative"},
	}
	for _, tt := range tests {
		name := "example.com/dep." + tt.callee
		fn := mustNamedFunction(t, mod, name)
		if fn.IsDeclaration() || fn.Linkage() != llvm.AvailableExternallyLinkage || !fn.GetEnumFunctionAttribute(llvm.AttributeKindID("alwaysinline")).IsNil() {
			t.Fatalf("expected an ordinary optimization-only loop body:\n%s", fn)
		}
		caller := mustNamedFunction(t, mod, "example.com/root."+tt.caller)
		if !strings.Contains(caller.String(), `@"`+name+`"(`) {
			t.Fatalf("missing direct call before optimization:\n%s", caller)
		}
	}
	addTestOptSizeAttr(mod)
	runModulePasses(t, prog, mod, "default<"+optlevel.Os.PipelineName()+">")
	for _, tt := range tests {
		caller := mustNamedFunction(t, mod, "example.com/root."+tt.caller)
		if strings.Contains(caller.String(), `@"example.com/dep.`+tt.callee+`"(`) {
			t.Fatalf("loop call survived -Os:\n%s", caller)
		}
	}
}

func TestCrossPackageInlineCostPolicy(t *testing.T) {
	large := "func Large(x int) int {\n"
	for i := 1; i <= inlineBodyBudget; i++ {
		large += fmt.Sprintf("x = x*3 + %d\n", i)
	}
	large += "return x }\n"
	pkg, _, _ := buildGoSSAPkg(t, `package policy
func Small(x int) int { return x + 1 }
func Twice(x int) int { return Small(x) + Small(x+1) }
//go:noinline
func Kept(x int) int { return x + 1 }
func Recursive(x int) int { if x == 0 { return 0 }; return Recursive(x-1) }
func A(x int) int { return B(x) }
func B(x int) int { return A(x) }
func Loop(x int) int { for x > 0 { x-- }; return x }
func UntilZero(x int) int { for { if x == 0 { break }; x-- }; return x }
func Sequential(s, t []int) int {
	sum := 0
	for _, v := range s { sum += v }
	for _, v := range t { sum += v }
	return sum
}
func Nested(n int) int {
	sum := 0
	for i := 0; i < n; i++ { for j := 0; j < i; j++ { sum += j } }
	return sum
}
func Forever() { for {} }
func PanicLoop(x int) { for x > 0 { x-- }; panic(x) }
func Defers(x int) int { defer Small(x); return x }
func Recover() any { return recover() }
func Closure(x int) func() int { return func() int { return x } }
`+large)
	facts := newInlineFacts()
	for _, name := range []string{"Kept", "Recursive", "A", "B", "Defers", "Recover", "Closure", "Large"} {
		if cost := facts.cost(pkg.Func(name)); cost <= inlineBodyBudget {
			t.Errorf("%s accepted with cost %d", name, cost)
		}
	}
	for _, name := range []string{"Small", "Twice", "Loop", "UntilZero"} {
		if cost := facts.cost(pkg.Func(name)); cost > inlineBodyBudget {
			t.Errorf("%s rejected with cost %d", name, cost)
		}
	}
	for _, name := range []string{"Nested", "Sequential", "Forever", "PanicLoop"} {
		if info := facts.info(pkg.Func(name)); info.cost <= inlinePGOBudget || info.cold {
			t.Errorf("%s must neither be imported nor counted as a cold call: %+v", name, info)
		}
	}
	if !facts.info(pkg.Func("PanicLoop")).hasLoop {
		t.Fatal("panic-only loop lost its loop fact")
	}
	count := len(facts.costs)
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, name := range []string{"Small", "Kept", "Large"} {
				facts.cost(pkg.Func(name))
			}
		}()
	}
	wg.Wait()
	if len(facts.costs) != count {
		t.Fatal("cached queries added analyses")
	}
}

func TestCrossPackageInlinePointerAndBuiltin(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", `package dep
type S struct { X int }
func Address(p *S) *int {return &p.X}
func Size(s string) int {return len(s)}
func Apply(fn func(int)int,x int) int {return fn(x)}
`, "example.com/root", `package root
import "example.com/dep"
func Address(p *dep.S)*int{return dep.Address(p)}
func Size(s string)int{return dep.Size(s)}
`)
	if newInlineFacts().cost(dep.Func("Apply")) > inlineBodyBudget {
		t.Fatal("single indirect call exceeds body budget")
	}
	prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64"})
	defer prog.Dispose()
	pkg, err := NewPackage(prog, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Module().Dispose()
	address := mustNamedFunction(t, pkg.Module(), "example.com/dep.Address")
	if address.IsDeclaration() || !strings.Contains(address.String(), "AssertNilDeref") {
		t.Fatalf("import lost explicit field-address nil check:\n%s", address.String())
	}
	if mustNamedFunction(t, pkg.Module(), "example.com/dep.Size").IsDeclaration() {
		t.Fatal("builtin wrapper not imported")
	}
	if err := llvm.VerifyModule(pkg.Module(), llvm.ReturnStatusAction); err != nil {
		t.Fatal(err)
	}
}

func TestCrossPackageInlineCostIndependentOfQueryOrder(t *testing.T) {
	const count = 40
	src := "package chain\n"
	for i := 0; i < count-1; i++ {
		src += fmt.Sprintf("func F%d(x int)int{return F%d(x)}\n", i, i+1)
	}
	src += fmt.Sprintf("func F%d(x int)int{return x}\n", count-1)
	pkg, _, _ := buildGoSSAPkg(t, src)
	functions := make([]*gossa.Function, count)
	want := make([]inlineCost, count)
	for i := range functions {
		functions[i] = pkg.Func(fmt.Sprintf("F%d", i))
		want[i] = newInlineFacts().info(functions[i])
	}
	if !want[0].limited || want[0].recursive || want[count-1].cost > inlineBodyBudget {
		t.Fatal("expected a depth-limited root and an eligible leaf")
	}
	check := func(t *testing.T, facts *inlineFacts, i int) {
		t.Helper()
		got := facts.info(functions[i])
		if got.cost != want[i].cost || got.recursive != want[i].recursive || got.limited != want[i].limited {
			t.Errorf("F%d: cost=%+v, independently analyzed=%+v", i, got, want[i])
		}
	}
	t.Run("forward", func(t *testing.T) {
		facts := newInlineFacts()
		for i := range functions {
			check(t, facts, i)
		}
	})
	t.Run("reverse", func(t *testing.T) {
		facts := newInlineFacts()
		for i := count - 1; i >= 0; i-- {
			check(t, facts, i)
		}
	})
	t.Run("parallel", func(t *testing.T) {
		for range 4 {
			facts := newInlineFacts()
			var wg sync.WaitGroup
			for i := range functions {
				for range 2 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						check(t, facts, i)
					}()
				}
			}
			wg.Wait()
		}
	})
}

func TestCrossPackageInlineRejectsUnownedGlobal(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", "package dep\nvar State int\nfunc F()int{return State}\n",
		"example.com/root", "package root\nimport \"example.com/dep\"\nfunc Use()int{return dep.F()}\n")
	global := dep.Members["State"].(*gossa.Global)
	owner := global.Pkg
	defer func() { global.Pkg = owner }()
	missingTypes := *owner
	missingTypes.Pkg = nil
	for _, invalid := range []*gossa.Package{nil, &missingTypes} {
		global.Pkg = invalid
		prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64"})
		defer prog.Dispose()
		pkg := prog.NewPackage("root", "example.com/root")
		defer pkg.Module().Dispose()
		ctx := &context{prog: prog, pkg: pkg, goPkg: root, goTyps: root.Pkg, goProg: root.Prog,
			inlineFacts: newInlineFacts(), loaded: map[*types.Package]*pkgInfo{dep.Pkg: {kind: PkgNormal}}}
		ctx.importInlineBody(dep.Func("F"))
		if len(ctx.inits) != 0 {
			t.Fatal("imported a body with an unowned global")
		}
	}
}

func TestCrossPackageInlinePatchGuards(t *testing.T) {
	for _, noinline := range []bool{false, true} {
		t.Run(fmt.Sprint(noinline), func(t *testing.T) {
			pragma := ""
			if noinline {
				pragma = "//go:noinline\n"
			}
			dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", "package dep\n"+pragma+"func F(x int)int{return x+1}\n",
				"example.com/root", "package root\nimport \"example.com/dep\"\nfunc Use(x int)int{return dep.F(x)}\n")
			params := "x,y int"
			if noinline {
				params = "x int"
			}
			alt, _, _ := buildGoSSAPkg(t, "package dep\nfunc F("+params+")int{return x+2}\n")
			alt.Pkg = dep.Pkg
			prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64"})
			defer prog.Dispose()
			pkg := prog.NewPackage("root", "example.com/root")
			defer pkg.Module().Dispose()
			ctx := &context{prog: prog, pkg: pkg, goPkg: root, goTyps: root.Pkg, goProg: root.Prog,
				patches: Patches{dep.Pkg.Path(): {Alt: alt, Types: dep.Pkg}}, inlineFacts: newInlineFacts(),
				loaded: map[*types.Package]*pkgInfo{dep.Pkg: {kind: PkgNormal}}}
			ctx.importInlineBody(dep.Func("F"))
			ctx.importInlineBody(dep.Func("F"))
			if len(ctx.inits) != 0 {
				t.Fatal("incompatible or noinline source patch imported")
			}
		})
	}
}

func TestCrossPackageInlineBoundsDeepCycleAnalysis(t *testing.T) {
	src := "package cycle\n"
	for i := 0; i < 40; i++ {
		src += fmt.Sprintf("func F%d(x int)int{return F%d(x)}\n", i, (i+1)%40)
	}
	pkg, _, _ := buildGoSSAPkg(t, src)
	facts := newInlineFacts()
	if facts.cost(pkg.Func("F0")) <= inlineBodyBudget || facts.cost(pkg.Func("F39")) <= inlineBodyBudget {
		t.Fatal("deep cycle accepted")
	}
}

func TestCrossPackageInlinePreservesExistingDefinition(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", "package dep\nfunc F(x int)int{return x+1}\n",
		"example.com/root", "package root\nimport \"example.com/dep\"\nfunc Use(x int)int{return dep.F(x)}\n")
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprint(late), func(t *testing.T) {
			prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64"})
			defer prog.Dispose()
			pkg := prog.NewPackage("root", "example.com/root")
			defer pkg.Module().Dispose()
			ctx := &context{prog: prog, pkg: pkg, goPkg: root, goTyps: root.Pkg, goProg: root.Prog,
				inlineFacts: newInlineFacts(), loaded: map[*types.Package]*pkgInfo{dep.Pkg: {kind: PkgNormal}}}
			if late {
				ctx.importInlineBody(dep.Func("F"))
			}
			entry := pkg.NewFunc("example.com/dep.F", dep.Func("F").Signature, llssa.GoDecl)
			b := entry.MakeBody(1)
			b.Return(entry.Param(0))
			b.EndBuild()
			b.Dispose()
			before := pkg.Module().NamedFunction(entry.Name()).String()
			if !late {
				ctx.importInlineBody(dep.Func("F"))
			}
			for _, init := range ctx.inits {
				init()
			}
			if after := pkg.Module().NamedFunction(entry.Name()).String(); after != before {
				t.Fatalf("existing definition changed:\n%s", after)
			}
		})
	}
}

func TestCrossPackageInlineDisabledAndDepth(t *testing.T) {
	src := "package dep\nfunc F6(x int) int {return x+1}\n"
	for i := 5; i >= 0; i-- {
		src += fmt.Sprintf("func F%d(x int) int {return F%d(x)}\n", i, i+1)
	}
	dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", src,
		"example.com/root", "package root\nimport \"example.com/dep\"\nfunc Use(x int) int {return dep.F0(x)}\n")
	tracking := NewCallerTracking()
	tracking.Precompute([]*gossa.Package{dep, root})
	// Prewarm an accepted result; disabling inlining must still prevent import.
	tracking.inlines.cost(dep.Func("F0"))
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprint(disabled), func(t *testing.T) {
			old := disableInline
			disableInline = disabled
			defer func() { disableInline = old }()
			prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64"})
			defer prog.Dispose()
			pkg, _, err := NewPackageExWithEmbed(prog, tracking, nil, nil, root, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			mod := pkg.Module()
			defer mod.Dispose()
			first := mustNamedFunction(t, mod, "example.com/dep.F0")
			if first.IsDeclaration() != disabled {
				t.Fatal("incorrect import with disabled inlining")
			}
			if !disabled {
				last := mustNamedFunction(t, mod, fmt.Sprintf("example.com/dep.F%d", inlineImportDepth))
				if !last.IsDeclaration() {
					t.Fatal("import depth budget exceeded")
				}
			}
		})
	}
}

func TestCrossPackageInlineModuleBudget(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("methods=%t", mixed), func(t *testing.T) {
			depSrc, rootSrc := "package dep\ntype Number int\n", "package root\nimport \"example.com/dep\"\nfunc Use(x int) int {return "
			const count = 80
			for i := 0; i < count; i++ {
				receiver := ""
				if mixed && i%2 == 0 {
					receiver = "(n Number) "
				}
				depSrc += fmt.Sprintf("func %sF%d(x int) int {", receiver, i)
				for n := 1; n <= 10; n++ {
					depSrc += fmt.Sprintf("x=x*3+%d;", i+n)
				}
				depSrc += "return x}\n"
				if i != 0 {
					rootSrc += "+"
				}
				if mixed && i%2 == 0 {
					rootSrc += fmt.Sprintf("dep.Number(0).F%d(x)", i)
				} else {
					rootSrc += fmt.Sprintf("dep.F%d(x)", i)
				}
			}
			rootSrc += "}\n"
			dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", depSrc, "example.com/root", rootSrc)
			prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64"})
			defer prog.Dispose()
			pkg, err := NewPackage(prog, root, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer pkg.Module().Dispose()
			facts := newInlineFacts()
			imported, cost := 0, 0
			for i := 0; i < count; i++ {
				name := fmt.Sprintf("F%d", i)
				fn := dep.Func(name)
				symbol := "example.com/dep." + name
				if mixed && i%2 == 0 {
					fn = dep.Prog.LookupMethod(dep.Type("Number").Type(), dep.Pkg, name)
					symbol = "example.com/dep.Number." + name
				}
				if !mustNamedFunction(t, pkg.Module(), symbol).IsDeclaration() {
					imported++
					cost += facts.cost(fn)
				}
			}
			if imported == 0 || imported == count || cost > inlineModuleBudget || cost+facts.cost(dep.Func("F1")) <= inlineModuleBudget {
				t.Fatalf("imported %d bodies at cost %d", imported, cost)
			}
		})
	}
}

// Both A and B are reachable directly from the entry, so neither dominates the other.
const twoEntrySliceLoopSrc = `
func TwoEntryLoop(s []byte, i int, alternate bool) byte {
	if alternate { goto B }
A:
	if i == 0 { return s[0] }
	i--
B:
	if i > 0 { goto A }
	return s[i]
}
`

// TestSmallCheckedLeaf covers the Go SSA shapes eligible for an inline hint.
func TestSmallCheckedLeaf(t *testing.T) {
	// IndexAddr, load and return use three instructions. Each addition uses one.
	atLimit := "s[i]" + strings.Repeat(" + 1", smallCheckedLeafMaxOps-3)
	src := `package packet
func At(s []byte, i int) byte { return s[i] }
func Head(s []byte, n int) []byte { return s[:n] }
func ArrayAt(a *[4]byte, i int) byte { return a[i] }
func Plain(x int) int { return x + 1 }
//go:noinline
func Keep(s []byte, i int) byte { return s[i] }
func WithCall(s []byte, i int) byte { return s[Plain(i)] }
func WithAppend(s []byte, i int) []byte { return append(s, s[i]) }
func Receive(s []byte, ch chan byte) byte { return s[0] + <-ch }
func CopyString(s string, i int) byte { return []byte(s)[i] }
func Concat(s, t string, i int) byte { return (s+t)[i] }
func MapLen(s []byte, m map[int]int) byte { return s[len(m)] }
func Full(s []byte) []byte { return s[:] }
func WithLoop(s []byte) byte {
	var v byte
	for i := 0; i < len(s); i++ { v ^= s[i] }
	return v
}
func AtLimit(s []byte, i int) byte { return ` + atLimit + ` }
func OverLimit(s []byte, i int) byte { return ` + atLimit + ` + 1 }
` + twoEntrySliceLoopSrc
	pkg, _, _ := buildGoSSAPkg(t, src)
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"At", true}, {"Head", true}, {"ArrayAt", false}, {"Plain", false}, {"Keep", false},
		{"Receive", false}, {"CopyString", false}, {"Concat", false}, {"MapLen", false}, {"Full", false},
		{"WithCall", false}, {"WithAppend", false}, {"WithLoop", false}, {"TwoEntryLoop", false},
		{"AtLimit", true}, {"OverLimit", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := pkg.Func(tc.name)
			if got := smallCheckedLeaf(fn, blocks.Infos(fn.Blocks)); got != tc.want {
				t.Errorf("smallCheckedLeaf(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestSmallCheckedLeafInlineHint(t *testing.T) {
	const src = `package wire
type Cursor struct { words []uint32 }
func Reserve(c *Cursor, n int) (int, bool) {
	l := len(c.words)
	if n <= cap(c.words)-l { c.words = c.words[:l+n]; return l, true }
	return 0, false
}
//go:noinline
func Keep(s []uint32, i int) uint32 { return s[i] }
func Step(c *Cursor) bool { _, ok := Reserve(c, 1); return ok }
` + twoEntrySliceLoopSrc
	pkg, _, files := buildGoSSAPkg(t, src)
	for _, tc := range []struct {
		name    string
		level   optlevel.Level
		options Options
		want    bool
	}{
		{"Os", optlevel.Os, Options{}, true},
		{"O2", optlevel.O2, Options{}, false},
		{"Oz", optlevel.Oz, Options{}, false},
		{"OsFullLTO", optlevel.Os, Options{DisableInlineBodyImports: true}, false},
		{"OsPGO", optlevel.Os, Options{PGO: writeInlineProfile(t, "wire.Reserve")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64", OptLevel: tc.level})
			defer prog.Dispose()
			out, _, err := NewPackageExWithEmbedMetaOptions(prog, nil, nil, nil, pkg, files, nil, false, tc.options)
			if err != nil {
				t.Fatal(err)
			}
			mod := out.Module()
			defer mod.Dispose()
			fn := mustNamedFunction(t, mod, "wire.Reserve")
			if got := !fn.GetEnumFunctionAttribute(llvm.AttributeKindID("inlinehint")).IsNil(); got != tc.want {
				t.Fatalf("inlinehint = %v, want %v:\n%s", got, tc.want, fn)
			}
			if !fn.GetEnumFunctionAttribute(llvm.AttributeKindID("alwaysinline")).IsNil() {
				t.Fatal("the owner of Reserve must remain eligible for LLVM's cost decision")
			}
			keep := mustNamedFunction(t, mod, "wire.Keep")
			if keep.GetEnumFunctionAttribute(llvm.AttributeKindID("noinline")).IsNil() ||
				!keep.GetEnumFunctionAttribute(llvm.AttributeKindID("inlinehint")).IsNil() {
				t.Fatalf("conflicting or missing attributes on go:noinline function:\n%s", keep)
			}
			loop := mustNamedFunction(t, mod, "wire.TwoEntryLoop")
			if !loop.GetEnumFunctionAttribute(llvm.AttributeKindID("inlinehint")).IsNil() {
				t.Fatal("two-entry loop received an inline hint")
			}
			if tc.want {
				if before := mustNamedFunction(t, mod, "wire.Step").String(); !strings.Contains(before, "@wire.Reserve(") {
					t.Fatalf("missing direct call before optimization:\n%s", before)
				}
				addTestOptSizeAttr(mod)
				runModulePasses(t, prog, mod, "default<"+tc.level.PipelineName()+">")
				if caller := mustNamedFunction(t, mod, "wire.Step").String(); strings.Contains(caller, "@wire.Reserve(") {
					t.Errorf("call to Reserve survived the default -Os pipeline:\n%s", caller)
				}
			}
		})
	}
}

// A panic-only helper is a cold call: it is not itself imported, but calling
// it must not make an otherwise small bounds-check helper exceed the inline
// budget. runtime.NewSlice2 has exactly this shape (two panicBounds calls).
func TestInlineColdPanicCost(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", `package dep
func Fail() { panic("x") }
func TwoBounds(s []byte, i, j int) []byte {
	if j > cap(s) { Fail() }
	if i > j { Fail() }
	return s[i:j]
}
func TwoPanics(s []byte, i, j int) []byte {
	if j > cap(s) { panic("a") }
	if i > j { panic("b") }
	return s[i:j]
}
func Mixed(x int) int {
	if x < 0 { panic("x") }
	return x
}
`, "example.com/root", `package root
import "example.com/dep"
func Use(s []byte, i, j int) []byte { return dep.TwoBounds(s, i, j) }
func WrapFail() { dep.Fail() }
`)
	facts := newInlineFacts()
	if got := facts.info(dep.Func("Fail")); !got.cold {
		t.Fatalf("panic-only Fail: cold=false cost=%d", got.cost)
	}
	// Pin the cold-call accounting: two panic-only calls cost 1 each, not 57.
	if got := facts.cost(dep.Func("TwoBounds")); got != 13 {
		t.Fatalf("TwoBounds: cost=%d, want 13", got)
	}
	if got := facts.cost(root.Func("WrapFail")); got != inlineCallCost+2 {
		t.Fatalf("cross-package call to Fail: wrapper cost %d, want %d", got, inlineCallCost+2)
	}
	for _, name := range []string{"TwoPanics", "Mixed"} {
		if got := facts.info(dep.Func(name)); got.cold || got.cost <= inlinePGOBudget {
			t.Fatalf("%s: explicit panic with a normal return must keep its frame: %+v", name, got)
		}
	}
}

// The lowering hook must actually resolve and queue an import for a runtime
// helper; a silent early return here would make the whole feature a no-op.
func TestTryImportRuntimeInlineBody(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t, llssa.PkgRuntime, `package runtime
func NewSlice2(x int) int { return x + 1 }
`, "example.com/root", `package root
func NewSlice2(x int) int { return x + 2 }
func Use(x int) int { return NewSlice2(x) }
`)
	prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64"})
	defer prog.Dispose()
	pkg := prog.NewPackage("root", "example.com/root")
	defer pkg.Module().Dispose()
	ctx := &context{
		prog: prog, pkg: pkg, goPkg: root, goTyps: root.Pkg, goProg: root.Prog,
		inlineFacts: newInlineFacts(),
		loaded:      map[*types.Package]*pkgInfo{dep.Pkg: {kind: PkgNormal}},
	}
	ctx.options.DisableInlineBodyImports = true
	ctx.tryImportRuntimeInlineBody(llssa.PkgRuntime + ".NewSlice2")
	if len(ctx.inits) != 0 {
		t.Fatal("lowering imported runtime code when body imports were disabled")
	}
	ctx.options.DisableInlineBodyImports = false
	runtimeFn := dep.Func("NewSlice2")
	if runtimeFn == nil || !staticForceInline(runtimeFn) {
		t.Fatal("runtime.NewSlice2 must be in the static hot list")
	}
	if localFn := root.Func("NewSlice2"); localFn == nil || staticForceInline(localFn) {
		t.Fatal("a user package function named NewSlice2 must not be forced")
	}
	// The runtime package is normally resolved through goProg; pre-seed the
	// memoized lookup so the test does not need a full runtime SSA program.
	ctx.runtimeInlineFns = map[string]*gossa.Function{"NewSlice2": runtimeFn}
	ctx.tryImportRuntimeInlineBody("unrelated.NewSlice2")
	if len(ctx.inits) != 0 {
		t.Fatal("a non-runtime lowering call queued an unrelated runtime helper")
	}
	ctx.tryImportRuntimeInlineBody(llssa.PkgRuntime + ".NewSlice3Bounds") // not in the test runtime
	ctx.tryImportRuntimeInlineBody(llssa.PkgRuntime + ".NewSlice2")
	ctx.tryImportRuntimeInlineBody(llssa.PkgRuntime + ".NewSlice2")
	if len(ctx.inits) != 1 {
		t.Fatalf("runtime.NewSlice2 import queued %d bodies, want 1", len(ctx.inits))
	}
}

func TestPGOInlineEligibilityAndBudget(t *testing.T) {
	var body strings.Builder
	for i := 1; i <= inlineBodyBudget; i++ {
		fmt.Fprintf(&body, "x = x*3 + %d\n", i)
	}
	body.WriteString("return x\n}\n")
	dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", `package dep
func Loop(x int) int { for x > 0 { x /= 3 }; return x }
func LargeLoop(x int) int { for x > 0 { x /= 3 }
`+body.String()+`func Panic(x int) int { if x < 0 { panic(x) }; return x }
//go:noinline
func Kept(x int) int { return x+1 }
func Hot(x int) int {
`+body.String()+`func Cold(x int) int {
`+body.String(), "example.com/root", `package root
import "example.com/dep"
func Use(x int) int { return dep.Hot(x)+dep.Cold(x)+dep.Loop(x)+dep.LargeLoop(x)+dep.Panic(x)+dep.Kept(x) }
`)
	prof := writeInlineProfile(t, "example.com/dep.Hot", "example.com/dep.Loop", "example.com/dep.LargeLoop", "example.com/dep.Panic", "example.com/dep.Kept")
	prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64", OptLevel: optlevel.Os})
	defer prog.Dispose()
	tracking := NewCallerTracking()
	options := Options{PGO: prof}
	owner, _, err := NewPackageExWithEmbedMetaOptions(prog, tracking, nil, nil, dep, nil, nil, false, options)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Module().Dispose()
	pkg, _, err := NewPackageExWithEmbedMetaOptions(prog, tracking, nil, nil, root, nil, nil, false, options)
	if err != nil {
		t.Fatal(err)
	}
	mod := pkg.Module()
	defer mod.Dispose()
	alwaysInline := llvm.AttributeKindID("alwaysinline")
	for _, m := range []llvm.Module{owner.Module(), mod} {
		if err := llvm.VerifyModule(m, llvm.ReturnStatusAction); err != nil {
			t.Fatal(err)
		}
		hot := mustNamedFunction(t, m, "example.com/dep.Hot")
		forced := !hot.GetEnumFunctionAttribute(alwaysInline).IsNil()
		if hot.IsDeclaration() || forced != (m == mod) {
			t.Fatalf("only the imported hot body should be forced inline:\n%s", hot.String())
		}
		loop := mustNamedFunction(t, m, "example.com/dep.Loop")
		if loop.IsDeclaration() || !loop.GetEnumFunctionAttribute(alwaysInline).IsNil() {
			t.Fatalf("hot small loop should remain an ordinary candidate:\n%s", loop)
		}
		for _, name := range []string{"Cold", "LargeLoop", "Panic", "Kept"} {
			fn := mustNamedFunction(t, m, "example.com/dep."+name)
			if fn.IsDeclaration() != (m == mod) || !fn.GetEnumFunctionAttribute(alwaysInline).IsNil() {
				t.Fatalf("function %s was imported or forced despite compiler policy:\n%s", name, fn.String())
			}
		}
	}

	// A module that has spent its ordinary budget can still import this
	// profile-hot body, up to its higher PGO limit.
	budgetPkg := prog.NewPackage("budget", "example.com/budget")
	defer budgetPkg.Module().Dispose()
	ctx := &context{
		prog: prog, pkg: budgetPkg, goPkg: root, goTyps: root.Pkg, goProg: root.Prog, options: options,
		inlineFacts: tracking.inlines, loaded: map[*types.Package]*pkgInfo{dep.Pkg: {kind: PkgNormal}},
	}
	hot := dep.Func("Hot")
	ctx.inlineCost = inlinePGOModuleBudget - ctx.inlineFacts.cost(hot) + 1
	ctx.importInlineBody(hot)
	if len(ctx.inits) != 0 {
		t.Fatal("profile-hot body exceeded the PGO module budget")
	}
	ctx.inlineChecked = nil
	ctx.inlineCost = inlineModuleBudget
	ctx.importInlineBody(hot)
	if len(ctx.inits) != 1 {
		t.Fatal("ordinary module budget blocked a profile-hot body")
	}
}

func writeInlineProfile(t *testing.T, names ...string) *pgo.Profile {
	t.Helper()
	p := &profile.Profile{SampleType: []*profile.ValueType{{Type: "cpu", Unit: "nanoseconds"}}}
	for i, name := range names {
		fn := &profile.Function{ID: uint64(i + 1), Name: name}
		loc := &profile.Location{ID: uint64(i + 1), Line: []profile.Line{{Function: fn}}}
		p.Function = append(p.Function, fn)
		p.Location = append(p.Location, loc)
		p.Sample = append(p.Sample, &profile.Sample{Location: []*profile.Location{loc}, Value: []int64{100}})
	}
	path := filepath.Join(t.TempDir(), "inline.pgo")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writeErr := p.Write(file)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		t.Fatalf("write profile: %v, close profile: %v", writeErr, closeErr)
	}
	prof, err := pgo.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return prof
}

func TestPGOInlineFunctionIdentity(t *testing.T) {
	dep, _ := buildCallerFrameSSAProgram(t, "example.com/dep", `package dep
type A int
type B int
func (*A) Read() int { return 1 }
func (B) Read() int { return 2 }
func Read() int { return 3 }
`, "example.com/root", `package root
import _ "example.com/dep"
`)
	a := dep.Prog.LookupMethod(types.NewPointer(dep.Type("A").Type()), dep.Pkg, "Read")
	b := dep.Prog.LookupMethod(dep.Type("B").Type(), dep.Pkg, "Read")
	f := dep.Func("Read")
	for _, test := range []struct {
		name string
		fn   *gossa.Function
	}{
		{"example.com/dep.(*A).Read", a}, {"example.com/dep.B.Read", b}, {"example.com/dep.Read", f},
	} {
		p := writeInlineProfile(t, test.name)
		for _, candidate := range []*gossa.Function{a, b, f} {
			if got := FrontendInlineBudget(p, candidate); (got == inlinePGOBudget) != (test.fn == candidate) {
				t.Errorf("profile contains %q: %q was assigned budget %d", test.name, pgoFuncName(candidate), got)
			}
		}
	}
}

func TestCrossPackageInlineNestedBudget(t *testing.T) {
	var body strings.Builder
	body.WriteString("package dep\nfunc Wrapper(x int) int { return Large(x) }\nfunc Large(x int) int {\n")
	for i := 0; i < inlineBodyBudget; i++ {
		fmt.Fprintf(&body, "x = x * 3 + %d\n", i)
	}
	body.WriteString("return x }")
	dep, _, _ := buildGoSSAPkg(t, body.String())
	facts := newInlineFacts()
	if c := facts.cost(dep.Func("Large")); c <= inlineBodyBudget || c > inlinePGOBudget {
		t.Fatalf("large root cost = %d, want eligible for PGO only", c)
	}
	if c := facts.cost(dep.Func("Wrapper")); c != inlineCallCost+2 {
		t.Fatalf("wrapper cost = %d, want a call and return", c)
	}
}

func TestLoweringImportsRuntimeInlineBody(t *testing.T) {
	dep, root := buildCallerFrameSSAProgram(t, llssa.PkgRuntime, `package runtime
import "unsafe"
type Slice struct { data unsafe.Pointer; len, cap int }
func NewSlice2(base unsafe.Pointer, eltSize, cap int, i, j int64, iSigned, jSigned, upperIsLen bool) Slice {
	return Slice{base, int(j-i), cap-int(i)}
}
`, "example.com/root", `package root
func NewSlice2(x int) int { return x + 2 }
func Use(s []byte, i, j int) []byte { return s[i:j] }
`)
	for _, level := range []optlevel.Level{optlevel.Os, optlevel.Oz, optlevel.O0} {
		t.Run(level.String(), func(t *testing.T) {
			prog := llssa.NewProgram(&llssa.Target{GOOS: "linux", GOARCH: "amd64", OptLevel: level})
			defer prog.Dispose()
			prog.TypeSizes(types.SizesFor("gc", "amd64"))
			prog.SetRuntime(dep.Pkg)
			pkg, err := NewPackage(prog, root, nil)
			if err != nil {
				t.Fatal(err)
			}
			mod := pkg.Module()
			defer mod.Dispose()
			if err := llvm.VerifyModule(mod, llvm.ReturnStatusAction); err != nil {
				t.Fatal(err)
			}
			alwaysInline := llvm.AttributeKindID("alwaysinline")
			name := llssa.PkgRuntime + ".NewSlice2"
			fn := mustNamedFunction(t, mod, name)
			if level == optlevel.O0 {
				if !fn.IsDeclaration() || !fn.GetEnumFunctionAttribute(alwaysInline).IsNil() {
					t.Fatalf("runtime helper imported or forced at %s:\n%s", level, fn.String())
				}
				return
			}
			if fn.IsDeclaration() || fn.Linkage() != llvm.AvailableExternallyLinkage || fn.GetEnumFunctionAttribute(alwaysInline).IsNil() {
				t.Fatalf("lowering did not import and mark the runtime helper:\n%s", fn.String())
			}
			if local := mustNamedFunction(t, mod, "example.com/root.NewSlice2"); !local.GetEnumFunctionAttribute(alwaysInline).IsNil() {
				t.Fatalf("runtime helper name forced a user function:\n%s", local.String())
			}
			addTestOptSizeAttr(mod)
			runModulePasses(t, prog, mod, "default<"+level.PipelineName()+">")
			if use := mustNamedFunction(t, mod, "example.com/root.Use").String(); strings.Contains(use, name) {
				t.Fatalf("runtime helper call survived %s:\n%s", level, use)
			}
		})
	}
}

func TestFrontendPGOInlineBounds(t *testing.T) {
	var body strings.Builder
	body.WriteString("package dep\nfunc Recover() any { return recover() }\nfunc Big(x int) int {\n")
	for i := 0; i < 205; i++ {
		fmt.Fprintf(&body, "x = x * 3 + %d\n", i)
	}
	body.WriteString("return x }")
	dep, root := buildCallerFrameSSAProgram(t, "example.com/dep", body.String(), "example.com/root", `package root
import "example.com/dep"
func Use(x int) int { return dep.Big(x) }`)
	tracking := NewCallerTracking()
	tracking.Precompute([]*gossa.Package{dep, root})
	prof := writeInlineProfile(t, "example.com/dep.Big", "example.com/dep.Recover", llssa.PkgRuntime+".NewSlice2")
	ctx := &context{options: Options{PGO: prof}, inlineFacts: tracking.inlines}
	if got := tracking.ExportFrontendFacts(dep, dep.Func("Recover")); !got.UsesRecover || got.InlineCost <= FrontendInlineBudget(prof, nil) {
		t.Fatalf("recover barrier looks importable on a warm PGO build: %+v", got)
	}
	big := dep.Func("Big")
	if c := tracking.inlines.cost(big); c > inlinePGOBudget || smallInlineFunc(big) || ctx.forceInlineBody(big) {
		t.Fatalf("large hot function must not be forced even below the cost budget: %d", c)
	}
	prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64", OptLevel: optlevel.Os})
	defer prog.Dispose()
	pkg, _, err := NewPackageExWithEmbedMetaOptions(prog, tracking, nil, nil, root, nil, nil, false, ctx.options)
	if err != nil {
		t.Fatal(err)
	}
	defer pkg.Module().Dispose()
	if fn := mustNamedFunction(t, pkg.Module(), "example.com/dep.Big"); !fn.IsDeclaration() {
		t.Fatalf("profile imported a large hot body: %s", fn)
	}
	if !FrontendRuntimeInlineCandidate(prof, "NewSlice2") || FrontendRuntimeInlineCandidate(prof, "NewSlice3Bounds") {
		t.Fatal("profile did not select just its hot runtime symbol")
	}
}

func TestInlineCostForLinkedIntrinsics(t *testing.T) {
	dep, _, _ := buildGoSSAPkg(t, `package dep
// llgo:link Intrinsic llgo.advance
func Intrinsic[T any](x T) T { return x }
// llgo:link Foreign C.library
func Foreign(x int) int
func WrapIntrinsic(x int) int { return Intrinsic(x) }
func WrapForeign(x int) int { return Foreign(x) }
func Indirect(f func(int) int, x int) int { return f(x) }
`)
	facts := newInlineFacts()
	for name, want := range map[string]int{"WrapIntrinsic": 2, "WrapForeign": inlineCallCost + 2, "Indirect": inlineCallCost + 2} {
		if got := facts.cost(dep.Func(name)); got != want {
			t.Errorf("%s cost = %d, want %d", name, got, want)
		}
	}
}

func TestStaticForcedMethodWithLoop(t *testing.T) {
	for _, tt := range []struct {
		name, loop string
		wantForced bool
	}{
		{"loopFree", "", true},
		{"withLoop", "for n > 0 { n /= 3 }", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, root := buildCallerFrameSSAProgram(t, "bytes", `package bytes
type Buffer struct{}
func (b *Buffer) Grow(n int) int { return b.tryGrowByReslice(n) }
func (*Buffer) tryGrowByReslice(n int) int {
`+tt.loop+`
	return n
}
`, "example.com/root", `package root
import "bytes"
func Use(b *bytes.Buffer, n int) int { return b.Grow(n) }
`)
			prog := newLLSSAProgForTarget(t, &llssa.Target{GOOS: "linux", GOARCH: "amd64", OptLevel: optlevel.Os})
			defer prog.Dispose()
			pkg, err := NewPackage(prog, root, nil)
			if err != nil {
				t.Fatal(err)
			}
			mod := pkg.Module()
			defer mod.Dispose()
			fn := mustNamedFunction(t, mod, "bytes.(*Buffer).tryGrowByReslice")
			if fn.IsDeclaration() || fn.Linkage() != llvm.AvailableExternallyLinkage {
				t.Fatalf("expected an imported helper body:\n%s", fn)
			}
			if got := !fn.GetEnumFunctionAttribute(llvm.AttributeKindID("alwaysinline")).IsNil(); got != tt.wantForced {
				t.Fatalf("alwaysinline = %v, want %v:\n%s", got, tt.wantForced, fn)
			}
		})
	}
}

func TestStaticForcedMethodSelection(t *testing.T) {
	dep, _, _ := buildGoSSAPkg(t, `package bytes
type Buffer struct{}
type Reader struct{}
func (*Buffer) tryGrowByReslice() {}
func (*Reader) tryGrowByReslice() {}
func tryGrowByReslice() {}
`)
	for _, name := range []string{"Buffer", "Reader"} {
		fn := dep.Prog.LookupMethod(types.NewPointer(dep.Type(name).Type()), dep.Pkg, "tryGrowByReslice")
		if staticForceInline(fn) != (name == "Buffer") {
			t.Errorf("unexpected forced-inlining policy for %s", fn)
		}
		if (&context{}).forceInlineBody(fn) {
			t.Errorf("%s forced without inline facts", fn)
		}
	}
	if staticForceInline(dep.Func("tryGrowByReslice")) || staticForceInline(nil) {
		t.Fatal("only the method on Buffer should be forced")
	}
}

func TestInlineLoweringRuntimeLookup(t *testing.T) {
	dep, _ := buildCallerFrameSSAProgram(t, llssa.PkgRuntime, "package runtime\nfunc Helper() {}", "example.com/noop", "package noop")
	// A dependency may be present as a non-importable SSA package. In that
	// case ImportedPackage misses and the lowering hook finds it in AllPackages.
	prog := gossa.NewProgram(dep.Prog.Fset, 0)
	runtime := prog.CreatePackage(dep.Pkg, nil, nil, false)
	ctx := context{goProg: prog}
	if got := ctx.runtimeInlineFunc("Helper"); got != runtime.Func("Helper") || got == nil {
		t.Fatalf("missing non-importable runtime helper: %v", got)
	}
	if ctx.runtimeInlineFunc("Missing") != nil || ctx.runtimeInlineFunc("Missing") != nil {
		t.Fatal("unexpected function for a missing runtime symbol")
	}
}
