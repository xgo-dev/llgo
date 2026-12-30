package irgate_test

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
)

const coldPanicInlineGateProgram = `package main

import "sync"

func checkedScale(x int) int {
	if x < 0 {
		panic("checkedScale: negative input value out of allowed range")
	}
	return x*3 + 1
}

func hugeWithColdPanic(x int) int {
	if x < 0 {
		panic("hugeWithColdPanic: negative input")
	}
	acc := x
	for i := 0; i < 4; i++ {
		acc = (acc*33 + 17) ^ (acc >> 3)
		acc = (acc*17 + 31) ^ (acc >> 5)
		acc = (acc*13 + 7) ^ (acc >> 2)
		acc = (acc*29 + 11) ^ (acc >> 4)
		acc = (acc*19 + 23) ^ (acc >> 1)
		acc = (acc*37 + 41) ^ (acc >> 6)
		acc = (acc*43 + 47) ^ (acc >> 7)
		acc = (acc*53 + 59) ^ (acc >> 8)
		acc = (acc*61 + 67) ^ (acc >> 3)
		acc = (acc*71 + 73) ^ (acc >> 5)
		acc = (acc*79 + 83) ^ (acc >> 2)
		acc = (acc*89 + 97) ^ (acc >> 4)
		acc = (acc*101 + 103) ^ (acc >> 1)
		acc = (acc*107 + 109) ^ (acc >> 6)
		acc = (acc*113 + 127) ^ (acc >> 7)
		acc = (acc*131 + 137) ^ (acc >> 8)
		acc = (acc*139 + 149) ^ (acc >> 3)
		acc = (acc*151 + 157) ^ (acc >> 5)
		acc = (acc*163 + 167) ^ (acc >> 2)
		acc = (acc*173 + 179) ^ (acc >> 4)
		acc = (acc*181 + 191) ^ (acc >> 1)
		acc = (acc*193 + 197) ^ (acc >> 6)
		acc = (acc*199 + 211) ^ (acc >> 7)
		acc = (acc*223 + 227) ^ (acc >> 8)
	}
	return acc
}

//go:noinline
func hotCaller(x int) int {
	return checkedScale(x) + 7
}

//go:noinline
func hugeCaller(x int) int {
	return hugeWithColdPanic(x) + 1
}

var testPool = sync.Pool{
	New: func() any { return new(int) },
}

//go:noinline
func poolRoundTrip() any {
	v := testPool.Get()
	testPool.Put(v)
	return v
}

var testMu sync.Mutex

//go:noinline
func mutexRoundTrip() {
	testMu.Lock()
	testMu.Unlock()
}

func main() {
	mutexRoundTrip()
	println(hotCaller(10), hugeCaller(10), poolRoundTrip() != nil)
}
`

// TestE2E_ColdPanicInlineAndRuntimeHelpers compiles a real program through the
// full -O2 pipeline on both darwin/arm64 and linux/amd64 and asserts:
//  1. A small function with a cold panic(...) guard inlines into its caller,
//     emits !prof branch weights and LLVM cold call attributes, and shrink-wraps
//     the panic prologue out of the fast path (zero hot-path spills or stack
//     frame setup before the fast-path return on ARM64 and AMD64).
//  2. A huge non-cold function with a cold panic guard still respects the
//     inline budget and stays out-of-line.
//  3. sync.Pool.Get and sync.Pool.Put inline (*sync.Pool).pin,
//     sync.runtime_procPin/runtime.rtSyncProcPin, and
//     sync.runtime_procUnpin/runtime.rtSyncProcUnpin while keeping //go:noinline
//     and MaySuspend slow paths (pinSlow, rtSyncProcPinSlow) out-of-line.
func TestE2E_ColdPanicInlineAndRuntimeHelpers(t *testing.T) {
	t.Parallel()
	_, be := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module example.com/coldpanicgate\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(coldPanicInlineGateProgram), 0o644); err != nil {
		t.Fatal(err)
	}

	type targetCase struct {
		name   string
		goos   string
		goarch string
	}
	targets := []targetCase{
		{name: "darwin_arm64", goos: "darwin", goarch: "arm64"},
		{name: "linux_amd64", goos: "linux", goarch: "amd64"},
	}

	arm64HotForbidden := regexp.MustCompile(`(?i)^\s*(stp|str|sub\s+sp,|bl|blr)\b`)
	amd64HotForbidden := regexp.MustCompile(`(?i)^\s*(push[ql]?|sub[ql]?\s+\$[^,]+,\s*%rsp|call[q]?)\b`)

	for _, tc := range targets {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec, err := target.Resolve(tc.goos, tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(%s/%s): %v", tc.goos, tc.goarch, err)
			}
			cfg := build.Config{
				Dir:       srcDir,
				Mode:      build.ModeExe,
				Target:    spec,
				OptLevel:  build.OptO2,
				GCProfile: "precise",
				CoroMode:  "stackless",
			}
			arts, _, err := drv.InspectPackages(context.Background(), cfg, false, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s): %v", tc.name, err)
			}

			mainArt := arts["main"]
			if mainArt == nil || mainArt.IR == "" {
				t.Fatalf("%s: missing main package IR", tc.name)
			}
			hotIR := llvm.ExtractFuncIR(mainArt.IR, "main.hotCaller")
			if hotIR == "" {
				t.Fatalf("%s: missing IR for main.hotCaller", tc.name)
			}
			if strings.Contains(hotIR, `"main.checkedScale"`) {
				t.Fatalf("%s: expected main.checkedScale inlined into main.hotCaller:\n%s", tc.name, hotIR)
			}
			if !strings.Contains(hotIR, ", !prof !") {
				t.Fatalf("%s: expected !prof branch weights in main.hotCaller:\n%s", tc.name, hotIR)
			}
			if !strings.Contains(hotIR, `"runtime.gopanic"`) || !strings.Contains(hotIR, ") cold") {
				t.Fatalf("%s: expected cold call attribute on runtime.gopanic in main.hotCaller:\n%s", tc.name, hotIR)
			}

			hugeIR := llvm.ExtractFuncIR(mainArt.IR, "main.hugeCaller")
			if hugeIR == "" {
				t.Fatalf("%s: missing IR for main.hugeCaller", tc.name)
			}
			if !strings.Contains(hugeIR, `"main.hugeWithColdPanic"`) {
				t.Fatalf("%s: hugeWithColdPanic must respect inline budget and stay out-of-line:\n%s", tc.name, hugeIR)
			}

			syncArt := arts["sync"]
			if syncArt == nil || syncArt.IR == "" {
				t.Fatalf("%s: missing sync package IR", tc.name)
			}
			if intSyncArt := arts["internal/sync"]; intSyncArt != nil && intSyncArt.IR != "" {
				unlockIR := llvm.ExtractFuncIR(intSyncArt.IR, "(*internal/sync.Mutex).Unlock")
				if unlockIR == "" {
					t.Fatalf("%s: missing IR for (*internal/sync.Mutex).Unlock", tc.name)
				}
				if !strings.Contains(unlockIR, `"(*internal/sync.Mutex).unlockSlow"`) {
					t.Fatalf("%s: (*internal/sync.Mutex).unlockSlow must stay out-of-line from Unlock:\n%s", tc.name, unlockIR)
				}
				if strings.Contains(unlockIR, "runtime.gcPush") {
					t.Fatalf("%s: (*internal/sync.Mutex).Unlock must keep zero gcPush calls:\n%s", tc.name, unlockIR)
				}
			}
			for _, sym := range []string{"(*sync.Pool).Get", "(*sync.Pool).Put"} {
				poolIR := llvm.ExtractFuncIR(syncArt.IR, sym)
				if poolIR == "" {
					t.Fatalf("%s: missing IR for %s", tc.name, sym)
				}
				for _, mustInline := range []string{
					`"(*sync.Pool).pin"`,
					`"sync.runtime_procPin"`,
					`"sync.runtime_procUnpin"`,
					`"runtime.rtSyncProcPin"`,
					`"runtime.rtSyncProcUnpin"`,
				} {
					if strings.Contains(poolIR, mustInline) {
						t.Fatalf("%s: expected %s inlined into %s:\n%s", tc.name, mustInline, sym, poolIR)
					}
				}
				for _, mustKeepOutOfLine := range []string{
					`"(*sync.Pool).pinSlow"`,
					`"runtime.rtSyncProcPinSlow"`,
				} {
					if !strings.Contains(poolIR, mustKeepOutOfLine) {
						t.Fatalf("%s: expected %s kept out-of-line in %s:\n%s", tc.name, mustKeepOutOfLine, sym, poolIR)
					}
				}
			}

			if !be.SupportsIR21Clang() {
				t.Skipf("skipping -O2 asm check for %s (clang=%q ver=%q major=%d; requires non-Apple LLVM >= 21)",
					tc.name, be.ClangPath(), be.ClangVersion(), be.ClangMajorVersion())
			}

			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			mainAsm, stderr, err := be.CompileIRToAsm(ctx, mainArt.IR, backend.Options{
				Target:   spec,
				OptLevel: backend.OptO2,
			})
			if err != nil {
				if strings.Contains(stderr, "unable to create target") || strings.Contains(stderr, "unknown target") {
					t.Skipf("clang lacks cross-target %s", spec.Triple)
				}
				t.Fatalf("CompileIRToAsm(main, %s): %v\n%s", tc.name, err, stderr)
			}

			hotAsm := extractAutoVecAsmFunc(mainAsm, "main.hotCaller", tc.goos == "darwin")
			if hotAsm == "" {
				t.Fatalf("%s: missing asm for main.hotCaller", tc.name)
			}
			fastLines := extractFastPathUntilRet(hotAsm)
			if len(fastLines) == 0 {
				t.Fatalf("%s: failed to locate fast-path ret in main.hotCaller asm:\n%s", tc.name, hotAsm)
			}
			for _, line := range fastLines {
				if tc.goarch == "arm64" && arm64HotForbidden.MatchString(line) {
					t.Fatalf("%s: main.hotCaller fast path has spill/prologue/call %q before ret:\n%s", tc.name, line, hotAsm)
				}
				if tc.goarch == "amd64" && amd64HotForbidden.MatchString(line) {
					t.Fatalf("%s: main.hotCaller fast path has spill/prologue/call %q before ret:\n%s", tc.name, line, hotAsm)
				}
			}

			syncAsm, stderr, err := be.CompileIRToAsm(ctx, syncArt.IR, backend.Options{
				Target:   spec,
				OptLevel: backend.OptO2,
			})
			if err != nil {
				t.Fatalf("CompileIRToAsm(sync, %s): %v\n%s", tc.name, err, stderr)
			}
			for _, sym := range []string{"(*sync.Pool).Get", "(*sync.Pool).Put"} {
				poolAsm := extractAutoVecAsmFunc(syncAsm, sym, tc.goos == "darwin")
				if poolAsm == "" {
					t.Fatalf("%s: missing asm for %s", tc.name, sym)
				}
				for _, forbidden := range []string{
					`(*sync.Pool).pin"`,
					`sync.runtime_procPin`,
					`sync.runtime_procUnpin`,
					`runtime.rtSyncProcPin"`,
					`runtime.rtSyncProcUnpin"`,
				} {
					if strings.Contains(poolAsm, forbidden) {
						t.Fatalf("%s: %s asm still calls %s:\n%s", tc.name, sym, forbidden, poolAsm)
					}
				}
				if !strings.Contains(poolAsm, "rtSyncProcPinSlow") || !strings.Contains(poolAsm, "pinSlow") {
					t.Fatalf("%s: %s asm missing expected out-of-line slow paths:\n%s", tc.name, sym, poolAsm)
				}
			}
		})
	}
}

// extractFastPathUntilRet returns instruction lines from the function entry
// up to (but not including) the first return instruction, skipping labels,
// directives, and comments.
func extractFastPathUntilRet(fnAsm string) []string {
	var insns []string
	retRE := regexp.MustCompile(`(?i)^\s*ret[q]?\b`)
	for i, raw := range strings.Split(fnAsm, "\n") {
		if i == 0 {
			continue
		}
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, ".") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasSuffix(line, ":") {
			continue
		}
		if retRE.MatchString(line) {
			return insns
		}
		insns = append(insns, line)
	}
	return nil
}
