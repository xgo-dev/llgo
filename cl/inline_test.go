package cl

import (
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/internal/optlevel"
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
	options := Options{DisableInlineBodyImports: true}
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
func Defers(x int) int { defer Small(x); return x }
func Recover() any { return recover() }
func Closure(x int) func() int { return func() int { return x } }
`+large)
	facts := newInlineFacts()
	for _, name := range []string{"Kept", "Recursive", "A", "B", "Loop", "Defers", "Recover", "Closure", "Large"} {
		if cost := facts.cost(pkg.Func(name)); cost <= inlineBodyBudget {
			t.Errorf("%s accepted with cost %d", name, cost)
		}
	}
	if cost := facts.cost(pkg.Func("Small")); cost > inlineBodyBudget {
		t.Fatal("small function rejected")
	}
	if cost := facts.cost(pkg.Func("Twice")); cost > inlineBodyBudget {
		t.Fatal("small repeated callee rejected")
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

// A panic-only helper is a cold call: it is not itself imported, but calling
// it must not make an otherwise small bounds-check helper exceed the inline
// budget. runtime.NewSlice2 has exactly this shape (two panicBounds calls).
func TestInlineColdPanicCost(t *testing.T) {
	dep, _ := buildCallerFrameSSAProgram(t, "example.com/dep", `package dep
func fail() { panic("x") }
func TwoBounds(s []byte, i, j int) []byte {
	if j > cap(s) { fail() }
	if i > j { fail() }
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
`)
	facts := newInlineFacts()
	if got := facts.info(dep.Func("fail")); !got.cold {
		t.Fatalf("panic-only fail: cold=false cost=%d", got.cost)
	}
	// Pin the cold-call accounting: two panic-only calls cost 1 each, not 57.
	for name, want := range map[string]int{"TwoBounds": 13, "TwoPanics": 11} {
		if got := facts.cost(dep.Func(name)); got != want {
			t.Fatalf("%s: cost=%d, want %d (budget %d)", name, got, want, inlineBodyBudget)
		}
	}
	if got := facts.info(dep.Func("Mixed")); got.cold {
		t.Fatal("panic branch with a normal return marked cold")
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
	ctx.tryImportRuntimeInlineBody(llssa.PkgRuntime + ".NewSlice2")
	if len(ctx.inits) != 1 {
		t.Fatalf("runtime.NewSlice2 import queued %d bodies, want 1", len(ctx.inits))
	}
}
