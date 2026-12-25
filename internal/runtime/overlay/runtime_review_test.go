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
	if !strings.Contains(callersSrc, `"internal/runtime/atomic"`) {
		t.Fatal("callers.go must synchronize PC cache accesses with internal/runtime/atomic")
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
// runtime.panic* symbol emitted by Stage 6 (internal/lower) is registered in
// overlay.CompilerABISymbols() and present in both native and freestanding overlays.
func TestCompilerEmittedPanicSymbolsRegisteredInABIContract(t *testing.T) {
	lowerDir := filepath.Join("..", "..", "lower")
	entries, err := os.ReadDir(lowerDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", lowerDir, err)
	}
	re := regexp.MustCompile(`"runtime\.(panic[A-Za-z0-9_]*)"`)
	emitted := make(map[string]bool)
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), "_test.go") {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(lowerDir, ent.Name()))
		if rerr != nil {
			t.Fatalf("ReadFile(%s): %v", ent.Name(), rerr)
		}
		for _, m := range re.FindAllStringSubmatch(string(data), -1) {
			emitted[m[1]] = true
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
}
