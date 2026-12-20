package build

import (
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/pprof/profile"
	"github.com/xgo-dev/llgo/cl"
	"github.com/xgo-dev/llgo/internal/frontcache"
	"github.com/xgo-dev/llgo/internal/optlevel"
	llpackages "github.com/xgo-dev/llgo/internal/packages"
	"github.com/xgo-dev/llgo/internal/pgo"
	llssa "github.com/xgo-dev/llgo/ssa"
	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func TestFrontendInlineReplacementBodies(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	for _, test := range []struct {
		name, original, replacement, call string
		wantBuild, disableImports         bool
	}{
		{"function", "func Value(x T) int { panic(x) }", "func Value(x T) int { for x > 0 { x-- }; return int(x) }", "dep.Value(1)", true, false},
		{"value method", "func (x T) Value() int { panic(x) }", "func (x T) Value() int { return int(x) + 1 }", "dep.T(1).Value()", true, false},
		{"pointer method", "func (x *T) Value() int { panic(x) }", "func (x *T) Value() int { return int(*x) + 1 }", "new(dep.T).Value()", true, false},
		{"bodyless method", "func (T) Value() int", "func (x T) Value() int { return int(x) + 1 }", "dep.T(1).Value()", true, false},
		{"noinline method", "//go:noinline\nfunc (x T) Value() int { return int(x) }", "func (x T) Value() int { return int(x) + 1 }", "dep.T(1).Value()", false, false},
		{"missing method", "func (x T) Value() int { return int(x) }", "", "dep.T(1).Value()", false, false},
		{"deferred method", "func (x T) Value() int { return int(x) }", "func (x T) Value() int { return int(x) + 1 }", "dep.T(1).Value()", false, true},
		{"deferred function", "func Value(x T) int { return int(x) }", "func Value(x T) int { return int(x) + 1 }", "dep.Value(1)", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, source := range map[string]string{
				"go.mod":     "module example.com/inline\n\ngo 1.24\n",
				"dep/dep.go": "package dep\ntype T int\n" + test.original,
				"alt/alt.go": "package dep\ntype T int\n" + test.replacement,
				"main.go":    "package main\nimport \"example.com/inline/dep\"\nfunc main() { println(" + test.call + ") }",
			} {
				if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0755); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(dir, name), source)
			}
			loaded, err := packages.Load(&packages.Config{Mode: packages.LoadAllSyntax, Dir: dir}, "./...")
			if err != nil || packages.PrintErrors(loaded) != 0 {
				t.Fatalf("load fixture: %v", err)
			}
			bodyBudget, _, _ := cl.FrontendInlinePolicy()
			records, index := testFrontendInlineExports(loaded, func(fn *ssa.Function, facts cl.FrontendFacts) {
				if test.wantBuild && fn.Name() == "Value" && (facts.InlineCost <= bodyBudget) != (fn.Pkg.Pkg.Path() == "example.com/inline/alt") {
					t.Fatalf("unexpected inline cost for %s: %d", fn, facts.InlineCost)
				}
			})

			// Register fresh dependency SSA without bodies, as on a frontend
			// cache hit. Only the caller is built before inline preloading.
			warm, pkgs := ssautil.Packages(loaded, ssa.SanityCheckFunctions)
			ctx := &context{progSSA: warm, buildConf: NewDefaultConf(ModeBuild),
				callerTracking: cl.NewCallerTracking(), pkgByID: make(map[string]*aPackage)}
			ctx.frontendOptions.DisableInlineBodyImports = test.disableImports
			var entries []ssaBuildEntry
			for i, pkg := range pkgs {
				ctx.pkgByID[loaded[i].ID] = &aPackage{Package: loaded[i], SSA: pkg, CacheHit: true}
				entries = append(entries, ssaBuildEntry{id: loaded[i].ID, pkg: pkg, syntax: loaded[i].Syntax})
			}
			root, dep, alt := ctx.pkgByID["example.com/inline"], ctx.pkgByID["example.com/inline/dep"], ctx.pkgByID["example.com/inline/alt"]
			dep.AltPkg = &llpackages.Cached{Package: alt.Package, Types: alt.Types}
			delete(ctx.pkgByID, alt.ID)
			ctx.patches = cl.Patches{dep.PkgPath: {Alt: alt.SSA, Types: alt.Types}}
			root.CacheHit = false
			root.SSA.Build()
			f := ctx.newFrontendCache(entries, ssa.SanityCheckFunctions)
			if f == nil {
				t.Fatal("frontend cache disabled")
			}
			f.records, f.types = records, index
			f.built[root.SSA] = true
			for fn := range ssautil.AllFunctions(warm) {
				if fn.Pkg == alt.SSA && len(fn.Blocks) != 0 {
					t.Fatalf("replacement already has a body: %s", fn)
				}
			}
			f.bindFunctions()
			if err := f.importBodies(); err != nil {
				t.Fatal(err)
			}
			if got := f.built[alt.SSA]; got != test.wantBuild {
				t.Fatalf("replacement built = %v, want %v", got, test.wantBuild)
			}
			if test.wantBuild {
				hasBody := false
				for fn := range ssautil.AllFunctions(warm) {
					if fn.Pkg == alt.SSA && fn.Name() == "Value" {
						hasBody = len(fn.Blocks) != 0
					}
				}
				if !hasBody {
					t.Fatal("replacement body missing after preload")
				}
			}
		})
	}
}

// The cached runtime has declarations only. It should be built when lowering
// needs an eligible body, including in a library body imported by the caller.
func TestFrontendRuntimeInlineDemand(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")
	const module = "github.com/xgo-dev/llgo/runtime"
	dir := t.TempDir()
	put := func(name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, name), text)
	}
	put("go.mod", "module "+module+"\n\ngo 1.24\n")
	put("internal/runtime/rt.go", `package runtime
func NewSlice2(){}
func NewSlice3Bounds(){}
func Other(){}
//go:noinline
func Blocked(){}
`)
	put("dep/dep.go", "package dep\nfunc Cut(s []int, lo int) []int {return s[lo:]}\n"+
		"func Medium(x int) int {"+strings.Repeat("x = (x * 3) ^ 7\n", 50)+"return x}")
	testPkgs := map[string]string{
		"scalar":    "func F(i int) int {return i+1}",
		"slice":     "func F(s []int, lo int) []int {return s[lo:]}",
		"triple":    "func F(s []int, i int) []int {return s[:i:i]}",
		"native":    "func F(s []int, hi int) []int {return s[:hi]}",
		"wide":      "func F(s []int, hi uint64) []int {return s[:hi]}",
		"medium":    "import \"" + module + "/dep\"\nfunc F(x int) int {return dep.Medium(x)}",
		"array":     "func F(s *[10]int, lo int) []int {return s[lo:]}",
		"fullarray": "func F(s *[10]int) []int {return s[:]}",
		"str":       "func F(s string, lo int) string {return s[lo:]}",
		"indirect":  "import \"" + module + "/dep\"\nfunc F(s []int,i int) []int {return dep.Cut(s,i)}",
	}
	for name, body := range testPkgs {
		put(name+"/body.go", "package "+name+"\n"+body+"\n")
	}
	loaded, err := packages.Load(&packages.Config{Mode: packages.LoadAllSyntax, Dir: dir}, "./...")
	if err != nil || packages.PrintErrors(loaded) != 0 {
		t.Fatalf("load fixture: %v", err)
	}
	records, index := testFrontendInlineExports(loaded, nil)

	for _, tc := range []struct {
		pkg, mode string
		want      bool
	}{
		{"wide", "386", true}, {"wide", "amd64", false},
		{"medium", "hot-dep", true}, {"medium", "cold-dep", false},
		{"scalar", "", false}, {"slice", "", true}, {"triple", "", true}, {"native", "", false}, {"array", "", true}, {"fullarray", "", false}, {"str", "", false}, {"indirect", "", true},
		{"slice", "no-bounds", false}, {"slice", "O0", false}, {"slice", "no-imports", false}, {"slice", "declarations", false},
		{"scalar", "hot:Other", true}, {"scalar", "hot:Blocked", false}, {"scalar", "hot:NewSlice2", false}, {"slice", "hot:NewSlice2", true}, {"slice", "hot:NewSlice3Bounds", false}, {"scalar", "cached-hot", false},
	} {
		t.Run(tc.pkg+"/"+tc.mode, func(t *testing.T) {
			warm, pkgs := ssautil.Packages(loaded, ssa.SanityCheckFunctions)
			ctx := &context{progSSA: warm, buildConf: NewDefaultConf(ModeBuild), callerTracking: cl.NewCallerTracking(), pkgByID: map[string]*aPackage{}}
			ctx.buildConf.OptLevel = optlevel.Os
			var entries []ssaBuildEntry
			for i, pkg := range pkgs {
				ctx.pkgByID[loaded[i].ID] = &aPackage{Package: loaded[i], SSA: pkg, CacheHit: true}
				entries = append(entries, ssaBuildEntry{id: loaded[i].ID, pkg: pkg, syntax: loaded[i].Syntax})
			}
			root := ctx.pkgByID[module+"/"+tc.pkg]
			root.CacheHit = tc.mode == "cached-hot"
			switch tc.mode {
			case "386", "amd64":
				root.TypesSizes = types.SizesFor("gc", tc.mode)
			case "hot-dep":
				ctx.frontendOptions.PGO = frontendTestHotProfile(t, module+"/dep.Medium")
			case "cold-dep":
				ctx.frontendOptions.PGO = frontendTestHotProfile(t, module+"/dep.Cut")
			case "no-bounds":
				ctx.buildConf.DisableBoundsChecks = true
			case "O0":
				ctx.buildConf.OptLevel = optlevel.O0
			case "no-imports":
				ctx.frontendOptions.DisableInlineBodyImports = true
			case "declarations":
				ctx.frontendOptions.DeclarationsOnly = true
			case "cached-hot":
				ctx.frontendOptions.PGO = frontendTestHotProfile(t, llssa.PkgRuntime+".Other")
			default:
				if name, ok := strings.CutPrefix(tc.mode, "hot:"); ok {
					ctx.frontendOptions.PGO = frontendTestHotProfile(t, llssa.PkgRuntime+"."+name)
				}
			}
			root.SSA.Build()
			f := ctx.newFrontendCache(entries, ssa.SanityCheckFunctions)
			f.records, f.types = records, index
			f.built[root.SSA] = true
			f.bindFunctions()
			if err := f.importBodies(); err != nil {
				t.Fatal(err)
			}
			target := llssa.PkgRuntime
			if tc.pkg == "medium" {
				target = module + "/dep"
			}
			if got := f.built[ctx.pkgByID[target].SSA]; got != tc.want {
				t.Errorf("source built for %s = %t, want %t", target, got, tc.want)
			}
		})
	}
}

func testFrontendInlineExports(loaded []*packages.Package, check func(*ssa.Function, cl.FrontendFacts)) (map[string]*frontendExport, *frontcache.Types) {
	cold, _ := ssautil.Packages(loaded, ssa.SanityCheckFunctions)
	cold.Build()
	tracking := cl.NewCallerTracking()
	tracking.Precompute(cold.AllPackages())
	index := frontcache.NewTypes(nil, cold.Fset)
	records := make(map[string]*frontendExport)
	for fn := range ssautil.AllFunctions(cold) {
		if fn.Pkg == nil {
			continue
		}
		id := fn.Pkg.Pkg.Path()
		if records[id] == nil {
			records[id] = new(frontendExport)
		}
		facts := tracking.ExportFrontendFacts(fn.Pkg, fn)
		if check != nil {
			check(fn, facts)
		}
		records[id].Functions = append(records[id].Functions, frontendFunction{
			ID: frontcache.FunctionID(fn, index), Facts: facts,
		})
	}
	return records, index
}

func frontendTestHotProfile(t *testing.T, name string) *pgo.Profile {
	t.Helper()
	hot, err := pgo.Load(writeFrontendTestProfile(t, name))
	if err != nil {
		t.Fatal(err)
	}
	return hot
}

func writeFrontendTestProfile(t *testing.T, name string) string {
	t.Helper()
	fn := &profile.Function{ID: 1, Name: name}
	loc := &profile.Location{ID: 1, Line: []profile.Line{{Function: fn}}}
	p := &profile.Profile{
		SampleType: []*profile.ValueType{{Type: "samples", Unit: "count"}},
		Function:   []*profile.Function{fn}, Location: []*profile.Location{loc},
		Sample: []*profile.Sample{{Location: []*profile.Location{loc}, Value: []int64{1}}},
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "cpu.pgo"))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Write(f); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return f.Name()
}
