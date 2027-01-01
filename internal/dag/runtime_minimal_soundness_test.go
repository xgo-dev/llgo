package dag

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestMinimalIORuntimeSelfContainedAllTargets(t *testing.T) {
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("toolchain.ResolveGo: %v", err)
	}
	targets := []struct {
		goos   string
		goarch string
	}{
		{"darwin", "arm64"},
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"windows", "amd64"},
		{"wasip1", "wasm"},
	}

	d := &Driver{}
	for _, tc := range targets {
		for _, includeFloat := range []bool{false, true} {
			name := tc.goos + "_" + tc.goarch
			if includeFloat {
				name += "_float"
			}
			t.Run(name, func(t *testing.T) {
				spec, err := target.Resolve(tc.goos, tc.goarch, "")
				if err != nil {
					t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
				}
				if !overlay.SupportsMinimalIO(spec) {
					t.Fatalf("expected SupportsMinimalIO=true for %s/%s", tc.goos, tc.goarch)
				}
				gcProf, _, err := parseGCProfile("", spec)
				if err != nil {
					t.Fatalf("parseGCProfile: %v", err)
				}
				coroMode, err := parseCoroMode("", spec)
				if err != nil {
					t.Fatalf("parseCoroMode: %v", err)
				}
				ovCfg, err := buildOverlayConfig(
					spec, goTC, gcProfileOverlayTag(gcProf), coroMode.String(),
					false, true, nil,
				)
				if err != nil {
					t.Fatalf("buildOverlayConfig: %v", err)
				}
				ps, err := overlay.ResolveMinimalIO(ovCfg, includeFloat)
				if err != nil {
					t.Fatalf("ResolveMinimalIO: %v", err)
				}
				cgu, err := d.buildRuntimeUnitCGUWithMode(
					t.Context(), ps, spec, goTC, nil, build.Config{OptLevel: build.OptO2},
					gcProf, coroMode, backend.Options{Target: spec, OptLevel: backend.OptO2}, true, includeFloat,
				)
				if err != nil {
					t.Fatalf("buildRuntimeUnitCGUWithMode: %v", err)
				}

				defined := make(map[string]bool, len(cgu.Funcs)+len(cgu.Globals))
				for _, fn := range cgu.Funcs {
					if fn != nil && fn.NumBlocks() > 0 {
						defined[fn.Spec.Sym] = true
					}
				}
				for i := range cgu.Globals {
					if !cgu.Globals[i].ExternDecl {
						defined[cgu.Globals[i].Sym] = true
					}
				}

				allowedExtern := func(sym string) bool {
					switch sym {
					case "write", "_exit", "GetStdHandle", "WriteFile", "ExitProcess", "internal/abi.NoEscape":
						return true
					}
					return strings.HasPrefix(sym, "C.") ||
						strings.HasPrefix(sym, "stdcall.") ||
						strings.HasPrefix(sym, "llgointernal.") ||
						strings.HasPrefix(sym, "wasi_snapshot_preview1.") ||
						strings.HasPrefix(sym, "llvm.")
				}

				var bad []string
				for _, fn := range cgu.Funcs {
					if fn == nil || fn.NumBlocks() == 0 {
						continue
					}
					for bi := range fn.NumBlocks() {
						b := fn.BlockAt(bi)
						for vi := range b.NumValues() {
							v := b.Value(vi)
							switch v.Op {
							case lir.OpCall, lir.OpSymAddr, lir.OpLandingPad:
								sym := v.AuxSym
								if sym == "" || defined[sym] || allowedExtern(sym) {
									continue
								}
								bad = append(bad, fn.Spec.Sym+" -> "+sym)
							}
						}
					}
				}
				for i := range cgu.Globals {
					g := &cgu.Globals[i]
					if g.ExternDecl {
						continue
					}
					for _, rel := range g.Relocs {
						if rel.Sym == "" || defined[rel.Sym] || allowedExtern(rel.Sym) {
							continue
						}
						bad = append(bad, "global "+g.Sym+" -> "+rel.Sym)
					}
				}
				if len(bad) > 0 {
					t.Fatalf("minimal IO runtime CGU for %s has forbidden external references:\n  %s",
						name, strings.Join(bad, "\n  "))
				}
			})
		}
	}
}

func requireHostClangBackend(t *testing.T) (*target.Spec, *llvm.Backend) {
	t.Helper()
	if runtime.GOARCH == "wasm" {
		t.Skip("native compile-link-run tests skipped under wasm")
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX native E2E harness skipped on windows")
	}
	spec, err := target.Resolve("", "", "")
	if err != nil {
		t.Fatalf("target.Resolve host: %v", err)
	}
	be, err := llvm.New(llvm.Config{CacheDir: SharedTestCacheDir()})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	if be.ClangPath() == "" {
		_ = be.Close()
		t.Skip("clang not found on PATH")
	}
	t.Cleanup(func() { _ = be.Close() })
	return spec, be
}

// TestMinimalRuntimeCrossBuildCacheSoundnessE2E verifies that a single shared
// cache transitions cleanly across every freestanding runtime tier:
//
//	none -> minimal_io -> minimal_io_float -> full -> cached minimal_io revert
//
// without stale objects, missing symbols, or broken L4 link hits.
func TestMinimalRuntimeCrossBuildCacheSoundnessE2E(t *testing.T) {
	spec, be := requireHostClangBackend(t)

	cacheDir := filepath.Join(t.TempDir(), "cache")
	modDir := t.TempDir()
	outBin := filepath.Join(t.TempDir(), "app")
	writeUnitFile(t, modDir, "go.mod", "module example.com/rtcache\n\ngo 1.24\n")

	drv, err := NewDriver(DriverConfig{
		Backend:   be,
		CacheDir:  cacheDir,
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	buildAndRun := func(step, src, wantMode, wantSubstr string, wantRelinked bool) {
		t.Helper()
		writeUnitFile(t, modDir, "main.go", src)
		tracePath := filepath.Join(t.TempDir(), step+".trace.json")
		_, m, err := drv.BuildWithMetrics(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OptLevel:   build.OptO2,
			OutputPath: outBin,
			DebugTrace: tracePath,
			Jobs:       4,
		}, ".")
		if err != nil {
			t.Fatalf("step %s build failed: %v", step, err)
		}
		rtInfo := readRuntimeUnitTrace(t, tracePath)
		if rtInfo.mode != wantMode {
			t.Fatalf("step %s runtime_unit mode = %q, want %q", step, rtInfo.mode, wantMode)
		}
		if m.Relinked != wantRelinked {
			t.Fatalf("step %s Relinked = %v, want %v", step, m.Relinked, wantRelinked)
		}
		out, err := exec.Command(outBin).CombinedOutput()
		if err != nil {
			t.Fatalf("step %s exec failed: %v\n%s", step, err, out)
		}
		if wantSubstr == "" {
			if len(out) != 0 {
				t.Fatalf("step %s output = %q, want empty", step, string(out))
			}
		} else if !strings.Contains(string(out), wantSubstr) {
			t.Fatalf("step %s output = %q, want substring %q", step, string(out), wantSubstr)
		}
	}

	buildAndRun("1_empty", "package main\n\nfunc main() {}\n", "none", "", true)
	buildAndRun("2_min_io", "package main\n\nfunc main() {\n\tprintln(\"hello\", 42)\n}\n", "minimal_io", "hello 42", true)
	buildAndRun("3_min_io_float", "package main\n\nfunc main() {\n\tprintln(\"pi\", 1.5)\n}\n", "minimal_io_float", "pi 1.5", true)
	buildAndRun("4_full_alloc", "package main\n\nfunc main() {\n\ts := make([]int, 4)\n\ts[0] = 99\n\tprintln(\"slice\", s[0], len(s))\n}\n", "full", "slice 99 4", true)
	buildAndRun("5_revert_min_io_l4_hit", "package main\n\nfunc main() {\n\tprintln(\"hello\", 42)\n}\n", "minimal_io", "hello 42", false)
}

// TestSpeculativeMemProfileDirectCallSoundnessE2E verifies that a program
// calling runtime.MemProfile directly (without importing runtime/pprof) cleanly
// falls back from the speculative pruned runtime overlay to the full MemProfile
// overlay and executes accurately.
func TestSpeculativeMemProfileDirectCallSoundnessE2E(t *testing.T) {
	spec, be := requireHostClangBackend(t)

	modDir := t.TempDir()
	outBin := filepath.Join(t.TempDir(), "mprof_direct")
	writeUnitFile(t, modDir, "go.mod", "module example.com/mprofdirect\n\ngo 1.24\n")
	writeUnitFile(t, modDir, "main.go", `package main

import "runtime"

var sink []byte

func main() {
	runtime.MemProfileRate = 1
	sink = make([]byte, 4096)
	sink[0] = 7
	n, _ := runtime.MemProfile(nil, true)
	println("mprof-records:", n, sink[0])
}
`)

	drv, err := NewDriver(DriverConfig{
		Backend:   be,
		CacheDir:  filepath.Join(t.TempDir(), "cache"),
		ClangPath: be.ClangPath(),
	})
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	defer drv.Close()

	_, _, err = drv.BuildWithMetrics(context.Background(), build.Config{
		Dir:        modDir,
		Target:     spec,
		OptLevel:   build.OptO2,
		OutputPath: outBin,
		Jobs:       4,
	}, ".")
	if err != nil {
		t.Fatalf("direct runtime.MemProfile build failed: %v", err)
	}
	out, err := exec.Command(outBin).CombinedOutput()
	if err != nil {
		t.Fatalf("direct runtime.MemProfile exec failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "mprof-records:") || strings.Contains(string(out), "mprof-records: 0 ") {
		t.Fatalf("unexpected direct MemProfile output: %q (expected non-zero records)", string(out))
	}
}
