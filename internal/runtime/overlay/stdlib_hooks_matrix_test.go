package overlay_test

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/runtime/overlay"
	"github.com/xgo-dev/llgo/target"
)

// TestStdlibHooksCommonSingleDefinitionMatrix verifies stdlib_hooks_common.go,
// stdlib_hooks_poll_os.go, and stdlib_hooks_sched_common.go selection,
// single-definition linknames across hosted/Wasm/bare-metal, and divergent hooks.
func TestStdlibHooksCommonSingleDefinitionMatrix(t *testing.T) {
	t.Parallel()
	checkHookFile := func(name, tag string, want int) map[string][]string {
		src, err := os.ReadFile(filepath.Join("_files", "runtime", name))
		if err != nil || !strings.HasPrefix(strings.ReplaceAll(string(src), "\r\n", "\n"), tag+"\n") {
			t.Fatalf("%s missing or wrong build tag (err=%v)", name, err)
		}
		defs, _ := collectLinknameDecls(t, []overlay.SourceFile{{Name: name, Src: src}})
		if len(defs) != want {
			t.Fatalf("%s defines %d //go:linkname targets, want %d", name, len(defs), want)
		}
		return defs
	}
	commonDefs := checkHookFile("stdlib_hooks_common.go", "//go:build llgo", 33)
	pollDefs := checkHookFile("stdlib_hooks_poll_os.go", "//go:build llgo && (!freestanding || wasm)", 5)
	schedDefs := checkHookFile("stdlib_hooks_sched_common.go", "//go:build llgo && !sched_none", 9)

	goroot := runtime.GOROOT()
	if goroot == "" {
		t.Skip("runtime.GOROOT() is empty")
	}
	type hookCase struct {
		name     string
		cfg      overlay.Config
		mode     int // 0=freestanding/baremetal, 1=hosted, 2=wasmFS
		hasSched bool
	}
	cases := []hookCase{
		{"linux_amd64_hosted", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, GoMinor: 27}, 1, true},
		{"darwin_arm64_hosted", overlay.Config{Target: &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, GoMinor: 27}, 1, true},
		{"windows_amd64_hosted", overlay.Config{Target: &target.Spec{GOOS: "windows", GOARCH: "amd64"}, GoMinor: 27}, 1, true},
	}
	for _, goos := range []string{"js", "wasip1"} {
		sp := &target.Spec{GOOS: goos, GOARCH: "wasm"}
		cases = append(cases,
			hookCase{goos + "_wasm_goroot_hosted", overlay.Config{Target: sp, GOROOT: goroot, GoMinor: 27}, 1, true},
			hookCase{goos + "_wasm_no_goroot_fs", overlay.Config{Target: sp, GoMinor: 27}, 2, true},
			hookCase{goos + "_wasm_explicit_fs", overlay.Config{Target: sp, GOROOT: goroot, Freestanding: true, GoMinor: 27}, 2, true},
		)
	}
	for _, bm := range [][2]string{{"arm", "thumbv7em-none-eabi"}, {"riscv", "riscv32-unknown-none-elf"}, {"avr", "avr-unknown-unknown"}} {
		cases = append(cases, hookCase{"baremetal_" + bm[0], overlay.Config{Target: &target.Spec{GOOS: "none", GOARCH: bm[0], Triple: bm[1]}, GCProfile: "none", Scheduler: "none", GoMinor: 27}, 0, false})
	}
	for _, board := range []struct {
		name, target, gc, sched string
		hasSched                bool
	}{
		{"cortex_m_mps2_nosched", "cortex-m-mps2", "none", "none", false},
		{"cortex_m_mps2_coop", "cortex-m-mps2", "", "cooperative", true},
		{"esp32c3_coop", "esp32c3", "", "cooperative", true},
	} {
		sp, err := target.Resolve("", "", board.target)
		if err != nil {
			t.Fatalf("target.Resolve(%s): %v", board.target, err)
		}
		cases = append(cases, hookCase{board.name, overlay.Config{Target: sp, GCProfile: board.gc, Scheduler: board.sched, GoMinor: 27}, 0, board.hasSched})
	}
	cases = append(cases, hookCase{"linux_amd64_freestanding", overlay.Config{Target: &target.Spec{GOOS: "linux", GOARCH: "amd64"}, Freestanding: true, GoMinor: 27}, 0, true})

	divergent := [][2]string{
		{"os.sigpipe", "rtSignalSigpipe"},
		{"sync.runtime_canSpin", "rtSyncCanSpin"},
		{"internal/sync.runtime_canSpin", "rtSyncCanSpin"},
		{"sync.runtime_doSpin", "rtSyncDoSpin"},
		{"internal/sync.runtime_doSpin", "rtSyncDoSpin"},
	}
	for _, tc := range cases {
		ps, rerr := overlay.Resolve("runtime", tc.cfg)
		if rerr != nil {
			t.Fatalf("Resolve(%s): %v", tc.name, rerr)
		}
		names := sourceNames(ps)
		h := slices.Contains(names, "stdlib_hooks.go")
		w := slices.Contains(names, "wasm_stdlib_hooks.go")
		c := slices.Contains(names, "stdlib_hooks_common.go")
		p := slices.Contains(names, "stdlib_hooks_poll_os.go")
		sc := slices.Contains(names, "stdlib_hooks_sched_common.go")
		if h != (tc.mode == 1) || w != (tc.mode == 2) || !c || p != (tc.mode != 0) || sc != tc.hasSched {
			t.Fatalf("%s: hook files (hosted=%v wasm=%v common=%v poll=%v sched=%v) mismatch mode=%d hasSched=%v", tc.name, h, w, c, p, sc, tc.mode, tc.hasSched)
		}
		defs, funcs := collectLinknameDecls(t, ps.Sources)
		for sym, files := range defs {
			if len(files) > 1 {
				t.Fatalf("%s: duplicate //go:linkname definition %s in %v", tc.name, sym, files)
			}
		}
		for sym := range commonDefs {
			if files := defs[sym]; len(files) != 1 || files[0] != "stdlib_hooks_common.go" {
				t.Fatalf("%s: common linkname %s defined in %v", tc.name, sym, files)
			}
		}
		if p {
			for sym := range pollDefs {
				if files := defs[sym]; len(files) != 1 || files[0] != "stdlib_hooks_poll_os.go" {
					t.Fatalf("%s: poll/os linkname %s defined in %v", tc.name, sym, files)
				}
			}
		}
		if sc {
			for sym := range schedDefs {
				if files := defs[sym]; len(files) != 1 || files[0] != "stdlib_hooks_sched_common.go" {
					t.Fatalf("%s: sched linkname %s defined in %v", tc.name, sym, files)
				}
			}
		}
		if tc.mode == 0 {
			if files := defs["syscall.Exit"]; len(files) != 1 || files[0] != "freestanding.go" {
				t.Fatalf("%s: syscall.Exit defined in %v, want [freestanding.go]", tc.name, files)
			}
			continue
		}
		for _, dv := range divergent {
			if fn := funcs[dv[0]]; fn == nil || funcCallsAny(fn, dv[1]) != (tc.mode == 1) || (tc.mode == 2 && !strings.HasSuffix(dv[0], "canSpin") && len(fn.Body.List) != 0) {
				t.Fatalf("%s: %s divergent hook mismatch for mode=%d", tc.name, dv[0], tc.mode)
			}
		}
	}
}
