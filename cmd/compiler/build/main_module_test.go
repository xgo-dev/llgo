package build

import (
	"github.com/xgo-dev/llgo/types"
	"go/constant"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/cmd/compiler/crosscompile"
	"github.com/xgo-dev/llvm"

	"github.com/xgo-dev/llgo/cmd/compiler/llvmgen"
	"github.com/xgo-dev/llgo/cmd/compiler/packages"
	"github.com/xgo-dev/llgo/ssa"
)

func init() {
	llvmgen.Initialize(llvmgen.InitAll)
}

func TestGenMainModuleExecutable(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	ctx := &context{
		prog: llvmgen.NewProgram(nil),
		buildConf: &Config{
			BuildMode: BuildModeExe,
			Goos:      "linux",
			Goarch:    "amd64",
		},
	}
	ctx.prog.EnableFuncInfoMetadata(true)
	ctx.prog.EnableFuncInfoSites(true)
	pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
	mod := genMainModule(ctx, llvmgen.PkgRuntime, pkg,
		&genConfig{rtInit: true, pyInit: true, packageInits: []string{"example.com/b.init", "example.com/z.init", "example.com/a.init"}})
	if mod.ExportFile != "foo.a-main" {
		t.Fatalf("unexpected export file: %s", mod.ExportFile)
	}
	ir := mod.LPkg.String()
	if strings.Contains(ir, "__llgo_allthreads_executable") {
		t.Fatal("an executable cannot prove ownership of foreign C thread creators")
	}
	checks := []string{
		"define i32 @" + processEntrySymbol + "(",
		"define void @runtime.main()",
		".pushsection llgo_funcinfo_entry",
		".quad " + uint64Hex(funcInfoSymbolID(runtimeMainSymbol)),
		".quad " + uint64Hex(funcInfoSymbolID(processEntrySymbol)),
		"call void @Py_Initialize()",
		"call void @Py_Finalize()",
		"call void @\"example.com/foo.init\"()",
		`@"example.com/foo..inittask" = global { i32, i32 } zeroinitializer`,
		"define weak void @_start()",
	}
	for _, want := range checks {
		if !strings.Contains(ir, want) {
			t.Fatalf("main module IR missing %q:\n%s", want, ir)
		}
	}
	funcNames := make(map[string]string)
	for _, rec := range readFuncInfo(mod.LPkg.Module()) {
		funcNames[rec.symbol] = rec.name
	}
	for symbol, want := range map[string]string{
		processEntrySymbol: runtimeGoexitName,
		runtimeMainSymbol:  runtimeMainSymbol,
	} {
		if got := funcNames[symbol]; got != want {
			t.Fatalf("funcinfo name for %q = %q, want %q", symbol, got, want)
		}
	}
	assertInOrder(t, ir,
		"call void @Py_Initialize()",
		`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.init"()`,
		`call void @"example.com/b.init"()`,
		`call void @"example.com/z.init"()`,
		`call void @"example.com/a.init"()`,
		"call void @\"example.com/foo.init\"()",
		"call void @\"example.com/foo.main\"()",
		"call void @Py_Finalize()",
	)
}

func TestGenMainModuleWasmPCLNStartup(t *testing.T) {
	for _, scheduler := range []bool{false, true} {
		conf := &Config{Goos: "wasip1", Goarch: "wasm", BuildMode: BuildModeExe, PCLNLoad: PCLNLoadRequired}
		ctx := &context{prog: llvmgen.NewProgram(nil), buildConf: conf}
		defer ctx.prog.Dispose()
		if scheduler {
			ctx.buildConf.Goos = "js"
			ctx.crossCompile.WasmProfile = crosscompile.WasmProfileJ64
			installLocalContextTestRuntime(ctx.prog)
		}
		pkg := &packages.Package{PkgPath: "main", ExportFile: "main.a"}
		cfg := &genConfig{rtInit: true, packageInits: []string{"example.com/user.init"}}
		ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, cfg).LPkg.String()
		assertInOrder(t, ir, `call void @"`+llvmgen.PkgRuntime+`.StartWasmPCLN"()`,
			`call void @"example.com/user.init"()`)
		if scheduler {
			assertInOrder(t, ir, `define hidden ptr @__llgo_wasm_main(`,
				`call void @"`+llvmgen.PkgRuntime+`.StartWasmPCLN"()`, `call void @"example.com/user.init"()`)
		}
	}
}

func TestGenMainModuleWindowsExitsAfterMain(t *testing.T) {
	llvm.InitializeAllTargets()
	ctx := &context{
		prog: llvmgen.NewProgram(nil),
		buildConf: &Config{
			BuildMode: BuildModeExe,
			Goos:      "windows",
			Goarch:    "arm64",
		},
	}
	pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
	mod := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{rtInit: true})
	ir := mod.LPkg.String()
	assertInOrder(t, ir,
		`call void @"example.com/foo.main"()`,
		`call i32 @fflush(ptr null)`,
		`call void @runtime.exit(i32 0)`,
	)
}

func TestGenMainModuleBuildModeFlags(t *testing.T) {
	for _, goos := range []string{"linux", "wasip1", "js"} {
		for _, mode := range []BuildMode{BuildModeExe, BuildModeCShared, BuildModeCArchive} {
			t.Run(goos+"/"+string(mode), func(t *testing.T) {
				arch := "amd64"
				if isWasmTarget(goos) {
					arch = "wasm"
				}
				ctx := &context{
					prog:      llvmgen.NewProgram(nil),
					buildConf: &Config{BuildMode: mode, Goos: goos, Goarch: arch},
				}
				defer ctx.prog.Dispose()
				pkg := &packages.Package{PkgPath: "main", ExportFile: "main.a"}
				mod := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{rtInit: true}).LPkg.Module()
				for name, want := range map[string]bool{
					"runtime.islibrary": mode == BuildModeCShared,
					"runtime.isarchive": mode == BuildModeCArchive,
				} {
					flag := mod.NamedGlobal(name)
					if flag.IsNil() || flag.Initializer().IsNil() {
						t.Fatalf("%s must be defined before runtime.init", name)
					}
					if got := flag.Initializer().ZExtValue() != 0; got != want {
						t.Fatalf("%s = %v, want %v", name, got, want)
					}
					if flag.Visibility() != llvm.HiddenVisibility {
						t.Fatalf("%s must belong to its own runtime instance", name)
					}
				}
			})
		}
	}
}

func TestGenMainModuleControlledAllThreads(t *testing.T) {
	for _, tc := range []struct {
		goos, arch, tags string
		mode             BuildMode
		enabled, gc      bool
	}{
		{"linux", "amd64", "llgo.allthreads", BuildModeExe, true, true},
		{"linux", "arm64", "llgo.allthreads,nogc", BuildModeExe, true, false},
		{"linux", "amd64", "", BuildModeExe, false, false},
		{"linux", "amd64", "llgo.allthreads", BuildModeCShared, false, false},
		{"linux", "arm64", "llgo.allthreads", BuildModeCArchive, false, false},
		{"linux", "386", "llgo.allthreads", BuildModeExe, false, false},
		{"darwin", "arm64", "llgo.allthreads", BuildModeExe, false, false},
	} {
		t.Run(tc.goos+"/"+tc.arch+"/"+string(tc.mode)+"/"+tc.tags, func(t *testing.T) {
			ctx := &context{
				prog:      llvmgen.NewProgram(nil),
				buildConf: &Config{BuildMode: tc.mode, Goos: tc.goos, Goarch: tc.arch, Tags: tc.tags},
			}
			defer ctx.prog.Dispose()
			pkg := &packages.Package{PkgPath: "main", ExportFile: "main.a"}
			ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{rtInit: true}).LPkg.String()
			if strings.Contains(ir, "@llgo_allthreads_enable_controlled") != tc.enabled {
				t.Fatalf("incorrect controlled-thread eligibility:\n%s", ir)
			}
			if tc.enabled {
				argument := "0"
				if tc.gc {
					argument = "1"
				}
				assertInOrder(t, ir, "call void @llgo_allthreads_enable_controlled(i32 "+argument+")", "call void @runtime.main()")
			}
		})
	}
}

func TestGenMainModuleExecutableRegistersCExportThread(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			ctx := &context{
				prog:      llvmgen.NewProgram(nil),
				buildConf: &Config{BuildMode: BuildModeExe, Goos: goos, Goarch: "amd64"},
			}
			defer ctx.prog.Dispose()
			pkg := &packages.Package{PkgPath: "main", ExportFile: "main.a"}
			ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{
				rtInit:       true,
				packageInits: []string{"example.com/dep.init"},
				cExports: []cExport{{
					goName: "example.com/dep.Callback", cName: "callback",
					sig: newSignature([]types.Type{types.Typ[types.Int32]}, []types.Type{types.Typ[types.Int32]}),
				}},
			}).LPkg.String()
			wrapper := ir[strings.Index(ir, "define i32 @callback(i32 %0)"):]
			assertInOrder(t, wrapper,
				`call i1 @"github.com/xgo-dev/llgo/runtime/internal/runtime.EnterForeignThread"()`,
				`call i32 @"example.com/dep.Callback"(i32 %0)`,
				`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.ExitForeignThread"(i1`,
				"ret i32",
			)
			if goos != "windows" {
				assertInOrder(t, ir,
					`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.init"()`,
					`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.EnableForeignThreadRegistration"()`,
					`call void @"example.com/dep.init"()`,
				)
			}
		})
	}
}

func TestGenMainModuleCoverageExit(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		t.Run(goos, func(t *testing.T) {
			for _, covered := range []bool{false, true} {
				ctx := &context{
					prog: llvmgen.NewProgram(nil),
					buildConf: &Config{
						BuildMode: BuildModeExe,
						Goos:      goos,
						Goarch:    "amd64",
					},
				}
				defer ctx.prog.Dispose()
				if covered {
					ctx.buildConf.Coverage = &CoverageConfig{}
				}
				pkg := &packages.Package{PkgPath: "example.com/app", ExportFile: "app.a"}
				mod := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{rtInit: true, pyInit: true})
				ir := mod.LPkg.String()
				if !covered {
					if strings.Contains(ir, "runtime.runCoverageExitHook") {
						t.Fatal("ordinary executable acquired a coverage exit hook")
					}
					continue
				}
				order := []string{
					`call void @"example.com/app.main"()`,
					`call void @Py_Finalize()`,
					`call void @runtime.runCoverageExitHook(i64 0)`,
				}
				if goos == "windows" {
					order = append(order, `call i32 @fflush(ptr null)`, `call void @runtime.exit(i32 0)`)
				}
				assertInOrder(t, ir, order...)
			}
		})
	}
}

func TestGenMainModuleWindowsStdioNobufUsesUCRTStreams(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "1")
	ctx := &context{
		prog: llvmgen.NewProgram(nil),
		buildConf: &Config{
			BuildMode: BuildModeExe,
			Goos:      "windows",
			Goarch:    "arm64",
		},
	}
	pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
	ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{}).LPkg.String()
	for _, want := range []string{
		"call ptr @__acrt_iob_func(i32 1)",
		"call ptr @__acrt_iob_func(i32 2)",
		"call i32 @setvbuf(",
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("Windows stdio setup IR missing %q:\n%s", want, ir)
		}
	}
	if got := strings.Count(ir, "i32 4, i64 0)"); got != 2 {
		t.Fatalf("Windows stdio setup used _IONBF=4 %d times, want 2:\n%s", got, ir)
	}
	for _, unwanted := range []string{"@stdout =", "@stderr ="} {
		if strings.Contains(ir, unwanted) {
			t.Fatalf("Windows stdio setup IR contains unavailable UCRT global %q:\n%s", unwanted, ir)
		}
	}
}

func TestPackageInitOrderUsesLexicalReadyPackage(t *testing.T) {
	newPackage := func(path string, imports ...*packages.Package) *packages.Package {
		pkg := &packages.Package{ID: path, PkgPath: path, Imports: make(map[string]*packages.Package)}
		for _, imported := range imports {
			pkg.Imports[imported.PkgPath] = imported
		}
		return pkg
	}
	z := newPackage("example.com/z")
	a := newPackage("example.com/a", z)
	b := newPackage("example.com/b")
	root := newPackage("example.com/main", a, b)

	order, err := packageInitOrder(root)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(order))
	for i, pkg := range order {
		got[i] = pkg.PkgPath
	}
	want := []string{"example.com/b", "example.com/z", "example.com/a", "example.com/main"}
	if !slices.Equal(got, want) {
		t.Fatalf("package init order = %v, want %v", got, want)
	}
}

func TestPackageInitOrderEdgeCases(t *testing.T) {
	if order, err := packageInitOrder(nil); err != nil || order != nil {
		t.Fatalf("nil root order = %v, %v, want nil, nil", order, err)
	}

	first := &packages.Package{ID: "first", PkgPath: "example.com/same"}
	second := &packages.Package{ID: "second", PkgPath: "example.com/same"}
	root := &packages.Package{
		ID:      "root",
		PkgPath: "example.com/root",
		Imports: map[string]*packages.Package{
			"alias/first": first,
			"first":       first,
			"nil":         nil,
			"second":      second,
		},
	}
	order, err := packageInitOrder(root)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(order))
	for i, pkg := range order {
		got[i] = pkg.ID
	}
	if want := []string{"first", "second", "root"}; !slices.Equal(got, want) {
		t.Fatalf("package init order = %v, want %v", got, want)
	}

	a := &packages.Package{ID: "a", PkgPath: "example.com/a", Imports: make(map[string]*packages.Package)}
	b := &packages.Package{ID: "b", PkgPath: "example.com/b", Imports: map[string]*packages.Package{"a": a}}
	a.Imports["b"] = b
	if _, err := packageInitOrder(a); err == nil || !strings.Contains(err.Error(), "contains a cycle") {
		t.Fatalf("cyclic package order error = %v, want cycle error", err)
	}
}

func TestLinkedPackageInitNamesFiltersUnavailablePackages(t *testing.T) {
	newPackage := func(id string) *packages.Package {
		path := "example.com/" + id
		return &packages.Package{ID: id, PkgPath: path, Types: types.NewPackage(path, id)}
	}
	root := newPackage("root")
	normal := newPackage("normal")
	noinit := newPackage("noinit")
	noinit.Types.Scope().Insert(types.NewConst(token.NoPos, noinit.Types, "LLGoPackage", types.Typ[types.String], constant.MakeString("noinit")))
	missingBuilt := newPackage("missing-built")
	missingSSA := newPackage("missing-ssa")
	missingInit := newPackage("missing-init")
	missingTypes := &packages.Package{ID: "missing-types", PkgPath: "example.com/missing-types"}
	root.Imports = map[string]*packages.Package{
		"normal":        normal,
		"noinit":        noinit,
		"missing-built": missingBuilt,
		"missing-ssa":   missingSSA,
		"missing-init":  missingInit,
		"missing-types": missingTypes,
	}

	ssaProg := ssa.NewProgram(token.NewFileSet(), 0)
	normalSSA := ssaProg.CreatePackage(normal.Types, nil, nil, true)
	noinitSSA := ssaProg.CreatePackage(noinit.Types, nil, nil, true)
	if normalSSA.Func("init") == nil || noinitSSA.Func("init") == nil {
		t.Fatal("test SSA packages are missing synthetic init functions")
	}
	missingInitSSA := &ssa.Package{Members: make(map[string]ssa.Member)}

	linked := []Package{
		nil,
		&aPackage{},
		{Package: normal, SSA: normalSSA},
		{Package: noinit, SSA: noinitSSA},
		{Package: missingSSA},
		{Package: missingInit, SSA: missingInitSSA},
		{Package: missingTypes, SSA: normalSSA},
	}
	names, err := linkedPackageInitNames(root, linked)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"example.com/normal.init"}; !slices.Equal(names, want) {
		t.Fatalf("linked init names = %v, want %v", names, want)
	}

	cycle := &packages.Package{ID: "cycle", PkgPath: "example.com/cycle", Imports: make(map[string]*packages.Package)}
	cycle.Imports["self"] = cycle
	if _, err := linkedPackageInitNames(cycle, nil); err == nil {
		t.Fatal("linkedPackageInitNames accepted an import cycle")
	}
}

func TestLinkMainPkgRejectsPackageInitCycle(t *testing.T) {
	cycle := &packages.Package{ID: "cycle", PkgPath: "example.com/cycle", Imports: make(map[string]*packages.Package)}
	cycle.Imports["self"] = cycle
	ctx := &context{
		buildConf: &Config{},
		pkgs:      make(map[*packages.Package]Package),
		pkgByID:   make(map[string]Package),
	}
	if err := linkMainPkg(ctx, cycle, nil, "", false); err == nil || !strings.Contains(err.Error(), "contains a cycle") {
		t.Fatalf("linkMainPkg cycle error = %v, want cycle error", err)
	}
}

func TestPrepareMainLinkBuildsEntryPlan(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	llvm.InitializeAllTargets()
	prog := llvmgen.NewProgram(nil)
	defer prog.Dispose()
	ctx := &context{
		prog: prog, cacheManager: &cacheManager{root: t.TempDir()},
		buildConf: &Config{
			BuildMode: BuildModeExe,
			Goos:      runtime.GOOS,
			Goarch:    runtime.GOARCH,
		},
		pkgs:    make(map[*packages.Package]Package),
		pkgByID: make(map[string]Package),
	}
	pkg := &packages.Package{ID: "example.com/main", PkgPath: "example.com/main"}
	plan, err := prepareMainLink(ctx, pkg, nil, "main.out", false)
	if err != nil {
		t.Fatal(err)
	}
	entry := plan.linkInputs[0]
	old := time.Unix(123400, 0)
	if err := os.Chtimes(entry, old, old); err != nil {
		t.Fatal(err)
	}
	second, err := prepareMainLink(ctx, pkg, nil, "other.out", false)
	if err != nil {
		t.Fatal(err)
	}
	if second.linkInputs[0] != entry || filepath.Dir(entry) != filepath.Join(ctx.cacheManager.root, "link-inputs") {
		t.Fatalf("entry object changed: %s %s", entry, second.linkInputs[0])
	}
	if st, err := os.Stat(entry); err != nil || !st.ModTime().Equal(old) {
		t.Fatalf("entry object was regenerated: %v %v", st, err)
	}
	ctx.buildConf.CompilerHash = "another compiler"
	other, err := prepareMainLink(ctx, pkg, nil, "main.out", false)
	if err != nil || other.linkInputs[0] == entry {
		t.Fatalf("compiler change reused entry object: %v %v", other, err)
	}

	if plan.outputPath != "main.out" || len(plan.linkInputs) == 0 {
		t.Fatalf("link plan = %+v", plan)
	}
}

func TestGenMainModuleWASIAsyncifyEntry(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	prog := llvmgen.NewProgram(nil)
	installLocalContextTestRuntime(prog)
	ctx := &context{
		prog: prog,
		buildConf: &Config{
			BuildMode: BuildModeExe,
			Goos:      "wasip1",
			Goarch:    "wasm",
			Target:    "wasi",
		},
		crossCompile: crosscompile.Export{
			WasmPostLink: crosscompile.WasmPostLink{Asyncify: true},
		},
	}
	pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
	mod := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{
		packageInits: []string{"example.com/dependency.init"},
	})
	ir := mod.LPkg.String()
	checks := []string{
		`define hidden ptr @__llgo_wasm_main(ptr %0)`,
		`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.init"()`,
		`call void @"example.com/dependency.init"()`,
		`call void @"example.com/foo.init"()`,
		`call void @"example.com/foo.main"()`,
		`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.RunWasmMain"()`,
	}
	for _, want := range checks {
		if !strings.Contains(ir, want) {
			t.Fatalf("WASI main module IR missing %q:\n%s", want, ir)
		}
	}
	taskStart := strings.Index(ir, "define hidden ptr @__llgo_wasm_main(")
	task := ir[taskStart:]
	task = task[:strings.Index(task, "}\n")+2]
	assertInOrder(t, task,
		`call void @"example.com/dependency.init"()`,
		`call void @"example.com/foo.init"()`,
		`call void @"example.com/foo.main"()`,
	)
	entryStart := strings.Index(ir, "define hidden i32 @__main_argc_argv(")
	if entryStart < 0 {
		t.Fatalf("WASI main module missing host entry:\n%s", ir)
	}
	if strings.Contains(ir, "define weak void @_start()") {
		t.Fatalf("WASI main module replaced wasi-libc _start:\n%s", ir)
	}
	entry := ir[entryStart:]
	entry = entry[:strings.Index(entry, "}\n")+2]
	assertInOrder(t, entry,
		"EnterLocalContext",
		`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.init"()`,
		`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.RunWasmMain"()`,
		"LeaveLocalContext",
	)
	if strings.Contains(entry, `call void @"example.com/dependency.init"()`) ||
		strings.Contains(entry, `call void @"example.com/foo.init"()`) ||
		strings.Contains(entry, `call void @"example.com/foo.main"()`) {
		t.Fatalf("WASI system-stack entry calls package main directly:\n%s", entry)
	}
}

func TestNeedsWasmRuntimeScheduler(t *testing.T) {
	tests := []struct {
		name   string
		conf   Config
		target crosscompile.Export
		want   bool
	}{
		{
			name:   "emscripten",
			conf:   Config{BuildMode: BuildModeExe},
			target: crosscompile.Export{WasmProfile: crosscompile.WasmProfileJ32, WasmProvider: crosscompile.WasmProviderEmscripten},
			want:   true,
		},
		{
			name:   "emscripten_memory64",
			conf:   Config{BuildMode: BuildModeExe},
			target: crosscompile.Export{WasmProfile: crosscompile.WasmProfileJ64, WasmProvider: crosscompile.WasmProviderEmscripten},
			want:   true,
		},
		{
			name:   "raw_gojs",
			conf:   Config{BuildMode: BuildModeExe},
			target: crosscompile.Export{WasmProfile: crosscompile.WasmProfileJ32, WasmProvider: crosscompile.WasmProviderGoJS},
			want:   true,
		},
		{
			name: "wasi_asyncify",
			conf: Config{BuildMode: BuildModeExe},
			target: crosscompile.Export{
				WasmPostLink: crosscompile.WasmPostLink{Asyncify: true},
			},
			want: true,
		},
		{
			name:   "emscripten_library",
			conf:   Config{BuildMode: BuildModeCArchive},
			target: crosscompile.Export{WasmProfile: crosscompile.WasmProfileJ32, WasmProvider: crosscompile.WasmProviderEmscripten},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := &context{buildConf: &test.conf, crossCompile: test.target}
			if got := needsWasmRuntimeScheduler(ctx); got != test.want {
				t.Fatalf("needsWasmRuntimeScheduler() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestGenMainModuleEmscriptenWorkerEntry(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	prog := llvmgen.NewProgram(nil)
	installLocalContextTestRuntime(prog)
	ctx := &context{
		prog: prog,
		buildConf: &Config{
			BuildMode: BuildModeExe,
			Goos:      "js",
			Goarch:    "wasm",
			Target:    "emscripten",
		},
		crossCompile: crosscompile.Export{
			WasmProfile:  crosscompile.WasmProfileJ32,
			WasmProvider: crosscompile.WasmProviderEmscripten,
			WasmRuntime:  crosscompile.WasmRuntime{RunMainTask: true},
		},
	}
	pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
	mod := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{})
	ir := mod.LPkg.String()
	for _, want := range []string{
		`define hidden ptr @__llgo_wasm_main(ptr %0)`,
		`define hidden i32 @__main_argc_argv(`,
		`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.RunWasmMain"()`,
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("worker main module IR missing %q:\n%s", want, ir)
		}
	}
	if strings.Contains(ir, "define weak void @_start()") || strings.Contains(ir, "define i32 @main(") {
		t.Fatalf("worker main module emitted an entry owned by Emscripten:\n%s", ir)
	}
}

func TestGenMainModuleEmscriptenDirectEntry(t *testing.T) {
	llvm.InitializeAllTargets()
	prog := llvmgen.NewProgram(nil)
	defer prog.Dispose()
	pkg := &packages.Package{ID: "example.com/main", PkgPath: "example.com/main", ExportFile: "main.a"}
	archive := &aPackage{Package: pkg, NeedRt: true, linkSnapshot: &packageLinkSnapshot{}}
	ctx := &context{
		prog: prog,
		buildConf: &Config{BuildMode: BuildModeExe, Goos: "js", Goarch: "wasm",
			Target: "emscripten", PCLNMode: PCLNNone},
		pkgs:                 map[*packages.Package]Package{pkg: archive},
		emscriptenDirectMain: true,
	}
	preparation, err := planMainLink(ctx, pkg, []*aPackage{archive})
	if err != nil {
		t.Fatal(err)
	}
	mod := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &preparation.gen)
	ir := mod.LPkg.String()
	for _, symbol := range []string{llvmgen.PkgRuntime + ".init", "EnterLocalContext", "RunWasmMain"} {
		if strings.Contains(ir, symbol) {
			t.Fatalf("direct entry retains %q:\n%s", symbol, ir)
		}
	}
	assertInOrder(t, ir, `call void @"example.com/main.init"()`, `call void @"example.com/main.main"()`)
}

func TestGenMainModuleLibrary(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	ctx := &context{
		prog: llvmgen.NewProgram(nil),
		buildConf: &Config{
			BuildMode: BuildModeCArchive,
			Goos:      "linux",
			Goarch:    "amd64",
		},
	}
	pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
	mod := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{})
	ir := mod.LPkg.String()
	if strings.Contains(ir, "__llgo_allthreads_executable") {
		t.Fatal("C archive must not enable standalone all-thread ownership")
	}
	if strings.Contains(ir, "define i32 @main") {
		t.Fatalf("library mode should not emit main function:\n%s", ir)
	}
	if !strings.Contains(ir, "@__llgo_argc = global i32 0") {
		t.Fatalf("library mode missing argc global:\n%s", ir)
	}
	if !strings.Contains(ir, "@llvm.global_ctors") {
		t.Fatalf("library mode missing constructor:\n%s", ir)
	}
	if strings.Contains(ir, "EnableForeignThreadRegistration") {
		t.Fatalf("library without C exports enabled foreign threads:\n%s", ir)
	}
}

func TestGenMainModuleLibraryInitializesRuntime(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	for _, mode := range []BuildMode{BuildModeCArchive, BuildModeCShared} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := &context{
				prog: llvmgen.NewProgram(nil),
				buildConf: &Config{
					BuildMode: mode,
					Goos:      "linux",
					Goarch:    "amd64",
				},
			}
			pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
			mod := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{
				rtInit:       true,
				packageInits: []string{"example.com/dep.init"},
			})
			ir := mod.LPkg.String()
			checks := []string{
				"define internal void @__llgo_runtime_ctor(i32 %0, ptr %1)",
				"store i32 %0, ptr @__llgo_argc",
				"store ptr %1, ptr @__llgo_argv",
				"call void @\"github.com/xgo-dev/llgo/runtime/internal/runtime.init\"()",
				"call void @\"example.com/dep.init\"()",
				"call void @\"example.com/foo.init\"()",
			}
			if mode == BuildModeCShared {
				checks = append(checks, `@__llgo_runtime_ctor_init = hidden constant ptr @__llgo_runtime_ctor, section ".init_array"`)
			} else {
				checks = append(checks, "@llvm.global_ctors = appending global")
			}
			for _, want := range checks {
				if !strings.Contains(ir, want) {
					t.Fatalf("library module IR missing %q:\n%s", want, ir)
				}
			}
			assertInOrder(t, ir,
				"store i32 %0, ptr @__llgo_argc",
				"store ptr %1, ptr @__llgo_argv",
				"call void @\"github.com/xgo-dev/llgo/runtime/internal/runtime.init\"()",
				"call void @\"example.com/dep.init\"()",
				"call void @\"example.com/foo.init\"()",
			)
			if strings.Contains(ir, "define i32 @main") {
				t.Fatalf("library mode should not emit main function:\n%s", ir)
			}
		})
	}
}

func TestGenMainModuleWindowsCSharedInitializesFromCExport(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	ctx := &context{
		prog: llvmgen.NewProgram(nil),
		buildConf: &Config{
			BuildMode: BuildModeCShared,
			Goos:      "windows",
			Goarch:    "arm64",
		},
	}
	pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
	ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{
		rtInit:       true,
		packageInits: []string{"example.com/dep.init"},
		cExports: []cExport{{
			goName: "example.com/foo.Exported",
			cName:  "Exported",
			sig:    llvmgen.NoArgsNoRet,
		}, {
			goName: "example.com/foo.Value",
			cName:  "Value",
			sig:    newSignature([]types.Type{types.Typ[types.Int32]}, []types.Type{types.Typ[types.Int32]}),
		}},
	}).LPkg.String()

	for _, want := range []string{
		"define internal void @__llgo_runtime_initialize()",
		"declare dllimport i32 @InitOnceExecuteOnce(",
		"define hidden void @__llgo_runtime_ensure_initialized()",
		"define void @Exported()",
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("Windows c-shared module IR missing %q:\n%s", want, ir)
		}
	}
	for _, unwanted := range []string{"@llvm.global_ctors", "@__llgo_runtime_ctor"} {
		if strings.Contains(ir, unwanted) {
			t.Fatalf("Windows c-shared module IR contains loader-lock constructor %q:\n%s", unwanted, ir)
		}
	}
	assertInOrder(t, ir,
		"define internal void @__llgo_runtime_initialize()",
		`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.init"()`,
		`call void @"example.com/dep.init"()`,
		`call void @"example.com/foo.init"()`,
	)
	wrapper := ir[strings.Index(ir, "define void @Exported()"):]
	assertInOrder(t, wrapper,
		"call void @__llgo_runtime_ensure_initialized()",
		`call i1 @"github.com/xgo-dev/llgo/runtime/internal/runtime.EnterForeignThread"()`,
		`call void @"example.com/foo.Exported"()`,
		`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.ExitForeignThread"(i1`,
	)
	valueWrapper := ir[strings.Index(ir, "define i32 @Value(i32 %0)"):]
	assertInOrder(t, valueWrapper,
		"call void @__llgo_runtime_ensure_initialized()",
		`call i1 @"github.com/xgo-dev/llgo/runtime/internal/runtime.EnterForeignThread"()`,
		`call i32 @"example.com/foo.Value"(i32 %0)`,
		`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.ExitForeignThread"(i1`,
		"ret i32",
	)
}

func TestGenMainModuleCArchiveRegistersCExportThread(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	for _, test := range []struct {
		goos   string
		goarch string
	}{
		{goos: "darwin", goarch: "arm64"},
		{goos: "linux", goarch: "amd64"},
		{goos: "windows", goarch: "386"},
	} {
		t.Run(test.goos+"/"+test.goarch, func(t *testing.T) {
			ctx := &context{
				prog: llvmgen.NewProgram(nil),
				buildConf: &Config{
					BuildMode: BuildModeCArchive,
					Goos:      test.goos,
					Goarch:    test.goarch,
				},
			}
			pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
			ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{
				rtInit: true,
				cExports: []cExport{{
					goName: "example.com/foo.Exported",
					cName:  "Exported",
					sig:    llvmgen.NoArgsNoRet,
				}},
			}).LPkg.String()

			if !strings.Contains(ir, "@llvm.global_ctors") {
				t.Fatalf("%s c-archive module is missing its runtime constructor:\n%s", test.goos, ir)
			}
			if strings.Contains(ir, "@__llgo_runtime_ensure_initialized") {
				t.Fatalf("%s c-archive module unexpectedly uses lazy DLL initialization:\n%s", test.goos, ir)
			}
			enablesForeignThreads := strings.Contains(ir,
				`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.EnableForeignThreadRegistration"()`)
			if want := test.goos != "windows"; enablesForeignThreads != want {
				t.Fatalf("%s c-archive foreign-thread enable = %v, want %v:\n%s",
					test.goos, enablesForeignThreads, want, ir)
			}
			wrapper := ir[strings.Index(ir, "define void @Exported()"):]
			assertInOrder(t, wrapper,
				`call i1 @"github.com/xgo-dev/llgo/runtime/internal/runtime.EnterForeignThread"()`,
				`call void @"example.com/foo.Exported"()`,
				`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.ExitForeignThread"(i1`,
			)
		})
	}
}

func TestGenMainModuleWindowsCShared386UsesStdcallInitOnce(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	ctx := &context{
		prog: llvmgen.NewProgram(nil),
		buildConf: &Config{
			BuildMode: BuildModeCShared,
			Goos:      "windows",
			Goarch:    "386",
		},
	}
	pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
	ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{rtInit: true}).LPkg.String()
	for _, want := range []string{
		"declare dllimport x86_stdcallcc i32 @InitOnceExecuteOnce(",
		"call x86_stdcallcc i32 @InitOnceExecuteOnce(",
	} {
		if !strings.Contains(ir, want) {
			t.Fatalf("Windows/386 c-shared module IR missing %q:\n%s", want, ir)
		}
	}
}

func TestGenMainModuleLibraryConstructorArgsByPlatform(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	for _, test := range []struct {
		goos     string
		wantArgs bool
	}{
		{goos: "linux", wantArgs: true},
		{goos: "darwin", wantArgs: true},
		{goos: "windows", wantArgs: false},
	} {
		t.Run(test.goos, func(t *testing.T) {
			ctx := &context{
				prog: llvmgen.NewProgram(nil),
				buildConf: &Config{
					BuildMode: BuildModeCShared,
					Goos:      test.goos,
					Goarch:    "amd64",
				},
			}
			pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
			ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{}).LPkg.String()
			hasArgSignature := strings.Contains(ir, "define internal void @__llgo_runtime_ctor(i32 %0, ptr %1)")
			hasArgStores := strings.Contains(ir, "store i32 %0, ptr @__llgo_argc") &&
				strings.Contains(ir, "store ptr %1, ptr @__llgo_argv")
			if hasArgSignature != test.wantArgs || hasArgStores != test.wantArgs {
				t.Fatalf("constructor argument capture = (%v, %v), want %v:\n%s", hasArgSignature, hasArgStores, test.wantArgs, ir)
			}
		})
	}
}

func TestGenMainModuleTestLibraryDefersMainInit(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	for _, mode := range []BuildMode{BuildModeCArchive, BuildModeCShared} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := &context{
				prog: llvmgen.NewProgram(nil),
				mode: ModeTest,
				buildConf: &Config{
					Mode:      ModeTest,
					BuildMode: mode,
					Goos:      "linux",
					Goarch:    "amd64",
				},
			}
			pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
			mod := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{
				rtInit:       true,
				packageInits: []string{"example.com/dep.init"},
			})
			ir := mod.LPkg.String()
			if !strings.Contains(ir, "call void @\"github.com/xgo-dev/llgo/runtime/internal/runtime.init\"()") {
				t.Fatalf("test library constructor missing runtime init:\n%s", ir)
			}
			if strings.Contains(ir, "call void @\"example.com/foo.init\"()") {
				t.Fatalf("test library constructor initialized test main before the C runner supplied argc/argv:\n%s", ir)
			}
			if strings.Contains(ir, "call void @\"example.com/dep.init\"()") {
				t.Fatalf("test library constructor initialized a test dependency before the C runner supplied argc/argv:\n%s", ir)
			}
		})
	}
}

func TestGenMainModuleInstallsLocalContextWhenNeeded(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	prog := llvmgen.NewProgram(nil)
	installLocalContextTestRuntime(prog)
	prog.SetLocalityInfo("example.com/state.Value", llvmgen.LocalityInfo{Locality: llvmgen.GoroutineLocal})
	prog.SetLocalStorage("example.com/state.Value", llvmgen.LocalStoragePackage)
	ctx := &context{
		prog: prog,
		buildConf: &Config{
			BuildMode: BuildModeExe,
			Goos:      "linux",
			Goarch:    "amd64",
		},
	}
	pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
	ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{}).LPkg.String()
	assertInOrder(t, ir,
		"EnterLocalContext",
		"call void @runtime.main()",
		"LeaveLocalContext",
	)
}

func TestGenMainModuleWASIThreadsInstallsLocalContextWithoutUserLocality(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoWasiThreads, "1")
	prog := llvmgen.NewProgram(&llvmgen.Target{GOOS: "wasip1", GOARCH: "wasm", Target: "wasi"})
	installLocalContextTestRuntime(prog)
	ctx := &context{
		prog: prog,
		buildConf: &Config{
			BuildMode: BuildModeExe,
			Goos:      "wasip1",
			Goarch:    "wasm",
			Target:    "wasi",
		},
	}
	pkg := &packages.Package{PkgPath: "example.com/foo", ExportFile: "foo.a"}
	ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{rtInit: true}).LPkg.String()
	assertInOrder(t, ir,
		"EnterLocalContext",
		`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.init"()`,
		`call void @"example.com/foo.main"()`,
		"LeaveLocalContext",
	)
}

func TestGenMainModuleGCInit(t *testing.T) {
	llvm.InitializeAllTargets()
	t.Setenv(llgoStdioNobuf, "")
	for _, tc := range []struct {
		name       string
		goos, arch string
		mode       BuildMode
		tags       string
		rtInit     bool
	}{
		{"linux-exe", "linux", "amd64", BuildModeExe, "", true},
		{"darwin-exe", "darwin", "arm64", BuildModeExe, "", true},
		{"windows-exe", "windows", "arm64", BuildModeExe, "", true},
		{"linux-cshared", "linux", "amd64", BuildModeCShared, "", true},
		{"darwin-carchive", "darwin", "arm64", BuildModeCArchive, "", true},
		{"windows-cshared", "windows", "arm64", BuildModeCShared, "", true},
		{"nogc", "linux", "amd64", BuildModeExe, "nogc", true},
		{"baremetal", "linux", "arm", BuildModeExe, "baremetal", true},
		{"wasip1", "wasip1", "wasm", BuildModeExe, "", true},
		{"js-wasm", "js", "wasm", BuildModeExe, "", true},
		{"no-rtinit", "linux", "amd64", BuildModeExe, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &context{
				prog: llvmgen.NewProgram(nil),
				buildConf: &Config{
					BuildMode: tc.mode,
					Goos:      tc.goos,
					Goarch:    tc.arch,
					Tags:      tc.tags,
				},
			}
			defer ctx.prog.Dispose()
			pkg := &packages.Package{PkgPath: "main", ExportFile: "main.a"}
			ir := genMainModule(ctx, llvmgen.PkgRuntime, pkg, &genConfig{rtInit: tc.rtInit}).LPkg.String()
			wantCall := `call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.InitGC"()`
			got := strings.Contains(ir, wantCall)
			if got != tc.rtInit {
				t.Fatalf("runtime.InitGC emitted = %v, want %v:\n%s", got, tc.rtInit, ir)
			}
			if tc.rtInit {
				assertInOrder(t, ir,
					wantCall,
					`call void @"github.com/xgo-dev/llgo/runtime/internal/runtime.init"()`,
				)
			}
		})
	}
}

func installLocalContextTestRuntime(prog llvmgen.Program) {
	runtimePkg := types.NewPackage(llvmgen.PkgRuntime, "runtime")
	contextName := types.NewTypeName(token.NoPos, runtimePkg, "LocalContext", nil)
	contextType := types.NewNamed(contextName, types.NewStruct(nil, nil), nil)
	runtimePkg.Scope().Insert(contextName)
	contextPointer := types.NewPointer(contextType)
	enterParams := types.NewTuple(types.NewParam(token.NoPos, runtimePkg, "ctx", contextPointer))
	enterResults := types.NewTuple(types.NewParam(token.NoPos, runtimePkg, "previous", types.Typ[types.Uintptr]))
	runtimePkg.Scope().Insert(types.NewFunc(token.NoPos, runtimePkg, "EnterLocalContext", types.NewSignatureType(nil, nil, nil, enterParams, enterResults, false)))
	leaveParams := types.NewTuple(
		types.NewParam(token.NoPos, runtimePkg, "ctx", contextPointer),
		types.NewParam(token.NoPos, runtimePkg, "previous", types.Typ[types.Uintptr]),
	)
	runtimePkg.Scope().Insert(types.NewFunc(token.NoPos, runtimePkg, "LeaveLocalContext", types.NewSignatureType(nil, nil, nil, leaveParams, nil, false)))
	prog.SetRuntime(runtimePkg)
}

func assertInOrder(t *testing.T, s string, wants ...string) {
	t.Helper()
	offset := 0
	for _, want := range wants {
		i := strings.Index(s[offset:], want)
		if i < 0 {
			t.Fatalf("IR missing ordered entry %q after byte %d:\n%s", want, offset, s)
		}
		offset += i + len(want)
	}
}
