package overlay_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

func hostTarget() *target.Spec {
	return &target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}
}

func TestOverlaidPackagesAndGoVersionFloor(t *testing.T) {
	for _, pkg := range []string{"runtime", "plugin", "runtime/cgo"} {
		if !overlay.IsOverlaid(pkg) {
			t.Fatalf("expected IsOverlaid(%q) = true", pkg)
		}
	}
	for _, pkg := range []string{"fmt", "sync", "os", "net/http", "internal/runtime/maps"} {
		if overlay.IsOverlaid(pkg) {
			t.Fatalf("expected IsOverlaid(%q) = false", pkg)
		}
		if _, err := overlay.Resolve(pkg, overlay.Config{Target: hostTarget(), GoMinor: 27}); err == nil {
			t.Fatalf("expected Resolve(%q) to fail for non-overlaid package", pkg)
		}
	}

	// Pre-1.24 Go versions must be rejected cleanly.
	for _, bad := range []overlay.Config{
		{Target: hostTarget(), GoMinor: 22},
		{Target: hostTarget(), GoMinor: 23},
		{Target: hostTarget(), GoVersion: "go1.23.9"},
	} {
		if _, err := overlay.Resolve("runtime", bad); err == nil {
			t.Fatalf("expected error for pre-1.24 config %+v", bad)
		}
	}

	// Deterministic hashing across repeated calls and distinct hashes across versions.
	p24a, err := overlay.Resolve("runtime", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 24})
	if err != nil {
		t.Fatalf("Resolve go1.24: %v", err)
	}
	p24b, err := overlay.Resolve("runtime", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 24})
	if err != nil {
		t.Fatalf("Resolve go1.24 repeat: %v", err)
	}
	if p24a.Hash == ([32]byte{}) || p24a.Hash != p24b.Hash {
		t.Fatalf("expected stable non-zero hash: %x vs %x", p24a.Hash, p24b.Hash)
	}
	p27, err := overlay.Resolve("runtime", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 27})
	if err != nil {
		t.Fatalf("Resolve go1.27: %v", err)
	}
	if p24a.Hash == p27.Hash {
		t.Fatal("expected distinct hashes for go1.24 vs go1.27 runtime overlays")
	}
}

func TestVersionTagSelectionMatrixAndSyntax(t *testing.T) {
	type check struct {
		goos, goarch string
		minor        int
		wantFiles    []string
		forbidFiles  []string
		wantReused   []string
		freestanding bool
	}
	cases := []check{
		{
			goos: "darwin", goarch: "arm64", minor: 24,
			wantFiles:   []string{"target_consts.go", "core.go", "abi_compiler.go", "map_swiss.go", "stdlib_hooks.go", "compat_map_go124.go", "compat_map_keyerr_go124.go", "compat_sync_go124.go", "compat_utf8_pre127.go", "compat_syscall_pre126.go"},
			forbidFiles: []string{"freestanding.go", "compat_map_go126.go", "compat_map_go127.go", "compat_sync_go125.go", "compat_utf8_go127.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go", "alg.go", "hash64.go"},
		},
		{
			goos: "linux", goarch: "386", minor: 25,
			wantFiles:   []string{"compat_map_go124.go", "compat_sync_go125.go", "compat_utf8_pre127.go"},
			forbidFiles: []string{"compat_map_keyerr_go124.go", "compat_sync_go124.go", "compat_syscall_pre126.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go", "alg.go", "hash32.go"},
		},
		{
			goos: "darwin", goarch: "arm64", minor: 26,
			wantFiles:   []string{"compat_map_go126.go", "compat_sync_go125.go", "compat_utf8_pre127.go"},
			forbidFiles: []string{"compat_map_go124.go", "compat_map_go127.go", "compat_syscall_pre126.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go", "alg.go", "hash64.go"},
		},
		{
			goos: "linux", goarch: "amd64", minor: 27,
			wantFiles:   []string{"compat_map_go127.go", "compat_sync_go125.go", "compat_utf8_go127.go"},
			forbidFiles: []string{"compat_map_go124.go", "compat_map_go126.go", "compat_utf8_pre127.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go", "alg.go"},
		},
		{
			goos: "windows", goarch: "amd64", minor: 27,
			wantFiles:   []string{"core.go", "abi_compiler.go", "compat_map_go127.go", "compat_sync_go125.go", "compat_utf8_go127.go"},
			forbidFiles: []string{"freestanding.go", "compat_syscall_pre126.go"},
			wantReused:  []string{"complex.go", "float.go", "utf8.go", "alg.go"},
		},
		{
			goos: "wasip1", goarch: "wasm", minor: 27,
			wantFiles:    []string{"target_consts.go", "freestanding.go"},
			forbidFiles:  []string{"core.go", "map_swiss.go", "stdlib_hooks.go"},
			freestanding: true,
		},
		{
			goos: "js", goarch: "wasm", minor: 24,
			wantFiles:    []string{"target_consts.go", "freestanding.go"},
			forbidFiles:  []string{"core.go", "map_swiss.go"},
			freestanding: true,
		},
	}

	for _, tc := range cases {
		cfg := overlay.Config{
			Target:  &target.Spec{GOOS: tc.goos, GOARCH: tc.goarch},
			GoMinor: tc.minor,
		}
		ps, err := overlay.Resolve("runtime", cfg)
		if err != nil {
			t.Fatalf("Resolve(%s/%s go1.%d): %v", tc.goos, tc.goarch, tc.minor, err)
		}
		if ps.Freestanding != tc.freestanding {
			t.Fatalf("%s/%s go1.%d: Freestanding=%v, want %v", tc.goos, tc.goarch, tc.minor, ps.Freestanding, tc.freestanding)
		}

		names := make([]string, 0, len(ps.Sources))
		fset := token.NewFileSet()
		seenFuncs := make(map[string]string)
		for _, sf := range ps.Sources {
			names = append(names, sf.Name)
			file, perr := parser.ParseFile(fset, sf.Name, sf.Src, parser.ParseComments)
			if perr != nil {
				t.Fatalf("parse %s (%s/%s go1.%d): %v", sf.Name, tc.goos, tc.goarch, tc.minor, perr)
			}
			if file.Name.Name != "runtime" {
				t.Fatalf("%s: package = %q, want runtime", sf.Name, file.Name.Name)
			}
			for _, d := range file.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || fn.Name.Name == "init" || fn.Name.Name == "_" {
					continue
				}
				if prev, dup := seenFuncs[fn.Name.Name]; dup {
					t.Fatalf("%s/%s go1.%d: duplicate func %s in %s and %s", tc.goos, tc.goarch, tc.minor, fn.Name.Name, prev, sf.Name)
				}
				seenFuncs[fn.Name.Name] = sf.Name
			}
		}

		for _, w := range tc.wantFiles {
			if !slices.Contains(names, w) {
				t.Fatalf("%s/%s go1.%d: missing expected file %q (got %v)", tc.goos, tc.goarch, tc.minor, w, names)
			}
		}
		for _, f := range tc.forbidFiles {
			if slices.Contains(names, f) {
				t.Fatalf("%s/%s go1.%d: unexpected forbidden file %q", tc.goos, tc.goarch, tc.minor, f)
			}
		}
		if !slices.Equal(ps.ReusedGOROOT, tc.wantReused) {
			t.Fatalf("%s/%s go1.%d: ReusedGOROOT=%v, want %v", tc.goos, tc.goarch, tc.minor, ps.ReusedGOROOT, tc.wantReused)
		}
	}

	// Verify plugin and runtime/cgo overlays parse cleanly as well.
	for _, pkg := range []string{"plugin", "runtime/cgo"} {
		ps, err := overlay.Resolve(pkg, overlay.Config{Target: hostTarget(), GoMinor: 27})
		if err != nil {
			t.Fatalf("Resolve(%q): %v", pkg, err)
		}
		if len(ps.Sources) != 1 {
			t.Fatalf("Resolve(%q): expected 1 file, got %d", pkg, len(ps.Sources))
		}
		fset := token.NewFileSet()
		if _, err := parser.ParseFile(fset, ps.Sources[0].Name, ps.Sources[0].Src, parser.ParseComments); err != nil {
			t.Fatalf("parse %s: %v", pkg, err)
		}
	}
}

func TestAuditLinknamesAgainstHostGOROOT(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}

	// Native targets against live host GOROOT (1.24+).
	for _, spec := range []*target.Spec{
		{GOOS: "darwin", GOARCH: "arm64"},
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "windows", GOARCH: "amd64"},
	} {
		rep, err := overlay.AuditLinknames(overlay.Config{
			Target: spec,
			GOROOT: goroot,
		})
		if err != nil {
			t.Fatalf("AuditLinknames(%s/%s): %v", spec.GOOS, spec.GOARCH, err)
		}
		if rep.CompilerABITotal < 65 {
			t.Fatalf("unexpectedly small CompilerABITotal=%d", rep.CompilerABITotal)
		}
		if len(rep.MissingCompilerABI) > 0 {
			t.Fatalf("%s/%s missing compiler ABI symbols: %v", spec.GOOS, spec.GOARCH, rep.MissingCompilerABI)
		}
		if len(rep.MissingCoreStdlibPushes) > 0 {
			t.Fatalf("%s/%s missing core stdlib push hooks: %v", spec.GOOS, spec.GOARCH, rep.MissingCoreStdlibPushes)
		}
		if len(rep.MissingRuntimePulls) > 0 {
			t.Fatalf("%s/%s missing GOROOT runtime.* pulls: %+v", spec.GOOS, spec.GOARCH, rep.MissingRuntimePulls)
		}
		if len(rep.GOROOTRuntimePulls) == 0 {
			t.Fatalf("%s/%s expected non-zero GOROOT runtime pulls discovered", spec.GOOS, spec.GOARCH)
		}
		t.Logf("%s/%s (go1.%d): compilerABI=%d/0 missing, corePushes=%d, gorootPulls=%d (0 missing, %d optional), gorootPushes=%d",
			spec.GOOS, spec.GOARCH, rep.GoMinor,
			rep.CompilerABITotal, len(rep.OverlayPushes),
			len(rep.GOROOTRuntimePulls), len(rep.OptionalRuntimePulls), len(rep.GOROOTRuntimePushes))
	}

	// Freestanding Wasm target must cover 100% of compiler ABI symbols.
	wasmRep, err := overlay.AuditLinknames(overlay.Config{
		Target:  &target.Spec{GOOS: "wasip1", GOARCH: "wasm"},
		GoMinor: 27,
	})
	if err != nil {
		t.Fatalf("AuditLinknames(wasip1/wasm): %v", err)
	}
	if len(wasmRep.MissingCompilerABI) > 0 {
		t.Fatalf("wasip1/wasm freestanding missing compiler ABI symbols: %v", wasmRep.MissingCompilerABI)
	}
}

func TestAuditLinknamesDetectsMissingPullInSyntheticGOROOT(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "VERSION"), []byte("go1.27.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Populate minimal reused pure-Go runtime files.
	rtDir := filepath.Join(tmp, "src", "runtime")
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"complex.go", "float.go", "alg.go"} {
		if err := os.WriteFile(filepath.Join(rtDir, f), []byte("package runtime\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(rtDir, "utf8.go"), []byte("package runtime\nfunc decoderune(s string, k uint) (rune, uint) { return 0, k }\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a synthetic stdlib package pulling an unimplemented runtime symbol.
	fakePkg := filepath.Join(tmp, "src", "fake", "futurepkg")
	if err := os.MkdirAll(fakePkg, 0o755); err != nil {
		t.Fatal(err)
	}
	src := `package futurepkg

import _ "unsafe"

//go:linkname futureHook runtime.go128FutureHook
func futureHook() int
`
	if err := os.WriteFile(filepath.Join(fakePkg, "hook.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := overlay.AuditLinknames(overlay.Config{
		Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"},
		GOROOT: tmp,
	})
	if err != nil {
		t.Fatalf("AuditLinknames(synthetic): %v", err)
	}
	if len(rep.MissingRuntimePulls) != 1 || rep.MissingRuntimePulls[0].Target != "runtime.go128FutureHook" {
		t.Fatalf("expected auditor to catch runtime.go128FutureHook, got %+v", rep.MissingRuntimePulls)
	}
}

func TestBuildOverlayMap(t *testing.T) {
	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}

	ov, err := overlay.BuildOverlayMap(overlay.Config{
		Target: hostTarget(),
		GOROOT: goroot,
	})
	if err != nil {
		t.Fatalf("BuildOverlayMap: %v", err)
	}

	// Non-reused GOROOT runtime/plugin/runtime_cgo files must be deleted (nil bytes).
	procPath := filepath.Join(goroot, "src", "runtime", "proc.go")
	if body, exists := ov[procPath]; !exists || body != nil {
		t.Fatalf("expected %s to be marked deleted (nil) in overlay map, exists=%v len=%d", procPath, exists, len(body))
	}
	cgoPath := filepath.Join(goroot, "src", "runtime", "cgo", "cgo.go")
	if body, exists := ov[cgoPath]; !exists || body != nil {
		t.Fatalf("expected %s to be marked deleted (nil) in overlay map, exists=%v", cgoPath, exists)
	}

	// Reused pure-Go GOROOT files must NOT be deleted.
	for _, keep := range []string{"complex.go", "float.go", "utf8.go", "alg.go"} {
		keepPath := filepath.Join(goroot, "src", "runtime", keep)
		if _, exists := ov[keepPath]; exists {
			t.Fatalf("reused pure-Go GOROOT file %s must not be overwritten or deleted", keepPath)
		}
	}

	// Every virtual overlay file must parse cleanly and have //go:build stripped.
	fset := token.NewFileSet()
	materialized := 0
	for p, body := range ov {
		if body == nil {
			continue
		}
		materialized++
		if strings.Contains(string(body), "//go:build ") {
			t.Fatalf("virtual overlay file %s still contains //go:build directive", p)
		}
		if _, err := parser.ParseFile(fset, p, body, parser.ParseComments); err != nil {
			t.Fatalf("virtual overlay file %s failed to parse: %v", p, err)
		}
	}
	if materialized < 8 {
		t.Fatalf("expected at least 8 materialized overlay files across 3 packages, got %d", materialized)
	}
}
