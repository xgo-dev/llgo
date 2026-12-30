//go:build darwin

package irgate_test

import (
	"context"
	"debug/macho"
	"os"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func machoSymAddr(t *testing.T, binPath, name string) (uint64, bool) {
	t.Helper()
	f, err := macho.Open(binPath)
	if err != nil {
		t.Fatalf("macho.Open(%s): %v", binPath, err)
	}
	defer f.Close()
	if f.Symtab == nil {
		return 0, false
	}
	for _, s := range f.Symtab.Syms {
		if s.Name == name && s.Value != 0 {
			return s.Value, true
		}
	}
	return 0, false
}

// TestE2E_CoroIterPullCallersOrderFile verifies that placing iter.Pull's
// producer functions immediately after runtime.rtCoroRunInitial /
// runtime.rtCoroRunResume / runtime.rtCallResume via Darwin ld -order_file
// never drops producer frames or changes Callers/Caller boundary counts under
// -O0 or -O2 with -pclntab=none (both unstripped and stripped -s -w).
func TestE2E_CoroIterPullCallersOrderFile(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/coroorder\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"iter"
	"runtime"
	"time"
)

//go:noinline
func capture() (int, bool, bool) {
	pcs := make([]uintptr, 32)
	n := runtime.Callers(1, pcs)
	_, _, _, okLast := runtime.Caller(n - 1)
	_, _, _, okPast := runtime.Caller(n)
	return n, okLast, okPast
}

//go:noinline
func directL3() (int, bool, bool) {
	n, okLast, okPast := capture()
	runtime.KeepAlive(&n)
	return n, okLast, okPast
}

//go:noinline
func directL2() (int, bool, bool) {
	n, okLast, okPast := directL3()
	runtime.KeepAlive(&n)
	return n, okLast, okPast
}

//go:noinline
func directL1() (int, bool, bool) {
	n, okLast, okPast := directL2()
	runtime.KeepAlive(&n)
	return n, okLast, okPast
}

//go:noinline
func stopDeferCapture(n *int, okLast, okPast *bool) {
	*n, *okLast, *okPast = capture()
	runtime.KeepAlive(n)
}

//go:noinline
func makeProducer(preN, postN *int, preLast, prePast, postLast, postPast *bool) iter.Seq[int] {
	return func(yield func(int) bool) {
		*preN, *preLast, *prePast = capture()
		if !yield(42) {
			return
		}
		*postN, *postLast, *postPast = capture()
	}
}

func main() {
	// Keep rtCallResume linked via a suspending goroutine so -order_file can
	// place iter.Pull[int]$func1$resume directly adjacent to it as well.
	done := make(chan struct{})
	go func() {
		time.Sleep(time.Millisecond)
		close(done)
	}()
	<-done

	var preN, postN int
	var preLast, prePast, postLast, postPast bool
	next, stop := iter.Pull(makeProducer(&preN, &postN, &preLast, &prePast, &postLast, &postPast))
	v, ok := next()
	if !ok || v != 42 {
		panic(fmt.Sprintf("next 1 = (%d,%v), want (42,true)", v, ok))
	}
	if _, ok := next(); ok {
		panic("next 2 unexpectedly ok")
	}
	stop()

	if preN != 3 || postN != 3 || !preLast || prePast || !postLast || postPast {
		panic(fmt.Sprintf("unexpected producer Callers/Caller counts: pre=(%d,%v,%v) post=(%d,%v,%v)",
			preN, preLast, prePast, postN, postLast, postPast))
	}

	// Verify stop-triggered defer frame also stays exact (+1 defer frame).
	var dPreN, dPostN, dStopN int
	var dStopLast, dStopPast bool
	dNext, dStop := iter.Pull(func(yield func(int) bool) {
		defer stopDeferCapture(&dStopN, &dStopLast, &dStopPast)
		dPreN, _, _ = capture()
		if !yield(1) {
			return
		}
		dPostN, _, _ = capture()
		if !yield(2) {
			return
		}
	})
	if v, ok := dNext(); !ok || v != 1 {
		panic(fmt.Sprintf("defer next 1 = (%d,%v)", v, ok))
	}
	if v, ok := dNext(); !ok || v != 2 {
		panic(fmt.Sprintf("defer next 2 = (%d,%v)", v, ok))
	}
	dStop()
	if dPreN != 3 || dPostN != 3 || dStopN != 4 || !dStopLast || dStopPast {
		panic(fmt.Sprintf("unexpected stop-defer counts: pre=%d post=%d stop=(%d,%v,%v)",
			dPreN, dPostN, dStopN, dStopLast, dStopPast))
	}

	// Verify ordinary resumed goroutine keeps all user frames (capture ->
	// directL3 -> directL2 -> directL1 -> main.main = 5 frames) without being
	// truncated by iter.Pull's boundary or relying on leaked scheduler frames.
	directN, directLast, directPast := directL1()
	if directN < 5 || !directLast || directPast {
		panic(fmt.Sprintf("ordinary goroutine truncated: direct=(%d,%v,%v)", directN, directLast, directPast))
	}
	fmt.Printf("ORDER_OK pre=%d post=%d dpre=%d dpost=%d dstop=%d direct=%d\n",
		preN, postN, dPreN, dPostN, dStopN, directN)
}
`)

	orderFile := filepath.Join(t.TempDir(), "coro_order.txt")
	orderContent := "" +
		"_runtime.rtCallCoroFn\n" +
		"_runtime.rtCoroRunInitial\n" +
		"_iter.Pull[int]$func1\n" +
		"_runtime.rtCoroRunResume\n" +
		"_runtime.rtCallResume\n" +
		"_iter.Pull[int]$func1$resume\n"
	if err := os.WriteFile(orderFile, []byte(orderContent), 0o644); err != nil {
		t.Fatalf("write order file: %v", err)
	}

	type modeCase struct {
		name  string
		opt   build.OptLevel
		strip bool
	}
	cases := []modeCase{
		{name: "O0_unstripped", opt: build.OptO0, strip: false},
		{name: "O0_stripped", opt: build.OptO0, strip: true},
		{name: "O2_unstripped", opt: build.OptO2, strip: false},
		{name: "O2_stripped", opt: build.OptO2, strip: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ldFlags := []string{"-extldflags", "-Wl,-sectorder,__TEXT,__text," + orderFile}
			if tc.strip {
				ldFlags = append([]string{"-s", "-w"}, ldFlags...)
			}
			outBin := filepath.Join(t.TempDir(), "coro_order_"+tc.name)
			cfg := build.Config{
				Dir:        modDir,
				OutputPath: outBin,
				Target:     spec,
				Mode:       build.ModeExe,
				OptLevel:   tc.opt,
				GCProfile:  "precise",
				CoroMode:   "stackless",
				PCLNMode:   build.PCLNNone,
				DebugInfo:  !tc.strip,
				LDFlags:    ldFlags,
			}
			res, err := drv.Build(context.Background(), cfg, ".")
			if err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}

			if !tc.strip {
				initAddr, okInit := machoSymAddr(t, res.OutputPath, "runtime.rtCoroRunInitial")
				pullAddr, okPull := machoSymAddr(t, res.OutputPath, "iter.Pull[int]$func1")
				resAddr, okRes := machoSymAddr(t, res.OutputPath, "runtime.rtCoroRunResume")
				pullResAddr, okPullRes := machoSymAddr(t, res.OutputPath, "iter.Pull[int]$func1$resume")
				if !okInit || !okPull || !okRes || !okPullRes {
					t.Fatalf("missing expected symbols in %s: init=%v pull=%v res=%v pullRes=%v",
						tc.name, okInit, okPull, okRes, okPullRes)
				}
				if pullAddr <= initAddr || pullAddr-initAddr >= 1024 {
					t.Fatalf("%s: -sectorder failed to place iter.Pull[int]$func1 adjacent to runtime.rtCoroRunInitial (delta=%d)",
						tc.name, int64(pullAddr-initAddr))
				}
				if pullResAddr <= resAddr || pullResAddr-resAddr >= 1024 {
					t.Fatalf("%s: -sectorder failed to place iter.Pull[int]$func1$resume adjacent to runtime.rtCoroRunResume (delta=%d)",
						tc.name, int64(pullResAddr-resAddr))
				}
				callResAddr, okCR := machoSymAddr(t, res.OutputPath, "runtime.rtCallResume")
				if !okCR {
					t.Fatalf("%s: expected addressable runtime.rtCallResume symbol to verify layout adjacency", tc.name)
				}
				if pullResAddr <= callResAddr || pullResAddr-callResAddr >= 1024 {
					t.Fatalf("%s: -sectorder failed to place iter.Pull[int]$func1$resume within 1024B of runtime.rtCallResume (delta=%d)",
						tc.name, int64(pullResAddr-callResAddr))
				}
				t.Logf("%s layout verified: pull-init=%dB pullRes-res=%dB pullRes-rtCallResume=%dB",
					tc.name, pullAddr-initAddr, pullResAddr-resAddr, pullResAddr-callResAddr)
			}

			gotOut, gotErr := runNativeBinaryStreams(t, res.OutputPath)
			if gotErr != "" {
				t.Fatalf("%s: unexpected stderr=%q stdout=%q", tc.name, gotErr, gotOut)
			}
			t.Logf("%s stdout: %s", tc.name, gotOut)
			if len(gotOut) < 8 || gotOut[:8] != "ORDER_OK" {
				t.Fatalf("%s: unexpected stdout=%q", tc.name, gotOut)
			}
		})
	}
}
