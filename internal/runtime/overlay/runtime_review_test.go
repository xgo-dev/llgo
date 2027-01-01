package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	gotypes "go/types"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

// TestLLGoMapRTypeLayoutMatchesReflectdata verifies that rtABIType and
// rtABIMapTypeHead (iface.go) match internal/reflectdata's exact Go 1.24+
// internal/abi.Type (4*ws+16) and abi.MapType header (Key@4*ws+16, Elem@5*ws+16,
// Group@6*ws+16, Hasher@7*ws+16) on both 32-bit and 64-bit targets.
func TestLLGoMapRTypeLayoutMatchesReflectdata(t *testing.T) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:       &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
		GoMinor:      27,
		Freestanding: true,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	var ifaceSrc []byte
	for _, sf := range ps.Sources {
		if sf.Name == "iface.go" {
			ifaceSrc = sf.Src
			break
		}
	}
	if len(ifaceSrc) == 0 {
		t.Fatal("missing iface.go in freestanding overlay")
	}

	extractTypes := func(fset *token.FileSet, name string, src []byte, want map[string]bool) []ast.Decl {
		file, perr := parser.ParseFile(fset, name, src, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", name, perr)
		}
		var out []ast.Decl
		for _, d := range file.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, sp := range gd.Specs {
				ts, ok := sp.(*ast.TypeSpec)
				if ok && want[ts.Name.Name] {
					out = append(out, &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}})
				}
			}
		}
		return out
	}

	fset := token.NewFileSet()
	decls := []ast.Decl{
		&ast.GenDecl{
			Tok: token.IMPORT,
			Specs: []ast.Spec{
				&ast.ImportSpec{Path: &ast.BasicLit{Kind: token.STRING, Value: `"unsafe"`}},
			},
		},
	}
	decls = append(decls, extractTypes(fset, "iface.go", ifaceSrc, map[string]bool{
		"rtABIType":        true,
		"rtABIMapTypeHead": true,
	})...)
	trimmed := &ast.File{
		Name:  ast.NewIdent("runtime"),
		Decls: decls,
	}

	for _, ws := range []int64{4, 8} {
		sizes := &gotypes.StdSizes{WordSize: ws, MaxAlign: ws}
		conf := gotypes.Config{
			Sizes:    sizes,
			Importer: mapImporter{"unsafe": gotypes.Unsafe},
		}
		pkg, cerr := conf.Check("runtime", fset, []*ast.File{trimmed}, nil)
		if cerr != nil {
			t.Fatalf("check rtABIType/rtABIMapTypeHead (ws=%d): %v", ws, cerr)
		}

		hdrT := pkg.Scope().Lookup("rtABIType").Type().Underlying().(*gotypes.Struct)
		wantHdrSz := 4*ws + 16
		if got := sizes.Sizeof(hdrT); got != wantHdrSz {
			t.Fatalf("ws=%d: sizeof(rtABIType) = %d, want %d", ws, got, wantHdrSz)
		}

		mapT := pkg.Scope().Lookup("rtABIMapTypeHead").Type().Underlying().(*gotypes.Struct)
		wantMapSz := 8*ws + 16
		if got := sizes.Sizeof(mapT); got != wantMapSz {
			t.Fatalf("ws=%d: sizeof(rtABIMapTypeHead) = %d, want %d", ws, got, wantMapSz)
		}
		fields := make([]*gotypes.Var, mapT.NumFields())
		for i := range fields {
			fields[i] = mapT.Field(i)
		}
		offs := sizes.Offsetsof(fields)
		if offs[1] != wantHdrSz || offs[2] != wantHdrSz+ws || offs[3] != wantHdrSz+2*ws || offs[4] != wantHdrSz+3*ws {
			t.Fatalf("ws=%d: rtABIMapTypeHead offsets = (%d, %d, %d, %d), want (%d, %d, %d, %d)",
				ws, offs[1], offs[2], offs[3], offs[4], wantHdrSz, wantHdrSz+ws, wantHdrSz+2*ws, wantHdrSz+3*ws)
		}
	}
}

// TestCompatMapHashUsesWyHashAndNoFNV1a ensures Go 1.24, 1.25, 1.26, 1.27, and
// freestanding overlays include hash.go, never regress to byte-at-a-time
// fnv1aHash, and wire memhash/memhash32/memhash64/strhash through wyHash on
// Go 1.24-1.26 and freestanding targets.
func TestCompatMapHashUsesWyHashAndNoFNV1a(t *testing.T) {
	cases := []struct {
		goos, goarch string
		minor        int
		freestanding bool
		compatFile   string
	}{
		{"linux", "amd64", 24, false, "compat_map_go124.go"},
		{"linux", "386", 25, false, "compat_map_go124.go"},
		{"darwin", "arm64", 26, false, "compat_map_go126.go"},
		{"wasip1", "wasm", 27, true, "freestanding.go"},
		{"js", "wasm", 24, true, "freestanding.go"},
	}
	for _, tc := range cases {
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:       &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor:      tc.minor,
			Freestanding: tc.freestanding,
		})
		if err != nil {
			t.Fatalf("Resolve(%s/%s go1.%d): %v", tc.goos, tc.goarch, tc.minor, err)
		}
		var sawHashGo, sawCompat bool
		for _, sf := range ps.Sources {
			src := string(sf.Src)
			if strings.Contains(src, "fnv1aHash") {
				t.Fatalf("%s/%s go1.%d: %s still references fnv1aHash", tc.goos, tc.goarch, tc.minor, sf.Name)
			}
			if sf.Name == "hash.go" {
				sawHashGo = true
				for _, sym := range []string{"func wyHash(", "func wyHash32(", "func wyHash64("} {
					if !strings.Contains(src, sym) {
						t.Fatalf("hash.go missing %q", sym)
					}
				}
			}
			if sf.Name == tc.compatFile {
				sawCompat = true
				for _, call := range []string{"wyHash(", "wyHash32(", "wyHash64("} {
					if !strings.Contains(src, call) {
						t.Fatalf("%s missing %q", sf.Name, call)
					}
				}
			}
		}
		if !sawHashGo || !sawCompat {
			t.Fatalf("%s/%s go1.%d: sawHashGo=%v sawCompat=%v", tc.goos, tc.goarch, tc.minor, sawHashGo, sawCompat)
		}
	}
}

func TestPluginUnixOtherAllNonDarwinUnixTargets(t *testing.T) {
	for _, goos := range []string{"linux", "freebsd", "openbsd", "netbsd", "dragonfly", "android", "aix", "illumos", "solaris", "hurd"} {
		ps, err := overlay.Resolve("plugin", overlay.Config{
			Target:  &target.Spec{GOOS: goos, GOARCH: "amd64"},
			GoMinor: 27,
		})
		if err != nil {
			t.Fatalf("Resolve(plugin, %s): %v", goos, err)
		}
		var names []string
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
		}
		if !slices.Contains(names, "plugin_unix_other.go") || slices.Contains(names, "plugin_darwin.go") {
			t.Fatalf("goos=%s: got plugin files %v, want plugin_unix_other.go without plugin_darwin.go", goos, names)
		}
	}
}

// TestPanicNilErrorCompatVersionGating verifies Go 1.27 vs pre-Go 1.27
// (*PanicNilError).Error() message selection across native and freestanding targets.
func TestPanicNilErrorCompatVersionGating(t *testing.T) {
	cases := []struct {
		goos, goarch string
		minor        int
		freestanding bool
		wantFile     string
		forbidFile   string
		wantMsg      string
	}{
		{"darwin", "arm64", 26, false, "compat_panic_pre127.go", "compat_panic_go127.go", `"panic called with nil argument"`},
		{"linux", "amd64", 27, false, "compat_panic_go127.go", "compat_panic_pre127.go", `"runtime error: panic called with nil argument"`},
		{"wasip1", "wasm", 26, true, "compat_panic_pre127.go", "compat_panic_go127.go", `"panic called with nil argument"`},
		{"wasip1", "wasm", 27, true, "compat_panic_go127.go", "compat_panic_pre127.go", `"runtime error: panic called with nil argument"`},
	}
	for _, tc := range cases {
		ps, err := overlay.Resolve("runtime", overlay.Config{
			Target:       &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor:      tc.minor,
			Freestanding: tc.freestanding,
		})
		if err != nil {
			t.Fatalf("Resolve(%s/%s go1.%d): %v", tc.goos, tc.goarch, tc.minor, err)
		}
		var names []string
		var compatSrc string
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
			if sf.Name == tc.wantFile {
				compatSrc = string(sf.Src)
			}
		}
		if !slices.Contains(names, tc.wantFile) {
			t.Fatalf("%s/%s go1.%d: missing %s in %v", tc.goos, tc.goarch, tc.minor, tc.wantFile, names)
		}
		if slices.Contains(names, tc.forbidFile) {
			t.Fatalf("%s/%s go1.%d: unexpected %s in %v", tc.goos, tc.goarch, tc.minor, tc.forbidFile, names)
		}
		if !strings.Contains(compatSrc, tc.wantMsg) {
			t.Fatalf("%s missing expected message %s:\n%s", tc.wantFile, tc.wantMsg, compatSrc)
		}
	}
}

// TestCallersAndEHDwarfReviewFixes guards against regressions in PR #3411 review
// items for callers.go and eh_dwarf.go:
//  1. No fabricated pc[0] = 1 when !ehBacktraceSupported().
//  2. Caller does not call rtResolveFrame (zero wasted *Func alloc / dladdr).
//  3. Stack bounds output to len(buf) via buf[:0:len(buf)] and avoids hardcoded "goroutine 1".
//  4. Per-PC memoized cache synchronized with internal/runtime/atomic (no racy linear ring).
//  5. No package-global mutable ehBacktraceScratch / ehStopScratch in eh_dwarf.go.
func TestCallersAndEHDwarfReviewFixes(t *testing.T) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	var callersSrc, ehDwarfSrc string
	for _, sf := range ps.Sources {
		switch sf.Name {
		case "callers.go":
			callersSrc = string(sf.Src)
		case "eh_dwarf.go":
			ehDwarfSrc = string(sf.Src)
		}
	}
	if callersSrc == "" || ehDwarfSrc == "" {
		t.Fatalf("missing callers.go (%d) or eh_dwarf.go (%d)", len(callersSrc), len(ehDwarfSrc))
	}
	if strings.Contains(callersSrc, "pc[0] = 1") {
		t.Fatal("callers.go must not fabricate pc[0] = 1 when backtrace is unsupported")
	}
	if !strings.Contains(callersSrc, "buf[:0:len(buf)]") {
		t.Fatal("callers.go Stack must bound output slice capacity to len(buf)")
	}
	if strings.Contains(callersSrc, `"goroutine 1 [running]:`) {
		t.Fatal("callers.go Stack must not hardcode goroutine 1")
	}
	if !strings.Contains(callersSrc, "rtPCCacheLock rtMutex") {
		t.Fatal("callers.go must synchronize PC cache accesses with rtMutex")
	}
	if strings.Contains(callersSrc, "rtPCNext") {
		t.Fatal("callers.go must replace racy linear rtPCNext ring with O(1) memoized PC cache")
	}
	if strings.Contains(ehDwarfSrc, "ehBacktraceScratch") || strings.Contains(ehDwarfSrc, "ehStopScratch") {
		t.Fatal("eh_dwarf.go must not use mutable package-global scratch funcvars")
	}

	// Parse callers.go to verify func Caller does not invoke rtResolveFrame.
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "callers.go", callersSrc, 0)
	if err != nil {
		t.Fatalf("parse callers.go: %v", err)
	}
	foundCaller := false
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "Caller" {
			continue
		}
		foundCaller = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "rtResolveFrame" {
				t.Fatal("runtime.Caller must not call rtResolveFrame (wastes *Func allocation and dladdr)")
			}
			return true
		})
	}
	if !foundCaller {
		t.Fatal("callers.go missing func Caller")
	}
}

// TestCompilerEmittedPanicSymbolsRegisteredInABIContract verifies that every
// runtime.panic* / runtime.rtPanic* symbol emitted by Stage 6 (internal/lower
// and internal/lower/reflectdata) is registered in overlay.CompilerABISymbols()
// and present in both native and freestanding overlays.
func TestCompilerEmittedPanicSymbolsRegisteredInABIContract(t *testing.T) {
	dirs := []string{
		filepath.Join("..", "..", "lower"),
		filepath.Join("..", "..", "lower", "reflectdata"),
	}
	re := regexp.MustCompile(`"runtime\.((?:panic|rtPanic)[A-Za-z0-9_]*)"`)
	emitted := make(map[string]bool)
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
				continue
			}
			data, rerr := os.ReadFile(filepath.Join(dir, ent.Name()))
			if rerr != nil {
				t.Fatalf("ReadFile(%s): %v", ent.Name(), rerr)
			}
			for _, m := range re.FindAllStringSubmatch(string(data), -1) {
				// Exempt only the two non-helper panic-ring data globals listed in gc_roots_runtime_registry.go.
				if ent.Name() == "gc_roots_runtime_registry.go" &&
					(m[1] == "rtPanicRing" || m[1] == "rtPanicOverflowRing") {
					continue
				}
				emitted[m[1]] = true
			}
		}
	}
	if len(emitted) == 0 {
		t.Fatal("expected to discover compiler-emitted runtime.panic* symbols in internal/lower")
	}

	registered := make(map[string]bool)
	for _, sym := range overlay.CompilerABISymbols() {
		registered[sym.Name] = true
	}
	var missing []string
	for name := range emitted {
		if !registered[name] {
			missing = append(missing, "runtime."+name)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Fatalf("compiler-emitted panic symbols missing from CompilerABISymbols(): %v", missing)
	}

	// Verify rtEmptyIfaceType in iface.go embeds full rtABIInterfaceType (not
	// bare rtABIType) so rtTypePkgPath / rtTypeUncommon are always memory-safe.
	ifaceBytes, err := os.ReadFile(filepath.Join("_files", "runtime", "iface.go"))
	if err != nil {
		t.Fatalf("ReadFile(iface.go): %v", err)
	}
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, "iface.go", ifaceBytes, 0)
	if err != nil {
		t.Fatalf("ParseFile(iface.go): %v", err)
	}
	foundEmptyIface := false
	for _, d := range af.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, sp := range gd.Specs {
			vs, ok := sp.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name != "rtEmptyIfaceType" {
					continue
				}
				foundEmptyIface = true
				cl, ok := vs.Values[i].(*ast.CompositeLit)
				st, ok2 := cl.Type.(*ast.StructType)
				if !ok || !ok2 || len(st.Fields.List) == 0 {
					t.Fatal("rtEmptyIfaceType must be a struct literal")
				}
				id, ok := st.Fields.List[0].Type.(*ast.Ident)
				if !ok || id.Name != "rtABIInterfaceType" {
					t.Fatalf("rtEmptyIfaceType first field must be rtABIInterfaceType, got %T", st.Fields.List[0].Type)
				}
			}
		}
	}
	if !foundEmptyIface {
		t.Fatal("missing rtEmptyIfaceType declaration in iface.go")
	}
}

// TestRuntimeMutexSTWAndLockNestingAudit statically audits the pure-Go runtime
// overlay to guard against regressions of the multi-core STW/mutex deadlock,
// nosplit GC-root loss, back-to-back STW exit race, and concurrent timer-poll
// ordering bugs:
//  1. rtMutex.lockSlow never transitions to mCStateIdle or calls rtExitIdleM / gcSTWPark.
//  2. gcSTWPark re-checks gcSTWRequested after publishing mCStateGo (Dekker loop).
//  3. rtPollWait, rtSemaAcquire, rtNotifyWait, chansend, chanrecv, chanrecvGo,
//     selectgo, and rtTimerHeapPushLocked never call coroPoolAlloc, acquireSudog,
//     or rtAllocZeroed while holding an rtMutex.
//  4. rtTimersPoll serializes multi-M firing with rtTimersRunning and rtTimerCount
//     accounts for in-flight callbacks.
func TestRuntimeMutexSTWAndLockNestingAudit(t *testing.T) {
	ps, err := overlay.Resolve("runtime", overlay.Config{
		Target:  &target.Spec{GOOS: "darwin", GOARCH: "arm64"},
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	byName := make(map[string]string, len(ps.Sources))
	for _, sf := range ps.Sources {
		byName[sf.Name] = string(sf.Src)
	}

	parseFunc := func(fileName, funcName string) *ast.FuncDecl {
		t.Helper()
		src := byName[fileName]
		if src == "" {
			t.Fatalf("missing overlay source %s", fileName)
		}
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, fileName, src, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", fileName, perr)
		}
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == funcName {
				return fn
			}
		}
		t.Fatalf("%s missing func %s", fileName, funcName)
		return nil
	}

	// 1. rtMutex.lockSlow must never enter mCStateIdle or park for STW.
	lockSlow := parseFunc("atomic.go", "lockSlow")
	ast.Inspect(lockSlow.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			switch id.Name {
			case "mCStateIdle", "rtExitIdleM", "gcSTWPark", "gcSTWCheck":
				t.Fatalf("atomic.go:lockSlow must not reference %s (deadlocks co-waiters with STW and exposes nosplit roots)", id.Name)
			}
		}
		return true
	})

	// 2. gcSTWPark must publish mCStateGo inside an outer Dekker re-check loop.
	stwPark := parseFunc("gc_stw.go", "gcSTWPark")
	hasOuterDekker := false
	for _, st := range stwPark.Body.List {
		fl, ok := st.(*ast.ForStmt)
		if !ok || fl.Cond != nil {
			continue
		}
		var sawGo, sawCheckAfterGo bool
		for _, inner := range fl.Body.List {
			ast.Inspect(inner, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				if id.Name == "mCStateGo" {
					sawGo = true
				} else if sawGo && id.Name == "gcSTWRequested" {
					sawCheckAfterGo = true
				}
				return true
			})
		}
		if sawGo && sawCheckAfterGo {
			hasOuterDekker = true
		}
	}
	if !hasOuterDekker {
		t.Fatal("gc_stw.go:gcSTWPark missing Dekker re-check of gcSTWRequested after mCStateGo")
	}

	// 3. Forbidden nested lock/alloc calls inside rtMutex critical sections.
	forbiddenCalls := map[string]bool{
		"coroPoolAlloc":                    true,
		"acquireSudog":                     true,
		"rtAllocZeroed":                    true,
		"osAllocPages":                     true,
		"osFreePages":                      true,
		"selectAcquireScratch":             true,
		"selectReleaseScratch":             true,
		"selectAcquireExtra":               true,
		"selectReleaseExtraOS":             true,
		"rtInvokeSelectReleaseExtraOSHook": true,
		"selectReleaseExtraManaged":        true,
	}
	callName := func(expr ast.Expr) string {
		switch x := expr.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.SelectorExpr:
			return x.Sel.Name
		}
		return ""
	}
	checkLockNesting := func(file, fn string, stmts []ast.Stmt, initHeld int) []string {
		var errs []string
		var walk func(stmts []ast.Stmt, held int) int
		walk = func(stmts []ast.Stmt, held int) int {
			for _, st := range stmts {
				switch s := st.(type) {
				case *ast.ExprStmt:
					if ce, ok := s.X.(*ast.CallExpr); ok {
						switch callName(ce.Fun) {
						case "lock", "lockWithM", "lockForPushWithM", "chanLockRaw", "chanLockM", "selectLockOrderM":
							held++
							continue
						case "unlock", "unlockWithM", "selectUnlockOrder", "chanUnlockRaw", "chanUnlockM", "selectUnlockOrderM":
							if held > 0 {
								held--
							}
							continue
						}
					}
				case *ast.IfStmt:
					before := held
					if held > 0 {
						ast.Inspect(s.Cond, func(n ast.Node) bool {
							if ce, ok := n.(*ast.CallExpr); ok && forbiddenCalls[callName(ce.Fun)] {
								errs = append(errs, file+":"+fn+" calls "+callName(ce.Fun)+" while holding rtMutex")
							}
							return true
						})
					}
					bodyHeld := walk(s.Body.List, before)
					if s.Else != nil {
						if eb, ok := s.Else.(*ast.BlockStmt); ok {
							walk(eb.List, before)
						} else if ei, ok := s.Else.(*ast.IfStmt); ok {
							walk([]ast.Stmt{ei}, before)
						}
					}
					// If body ends with return, fallthrough inherits lock depth before if.
					if len(s.Body.List) > 0 {
						if _, isRet := s.Body.List[len(s.Body.List)-1].(*ast.ReturnStmt); isRet {
							held = before
							continue
						}
					}
					held = bodyHeld
					continue
				case *ast.ForStmt:
					walk(s.Body.List, held)
					continue
				}
				if held > 0 {
					ast.Inspect(st, func(n ast.Node) bool {
						if ce, ok := n.(*ast.CallExpr); ok && forbiddenCalls[callName(ce.Fun)] {
							errs = append(errs, file+":"+fn+" calls "+callName(ce.Fun)+" while holding rtMutex")
						}
						return true
					})
				}
			}
			return held
		}
		walk(stmts, initHeld)
		return errs
	}

	for _, tc := range []struct {
		file, fn string
		initHeld int
	}{
		{"netpoll.go", "rtPollWait", 0},
		{"sync_sema.go", "rtSemaAcquire", 0},
		{"sync_sema.go", "rtNotifyWait", 0},
		{"timer_heap.go", "lockForPushWithM", 0},
		{"timer_heap.go", "growHeapForPushSlow", 1},
		{"timer_heap.go", "addHeapLocked", 1},
		{"timer_api.go", "rtTimerPushNew", 0},
		{"timer_api.go", "rtTimerStop", 0},
		{"timer_api.go", "rtTimerReset", 0},
		{"timer_poll.go", "rtSleepNs", 0},
		{"chan_sync_time.go", "chansend", 0},
		{"chan_sync_time.go", "chanrecv", 0},
		{"chan_sync_time.go", "chanrecvGo", 0},
		{"select.go", "selectgo", 0},
		{"select.go", "selectgoSmall", 0},
		{"select.go", "selectCleanup", 0},
		{"select.go", "leafSelectResume", 0},
		{"select.go", "selectTrySendHinted", 0},
		{"select.go", "selectTryRecvHinted", 0},
		{"select_slow.go", "selectgoLarge", 0},
		{"select_slow.go", "selectDefaultLockedSmall", 0},
		{"select_slow.go", "selectDefaultLockedLarge", 0},
		{"select_slow.go", "selectPass2aSmallReady", 1},
		{"select_slow.go", "selectTryLockedOrder", 1},
		{"select_slow.go", "selectCleanupExtra", 0},
		{"select_slow.go", "selectTrySendSlow", 1},
		{"select_slow.go", "selectTryRecvSlow", 1},
		{"select_slow.go", "selectTryCaseNoPanic", 0},
	} {
		fn := parseFunc(tc.file, tc.fn)
		for _, errMsg := range checkLockNesting(tc.file, tc.fn, fn.Body.List, tc.initHeld) {
			t.Error(errMsg)
		}
	}

	// Negative mutants: verify inserting coroPoolAlloc under chanLockRaw or
	// selectLockOrderM is caught by checkLockNesting.
	for _, mut := range []struct{ name, src string }{
		{"chanLockRaw_coroPoolAlloc", "package runtime\nfunc f() { chanLockRaw(ch); coroPoolAlloc(8); chanUnlockRaw(ch) }\n"},
		{"selectLockOrderM_coroPoolAlloc", "package runtime\nfunc f() { selectLockOrderM(p, n, mp); coroPoolAlloc(8); selectUnlockOrderM(p, n, mp) }\n"},
	} {
		mf, err := parser.ParseFile(token.NewFileSet(), mut.name+".go", mut.src, 0)
		if err != nil {
			t.Fatalf("parse mutant %s: %v", mut.name, err)
		}
		mfn := mf.Decls[0].(*ast.FuncDecl)
		if got := checkLockNesting(mut.name, "f", mfn.Body.List, 0); len(got) == 0 {
			t.Fatalf("lock-nesting audit mutant %s was NOT caught", mut.name)
		}
	}

	// 4. Multi-M timer poll in-flight firing count accounting.
	for _, fnName := range []string{"rtTimersPoll", "rtTimerCount"} {
		fn := parseFunc("timer_poll.go", fnName)
		found := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "rtTimersRunning" {
				found = true
			}
			return true
		})
		if !found {
			t.Fatalf("timer_poll.go:%s must reference rtTimersRunning to account for in-flight timer callbacks", fnName)
		}
	}

	// 5. RCsc Dekker loads: STW handshake functions must use rtAtomicLoadSeq32
	// (LDAR on ARM64) instead of rtAtomicLoad32 (LDAPR, which permits STLR->LDAPR
	// Store-Load reordering on ARMv8.3-A / Apple Silicon).
	for _, tc := range []struct{ file, fn string }{
		{"gc_stw.go", "gcStopTheWorld"},
		{"gc_stw.go", "gcSTWPark"},
		{"sched.go", "exitsyscall"},
		{"sched_m.go", "rtExitIdleM"},
	} {
		fn := parseFunc(tc.file, tc.fn)
		foundSeq := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "rtAtomicLoadSeq32" {
				foundSeq = true
			}
			return true
		})
		if !foundSeq {
			t.Fatalf("%s:%s must use rtAtomicLoadSeq32 for RCsc Dekker ordering against STW", tc.file, tc.fn)
		}
	}

	// 6. //go:nosplit rtStepGResume (with defer ehCatchGoexit) must have zero
	// return results so Go SSA never heap-allocates an unrooted return cell.
	stepRes := parseFunc("sched_step.go", "rtStepGResume")
	if stepRes.Type.Results != nil && len(stepRes.Type.Results.List) > 0 {
		t.Fatalf("sched_step.go:rtStepGResume must not declare return values alongside defer (causes unrooted gcAllocNoScan under //go:nosplit)")
	}

	// 7. rtMainWaitFlag must anchor done on mp.mainWaitRoot and gcScanOneM must scan it.
	for _, tc := range []struct{ file, fn string }{
		{"sched_main.go", "rtMainWaitFlag"},
		{"gc_stw.go", "gcScanOneM"},
	} {
		fn := parseFunc(tc.file, tc.fn)
		foundRoot := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == "mainWaitRoot" {
				foundRoot = true
			}
			return true
		})
		if !foundRoot {
			t.Fatalf("%s:%s must maintain/scan mp.mainWaitRoot to keep non-suspendable waiters rooted across STW GC", tc.file, tc.fn)
		}
	}

	// 8. rtCommitParkedG must store gp.status = gWaiting before rtAtomicCas32(parkState).
	commitG := parseFunc("sched_step.go", "rtCommitParkedG")
	var waitingPos, casPos token.Pos
	ast.Inspect(commitG.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if id.Name == "gWaiting" {
				waitingPos = id.Pos()
			} else if id.Name == "rtAtomicCas32" && casPos == 0 {
				casPos = id.Pos()
			}
		}
		return true
	})
	if waitingPos == 0 || casPos == 0 || waitingPos > casPos {
		t.Fatalf("sched_step.go:rtCommitParkedG must set gp.status = gWaiting before rtAtomicCas32 to gParkWaiting")
	}

	// 9. Mutex spin hooks must stay strictly in userspace (zero OS yield/sysconf
	//    syscalls), rtNumCPU must read cached rtNumCPUVal, and rtSemaRelease must
	//    use RCsc SeqCst load on nwait before skipping the bucket lock.
	forbiddenSpinCalls := map[string]bool{
		"osYield": true, "osNumCPU": true, "osFutexWait": true, "osFutexWake": true,
		"darwinSysconf": true, "darwinSchedYield": true, "rawSyscall5": true,
		"winSwitchToThread": true, "winGetSystemInfo": true,
	}
	for _, tc := range []struct{ file, fn string }{
		{"stdlib_hooks.go", "internalSyncCanSpin"},
		{"stdlib_hooks.go", "syncCanSpin"},
		{"stdlib_hooks.go", "internalSyncDoSpin"},
		{"stdlib_hooks.go", "syncDoSpin"},
		{"sync_sema.go", "rtSyncCanSpin"},
		{"sync_sema.go", "rtSyncDoSpin"},
		{"sched_procs.go", "rtNumCPU"},
	} {
		fn := parseFunc(tc.file, tc.fn)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if ce, ok := n.(*ast.CallExpr); ok {
				if name := callName(ce.Fun); forbiddenSpinCalls[name] {
					t.Errorf("%s:%s must not call OS primitive %s on hot spin/NumCPU path", tc.file, tc.fn, name)
				}
			}
			return true
		})
	}
	semaRel := parseFunc("sync_sema.go", "rtSemaRelease")
	foundSeqNwait := false
	ast.Inspect(semaRel.Body, func(n ast.Node) bool {
		if ce, ok := n.(*ast.CallExpr); ok && callName(ce.Fun) == "rtAtomicLoadSeq32" {
			foundSeqNwait = true
		}
		return true
	})
	if !foundSeqNwait {
		t.Fatal("sync_sema.go:rtSemaRelease must use rtAtomicLoadSeq32(&lst.nwait) for RCsc Dekker ordering")
	}
}
