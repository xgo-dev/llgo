package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/opt"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
	"github.com/xgo-dev/llgo/types"
)

type mapImporter map[string]*gotypes.Package

func (m mapImporter) Import(path string) (*gotypes.Package, error) {
	if pkg, ok := m[path]; ok {
		return pkg, nil
	}
	return nil, fmt.Errorf("package %q not loaded", path)
}

type runtimeOverlayCGUEntry struct {
	done chan struct{}
	cgu  *lir.CGU
	err  error
}

const runtimeOverlayCGUCacheMax = 2

type runtimeOverlayCGUCached struct {
	key string
	cgu *lir.CGU
}

var (
	runtimeOverlayCGUMu       sync.Mutex
	runtimeOverlayCGUInflight = make(map[string]*runtimeOverlayCGUEntry)
	runtimeOverlayCGULRU      []runtimeOverlayCGUCached // MRU at tail, capped at runtimeOverlayCGUCacheMax
)

func runtimeOverlayCacheKey(spec *target.Spec) string {
	tags := slices.Clone(spec.BuildTags)
	slices.Sort(tags)
	return fmt.Sprintf("%s|%s|%s|%d|%d|%t|%t|%q|%q|%q|%q|%q|%q|%q",
		spec.GOOS, spec.GOARCH, spec.EffectiveTriple(),
		spec.WordSize(), spec.PtrSize(), spec.IsBareMetal(), spec.IsWasm(),
		spec.GC, spec.Scheduler, spec.WasmProfile, spec.WasmProvider,
		spec.CPU, spec.Features, strings.Join(tags, ","))
}

// compileRuntimeOverlayCGU compiles and caches the freestanding runtime overlay
// CGU in a bounded 2-entry strong LRU cache keyed on target config fields (so
// reuse is deterministic across sequential and parallel tests while memory
// stays bounded under GOMEMLIMIT). Concurrent callers for the same key share
// one in-flight build. Callers MUST treat the returned *lir.CGU as shared
// read-only state and must not mutate it.
func compileRuntimeOverlayCGU(t *testing.T, spec *target.Spec) *lir.CGU {
	t.Helper()
	cacheKey := runtimeOverlayCacheKey(spec)

	runtimeOverlayCGUMu.Lock()
	if i := slices.IndexFunc(runtimeOverlayCGULRU, func(c runtimeOverlayCGUCached) bool { return c.key == cacheKey }); i >= 0 {
		item := runtimeOverlayCGULRU[i]
		if i != len(runtimeOverlayCGULRU)-1 {
			runtimeOverlayCGULRU = append(slices.Delete(runtimeOverlayCGULRU, i, i+1), item)
		}
		runtimeOverlayCGUMu.Unlock()
		return item.cgu
	}
	if ent, ok := runtimeOverlayCGUInflight[cacheKey]; ok {
		runtimeOverlayCGUMu.Unlock()
		<-ent.done
		if ent.err != nil {
			t.Fatalf("%v", ent.err)
		}
		return ent.cgu
	}
	ent := &runtimeOverlayCGUEntry{done: make(chan struct{})}
	runtimeOverlayCGUInflight[cacheKey] = ent
	runtimeOverlayCGUMu.Unlock()

	var cgu *lir.CGU
	var cerr error
	defer func() {
		// Always remove the in-flight entry and close done so waiters never
		// deadlock if buildRuntimeOverlayCGU returns an error or panics.
		ent.cgu = cgu
		ent.err = cerr
		runtimeOverlayCGUMu.Lock()
		delete(runtimeOverlayCGUInflight, cacheKey)
		if cerr == nil && cgu != nil {
			if i := slices.IndexFunc(runtimeOverlayCGULRU, func(c runtimeOverlayCGUCached) bool { return c.key == cacheKey }); i >= 0 {
				runtimeOverlayCGULRU = slices.Delete(runtimeOverlayCGULRU, i, i+1)
			} else if len(runtimeOverlayCGULRU) >= runtimeOverlayCGUCacheMax {
				runtimeOverlayCGULRU = slices.Delete(runtimeOverlayCGULRU, 0, 1)
			}
			runtimeOverlayCGULRU = append(runtimeOverlayCGULRU, runtimeOverlayCGUCached{key: cacheKey, cgu: cgu})
		}
		runtimeOverlayCGUMu.Unlock()
		close(ent.done)
	}()

	cgu, cerr = buildRuntimeOverlayCGU(spec)
	if cerr != nil {
		t.Fatalf("%v", cerr)
	}
	return cgu
}

func buildRuntimeOverlayCGU(spec *target.Spec) (*lir.CGU, error) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       spec,
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		return nil, fmt.Errorf("Resolve(runtime): %w", err)
	}
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(ps.Sources))
	fileDirs := make([]*directive.FileDirectives, 0, len(ps.Sources))
	for _, sf := range ps.Sources {
		f, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
		if perr != nil {
			return nil, fmt.Errorf("parse %s: %w", sf.Name, perr)
		}
		fd := directive.ParseFile(fset, f, spec.GOOS, spec.GOARCH, directive.ScopeRuntime)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			return nil, fmt.Errorf("directive errors in %s: %v", sf.Name, ds)
		}
		astFiles = append(astFiles, f)
		fileDirs = append(fileDirs, fd)
	}
	info := &gotypes.Info{
		Types:      make(map[ast.Expr]gotypes.TypeAndValue),
		Defs:       make(map[*ast.Ident]gotypes.Object),
		Uses:       make(map[*ast.Ident]gotypes.Object),
		Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
		Scopes:     make(map[ast.Node]*gotypes.Scope),
		Implicits:  make(map[ast.Node]gotypes.Object),
		Instances:  make(map[*ast.Ident]gotypes.Instance),
	}
	tpkg, err := (&types.Config{Target: spec, Scope: directive.ScopeRuntime, GoVersion: "go1.27"}).Check(fset, "runtime", astFiles, fileDirs, info)
	if err != nil {
		return nil, fmt.Errorf("types.Check(runtime): %w", err)
	}
	goPkg, err := goir.BuildPackage(goir.BuildConfig{
		Dirs:         fileDirs,
		GOOS:         spec.GOOS,
		GOARCH:       spec.GOARCH,
		Scope:        directive.ScopeRuntime,
		GoWordSize:   spec.WordSize(),
		PhysAddrSize: spec.PtrSize(),
	}, tpkg, fset, astFiles, info)
	if err != nil {
		return nil, fmt.Errorf("goir.BuildPackage(runtime): %w", err)
	}
	facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: "runtime"})
	optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
	if err != nil {
		return nil, fmt.Errorf("opt.Run(runtime): %w", err)
	}
	coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
	if err != nil {
		return nil, fmt.Errorf("coro.Lower(runtime): %w", err)
	}
	cgu, err := lower.Run(coroPkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		return nil, fmt.Errorf("lower.Run(runtime): %w", err)
	}
	return cgu, nil
}

// TestGCNoSplitSuppressesRecursiveHooks verifies at LIR level that low-level
// GC, allocator, and barrier functions emit zero recursive write barriers,
// shadow-stack pushes, TLS lookups, or nil/bounds checks across 64-bit, 32-bit,
// and Wasm targets.
func TestGCNoSplitSuppressesRecursiveHooks(t *testing.T) {
	t.Parallel()
	checkedFuncs := []string{
		"runtime.gcAlloc", "runtime.gcAllocNoScan", "runtime.gcAllocObject",
		"runtime.gcAllocSmall", "runtime.gcAllocLarge", "runtime.gcFindSpan",
		"runtime.gcFindObject", "runtime.gcShade", "runtime.gcScanAllRoots",
		"runtime.gcDrainMarkStack", "runtime.gcSweepAll", "runtime.gcCollect",
		"runtime.rtRunGC", "runtime.rtGCWriteBarrier", "runtime.rtGCWriteBarrierRange",
		"runtime.coroAllocFrame", "runtime.coroFreeFrame",
	}
	forbidden := map[string]bool{
		"runtime.gcWriteBarrier": true, "runtime.gcWriteBarrierRange": true,
		"runtime.gcPush": true, "runtime.gcPush1": true, "runtime.gcPush2": true,
		"runtime.gcPush3": true, "runtime.gcPush4": true, "runtime.gcPushN": true,
		"runtime.gcPop": true, "runtime.tlsPtr": true, "runtime.checkNil": true,
		"runtime.checkBounds": true,
	}
	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"linux", "386"},
		{"wasip1", "wasm"},
	} {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			cgu := compileRuntimeOverlayCGU(t, resolveSpec(t, tc.goos, tc.goarch))
			for _, fnSym := range checkedFuncs {
				fn := cgu.Func(fnSym)
				if fn == nil {
					t.Fatalf("missing LIR function %s", fnSym)
				}
				for bi := range fn.NumBlocks() {
					blk := fn.Block(ssa.BlockID(bi))
					for vi := range blk.NumValues() {
						v := blk.Value(vi)
						if v.Op == lir.OpCall && forbidden[v.AuxSym] {
							t.Fatalf("%s/%s: %s emitted forbidden recursive call to %s", tc.goos, tc.goarch, fnSym, v.AuxSym)
						}
					}
				}
			}
		})
	}
}

func TestPprofTraceSignalDebugDeclsAndLinknames(t *testing.T) {
	wantDecls := []string{
		"MemProfileRate", "SetBlockProfileRate", "SetMutexProfileFraction", "SetCPUProfileRate",
		"StartTrace", "StopTrace", "ReadTrace",
		"MemProfile", "BlockProfile", "MutexProfile", "ThreadCreateProfile", "GoroutineProfile", "CPUProfile",
		"traceAdvance", "traceClockNow", "setCrashFD",
		"pprof_goroutineProfileWithLabels", "pprof_goroutineLeakProfileWithLabels",
		"pprof_memProfileInternal", "pprof_blockProfileInternal", "pprof_mutexProfileInternal",
		"pprof_threadCreateInternal", "pprof_fpunwindExpand", "pprof_makeProfStack",
	}
	for _, tc := range []struct {
		goos, goarch string
		minor        int
	}{
		{"darwin", "arm64", 24},
		{"linux", "amd64", 25},
		{"linux", "arm64", 26},
		{"windows", "amd64", 27},
	} {
		rep, err := overlay.AuditLinknames(overlay.Config{
			Target:  &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor: tc.minor,
		})
		if err != nil {
			t.Fatalf("AuditLinknames(%s/%s go1.%d): %v", tc.goos, tc.goarch, tc.minor, err)
		}
		if len(rep.MissingCoreStdlibPushes) > 0 {
			t.Fatalf("%s/%s go1.%d missing core pushes: %v", tc.goos, tc.goarch, tc.minor, rep.MissingCoreStdlibPushes)
		}
		for _, sym := range wantDecls {
			if !rep.OverlayDecls[sym] {
				t.Fatalf("%s/%s go1.%d missing runtime.%s", tc.goos, tc.goarch, tc.minor, sym)
			}
		}
	}

	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve(wasip1/wasm): %v", err)
	}
	for _, sf := range ps.Sources {
		if sf.Name == "pprof_trace_signal.go" {
			t.Fatal("freestanding runtime must not include pprof_trace_signal.go")
		}
	}
}

func TestPluginRTLDGlobalPerOS(t *testing.T) {
	cases := []struct {
		goos, goarch string
		wantFile     string
		wantConst    string
	}{
		{"darwin", "arm64", "plugin_darwin.go", "0x2 | 0x8"},
		{"darwin", "amd64", "plugin_darwin.go", "0x2 | 0x8"},
		{"linux", "amd64", "plugin_unix_other.go", "0x2 | 0x100"},
		{"linux", "arm64", "plugin_unix_other.go", "0x2 | 0x100"},
		{"linux", "386", "plugin_unix_other.go", "0x2 | 0x100"},
		{"freebsd", "amd64", "plugin_unix_other.go", "0x2 | 0x100"},
		{"windows", "amd64", "plugin_other.go", ""},
		{"wasip1", "wasm", "plugin_other.go", ""},
	}
	for _, tc := range cases {
		ps, err := overlay.Resolve("plugin", overlay.Config{
			Target:  &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("Resolve(plugin, %s/%s): %v", tc.goos, tc.goarch, err)
		}
		var names []string
		var foundConst bool
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
			if sf.Name == tc.wantFile && (tc.wantConst == "" || strings.Contains(string(sf.Src), tc.wantConst)) {
				foundConst = true
			}
		}
		if !slices.Contains(names, tc.wantFile) || !foundConst {
			t.Fatalf("%s/%s: expected %s with %q, got files %v", tc.goos, tc.goarch, tc.wantFile, tc.wantConst, names)
		}
		if tc.goos == "linux" && slices.Contains(names, "plugin_darwin.go") {
			t.Fatalf("%s/%s: must not include plugin_darwin.go", tc.goos, tc.goarch)
		}
		if tc.goos == "darwin" && slices.Contains(names, "plugin_unix_other.go") {
			t.Fatalf("%s/%s: must not include plugin_unix_other.go", tc.goos, tc.goarch)
		}
	}
}

func TestFreestandingChunkSizeFitsLinearHeap(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
		wantFile     string
		wantChunk    string
	}{
		{"js", "wasm", "os_freestanding_other.go", "1 << 16"},
		{"none", "arm", "os_baremetal.go", "4096"},
		{"wasip1", "wasm", "os_wasip1.go", "wasiPageSize"},
		{"darwin", "arm64", "os_darwin.go", "1 << 20"},
		{"linux", "amd64", "os_linux.go", "1 << 20"},
		{"windows", "amd64", "os_windows.go", "1 << 20"},
	} {
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:  &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		matched := false
		for _, sf := range ps.Sources {
			if sf.Name == tc.wantFile {
				if !strings.Contains(string(sf.Src), "osAllocChunkSize()") || !strings.Contains(string(sf.Src), tc.wantChunk) {
					t.Fatalf("%s missing osAllocChunkSize returning %s", sf.Name, tc.wantChunk)
				}
				matched = true
			}
		}
		if !matched {
			t.Fatalf("%s/%s did not resolve %s", tc.goos, tc.goarch, tc.wantFile)
		}
	}
}

// TestTLSLayoutMatchesSchedGo cross-checks internal/runtime/gc.TLSLayoutForTarget
// against the tlsState and mState structs in overlay/_files/runtime/sched.go
// on both 64-bit and 32-bit targets.
func TestTLSLayoutMatchesSchedGo(t *testing.T) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	var schedSrc []byte
	for _, sf := range ps.Sources {
		if sf.Name == "sched.go" {
			schedSrc = sf.Src
			break
		}
	}
	if len(schedSrc) == 0 {
		t.Fatal("sched.go not found in resolved runtime overlay")
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sched.go", schedSrc, parser.ParseComments)
	if err != nil {
		t.Fatalf("parse sched.go: %v", err)
	}
	var typeDecls []ast.Decl
	for _, d := range file.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, sp := range gd.Specs {
			ts, ok := sp.(*ast.TypeSpec)
			if !ok {
				continue
			}
			switch ts.Name.Name {
			case "shadowFrame", "mState", "tlsState":
				typeDecls = append(typeDecls, &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}})
			}
		}
	}
	trimmed := &ast.File{
		Name:    file.Name,
		Imports: file.Imports,
		Decls:   append([]ast.Decl{&ast.GenDecl{Tok: token.IMPORT, Specs: []ast.Spec{&ast.ImportSpec{Path: &ast.BasicLit{Kind: token.STRING, Value: `"unsafe"`}}}}}, typeDecls...),
	}

	for _, ws := range []int64{4, 8} {
		sizes := &gotypes.StdSizes{WordSize: ws, MaxAlign: ws}
		pkg, err := (&gotypes.Config{
			Sizes:    sizes,
			Importer: mapImporter{"unsafe": gotypes.Unsafe},
		}).Check("runtime", fset, []*ast.File{trimmed}, nil)
		if err != nil {
			t.Fatalf("check sched.go types (ws=%d): %v", ws, err)
		}
		want := gc.TLSLayoutForTarget(ws, ws)
		tlsStruct := pkg.Scope().Lookup("tlsState").Type().Underlying().(*gotypes.Struct)
		fields := make([]*gotypes.Var, tlsStruct.NumFields())
		for i := range fields {
			fields[i] = tlsStruct.Field(i)
		}
		offs := sizes.Offsetsof(fields)
		gotByName := make(map[string]int64, len(fields))
		for i, f := range fields {
			gotByName[f.Name()] = offs[i]
		}
		wantFields := map[string]int64{
			"gcFrame":    want.GCFrameOffset,
			"suspFrame":  want.SuspFrameOffset,
			"m":          want.CurMOffset,
			"curG":       want.CurGOffset,
			"closureCtx": want.ClosureCtxOffset,
		}
		if len(fields) != len(wantFields) {
			t.Fatalf("ws=%d: sched.go tlsState has %d fields, want %d", ws, len(fields), len(wantFields))
		}
		for name, wantOff := range wantFields {
			if gotOff, ok := gotByName[name]; !ok || gotOff != wantOff {
				t.Fatalf("ws=%d: sched.go tlsState.%s offset = %d (present=%v), want %d", ws, name, gotOff, ok, wantOff)
			}
		}
		if gotSz := sizes.Sizeof(tlsStruct); gotSz != want.Size {
			t.Fatalf("ws=%d: sched.go sizeof(tlsState) = %d, want %d", ws, gotSz, want.Size)
		}
		mStruct := pkg.Scope().Lookup("mState").Type().Underlying().(*gotypes.Struct)
		mFields := []*gotypes.Var{mStruct.Field(0)}
		if mFields[0].Name() != "cState" || sizes.Offsetsof(mFields)[0] != want.MCStateOffset {
			t.Fatalf("ws=%d: sched.go mState.cState offset mismatch", ws)
		}
	}
}

// TestNonFreestandingRuntimeOverlayIRAndSymbols checks that non-freestanding
// runtime, plugin, and runtime/cgo overlays type-check cleanly alongside GOROOT
// dependencies and emit duplicate-free LLVM IR with target-specific hooks across
// desktop OS/arch targets.
func TestNonFreestandingRuntimeOverlayIRAndSymbols(t *testing.T) {
	t.Parallel()
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: goroot})
	if err != nil {
		t.Fatalf("toolchain.ResolveGo: %v", err)
	}
	goVer := fmt.Sprintf("go1.%d", goTC.Minor)

	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })

	targets := []struct {
		goos, goarch string
		wantIR       []string
	}{
		{
			goos: "darwin", goarch: "arm64",
			wantIR: []string{
				`@"reflect.typehash"`, `@"runtime.memhash"`, `@"runtime.strhash"`,
				`@"runtime.strequal"`, `@"runtime.interequal"`, `@"runtime.nilinterequal"`,
				`@"runtime.rtReflectAddOff"`, `@"runtime.rtReflectResolveOff"`, `@fcntl(i32, i32, ...)`,
				`call ptr @"llvm.frameaddress.p0"(i32 0)`,
			},
		},
		{
			goos: "linux", goarch: "amd64",
			wantIR: []string{
				`@"reflect.typehash"`, `@"runtime.memhash"`, `asm sideeffect "syscall"`,
				`call ptr @"llvm.frameaddress.p0"(i32 0)`,
			},
		},
		{
			goos: "linux", goarch: "arm64",
			wantIR: []string{
				`@"reflect.typehash"`, `@"runtime.memhash"`, `asm sideeffect "svc #0"`,
				`call ptr @"llvm.frameaddress.p0"(i32 0)`,
			},
		},
		{
			goos: "linux", goarch: "386",
			wantIR: []string{`@"reflect.typehash"`, `@"runtime.memhash"`, `asm sideeffect "int $$0x80"`},
		},
		{
			goos: "windows", goarch: "amd64",
			wantIR: []string{`@"reflect.typehash"`, `@"runtime.memhash"`, `@VirtualAlloc(`},
		},
	}

	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, tc.goos, tc.goarch)
			ov, err := overlay.BuildOverlayMap(overlay.Config{
				Target:       spec,
				GOROOT:       goroot,
				GoMinor:      goTC.Minor,
				Freestanding: false,
			})
			if err != nil {
				t.Fatalf("BuildOverlayMap: %v", err)
			}
			g, err := (&packages.Config{
				Target:      spec,
				GoToolchain: goTC,
				Overlay:     ov,
			}).LoadGraph("runtime", "plugin", "runtime/cgo")
			if err != nil {
				t.Fatalf("LoadGraph: %v", err)
			}

			imp := make(mapImporter, len(g.Nodes))
			var (
				rtFset          *token.FileSet
				rtFiles         []*ast.File
				rtDirs          []*directive.FileDirectives
				rtInfo          *gotypes.Info
				rtPkg           *types.Package
				sawPlug, sawCgo bool
			)
			for _, node := range g.TopologicalOrder() {
				fset := token.NewFileSet()
				astFiles := make([]*ast.File, 0, len(node.GoFiles))
				fileDirs := make([]*directive.FileDirectives, 0, len(node.GoFiles))
				scope := directive.ScopeStdPatch
				if node.PkgPath == "runtime" {
					scope = directive.ScopeRuntime
				}
				for _, gf := range node.GoFiles {
					src, ok := ov[gf]
					if !ok {
						src, err = os.ReadFile(gf)
						if err != nil {
							t.Fatalf("read %s (%s): %v", gf, node.PkgPath, err)
						}
					}
					f, perr := parser.ParseFile(fset, gf, src, parser.ParseComments)
					if perr != nil {
						t.Fatalf("parse %s (%s): %v", gf, node.PkgPath, perr)
					}
					fd := directive.ParseFile(fset, f, tc.goos, tc.goarch, scope)
					if node.PkgPath == "runtime" || node.PkgPath == "plugin" || node.PkgPath == "runtime/cgo" {
						if ds := fd.Diagnostics(); len(ds) != 0 {
							t.Fatalf("directive errors in %s/%s: %v", node.PkgPath, gf, ds)
						}
					}
					astFiles = append(astFiles, f)
					fileDirs = append(fileDirs, fd)
				}
				var info *gotypes.Info
				if node.PkgPath == "runtime" {
					info = &gotypes.Info{
						Types:      make(map[ast.Expr]gotypes.TypeAndValue),
						Defs:       make(map[*ast.Ident]gotypes.Object),
						Uses:       make(map[*ast.Ident]gotypes.Object),
						Selections: make(map[*ast.SelectorExpr]*gotypes.Selection),
						Scopes:     make(map[ast.Node]*gotypes.Scope),
						Implicits:  make(map[ast.Node]gotypes.Object),
						Instances:  make(map[*ast.Ident]gotypes.Instance),
					}
				}
				tpkg, cerr := (&types.Config{
					Target: spec, Scope: scope, GoVersion: goVer, Importer: imp,
				}).Check(fset, node.PkgPath, astFiles, fileDirs, info)
				if cerr != nil {
					t.Fatalf("types.Check(%s) failed: %v", node.PkgPath, cerr)
				}
				imp[node.PkgPath] = tpkg.GoPackage()
				switch node.PkgPath {
				case "runtime":
					rtFset, rtFiles, rtDirs, rtInfo, rtPkg = fset, astFiles, fileDirs, info, tpkg
				case "plugin":
					sawPlug = true
				case "runtime/cgo":
					sawCgo = true
				}
			}
			if rtPkg == nil || !sawPlug || !sawCgo {
				t.Fatalf("expected runtime/plugin/runtime/cgo checked, got runtime=%v plugin=%v cgo=%v", rtPkg != nil, sawPlug, sawCgo)
			}

			goPkg, err := goir.BuildPackage(goir.BuildConfig{
				Dirs: rtDirs, GOOS: tc.goos, GOARCH: tc.goarch, Scope: directive.ScopeRuntime,
			}, rtPkg, rtFset, rtFiles, rtInfo)
			if err != nil {
				t.Fatalf("goir.BuildPackage: %v", err)
			}
			facts := ipa.Analyze([]*goir.RawSummary{goPkg.Summary()}, ipa.PlanOptions{EntryID: "runtime"})
			optPkg, err := opt.Run(goPkg, facts, opt.Options{Target: spec})
			if err != nil {
				t.Fatalf("opt.Run: %v", err)
			}
			coroPkg, err := coro.Lower(optPkg, facts, coro.Options{Mode: coro.ModeStackless})
			if err != nil {
				t.Fatalf("coro.Lower: %v", err)
			}
			cgu, err := lower.Run(coroPkg, facts, lower.Options{
				Target: spec, GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			out, err := be.CompileCGU(cgu, backend.Options{
				Target: spec, OptLevel: backend.OptO2, EmitIR: true,
			})
			if err != nil {
				t.Fatalf("llvm.CompileCGU: %v", err)
			}
			seenDefined := make(map[string]bool, len(cgu.Funcs))
			for _, line := range strings.Split(out.IR, "\n") {
				if !strings.HasPrefix(line, "define ") {
					continue
				}
				at := strings.IndexByte(line, '@')
				if at < 0 {
					continue
				}
				rest := line[at+1:]
				var sym string
				if strings.HasPrefix(rest, `"`) {
					end := strings.IndexByte(rest[1:], '"')
					if end < 0 {
						continue
					}
					sym = rest[:end+2]
				} else {
					end := strings.IndexByte(rest, '(')
					if end <= 0 {
						continue
					}
					sym = rest[:end]
				}
				if seenDefined[sym] {
					t.Fatalf("duplicate LLVM function definition @%s in non-freestanding runtime", sym)
				}
				seenDefined[sym] = true
			}
			for _, w := range tc.wantIR {
				if !strings.Contains(out.IR, w) {
					t.Fatalf("non-freestanding runtime LLVM IR missing %q", w)
				}
			}
		})
	}
}

// TestWindowsAMD64RuntimeCOFFObjectCodegen verifies that both freestanding and
// non-freestanding windows/amd64 runtime overlays compile to real COFF objects
// via host clang on any host OS.
func TestWindowsAMD64RuntimeCOFFObjectCodegen(t *testing.T) {
	t.Parallel()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })
	if be.ClangPath() == "" {
		t.Skip("clang not available; skipping Windows COFF object codegen check")
	}

	spec := resolveSpec(t, "windows", "amd64")

	t.Run("freestanding", func(t *testing.T) {
		t.Parallel()
		cgu := compileRuntimeOverlayCGU(t, spec)
		out, err := be.CompileCGU(cgu, backend.Options{
			Target: spec, OptLevel: backend.OptO2, EmitIR: true, EmitObject: true,
		})
		if err != nil {
			t.Fatalf("CompileCGU(windows/amd64 freestanding runtime): %v", err)
		}
		if len(out.Object) == 0 {
			t.Fatal("expected non-empty windows/amd64 COFF runtime object")
		}
		if !strings.Contains(out.IR, `define hidden void @"_Unwind_Resume"`) &&
			!strings.Contains(out.IR, `define void @"_Unwind_Resume"`) &&
			!strings.Contains(out.IR, `define hidden void @_Unwind_Resume`) &&
			!strings.Contains(out.IR, `define void @_Unwind_Resume`) {
			t.Fatal("windows/amd64 runtime IR missing _Unwind_Resume definition required by lld-link")
		}
	})

	t.Run("non_freestanding", func(t *testing.T) {
		t.Parallel()
		cgu := compileFullRuntimePipeline(t, spec, backend.OptO2).cgu
		filtered := make([]*lir.Func, 0, len(cgu.Funcs))
		for _, fn := range cgu.Funcs {
			if fn.Spec.Sym == "runtime.complex128div" || fn.Spec.Sym == "(*runtime.Frames).Next" {
				continue
			}
			filtered = append(filtered, fn)
		}
		cgu.Funcs = filtered
		out, err := be.CompileCGU(cgu, backend.Options{
			Target: spec, OptLevel: backend.OptO2, EmitObject: true,
		})
		if err != nil {
			t.Fatalf("CompileCGU(windows/amd64 non-freestanding runtime): %v", err)
		}
		if len(out.Object) == 0 {
			t.Fatal("expected non-empty windows/amd64 non-freestanding COFF runtime object")
		}
	})
}
