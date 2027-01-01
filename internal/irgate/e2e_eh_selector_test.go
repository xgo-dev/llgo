package irgate_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_EHLandingPadSelectorO0 compiles and runs a program at -O0 where >=16
// live pointer locals and PHIs cross multiple invokes into a defer+recover
// landingpad in both a plain function and a coroutine function, plus verifies
// that panicking string/rune runtime helpers are not marked nounwind.
func TestE2E_EHLandingPadSelectorO0(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ehlpad\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "sync"

type box struct {
	mu sync.Mutex
	v  int
}

//go:noinline
func mk(x int) *box { return &box{v: x} }

//go:noinline
func mkCoro(x int) *box {
	ch := make(chan int, 1)
	ch <- x
	return &box{v: <-ch}
}

//go:noinline
func maybePanic(flag bool) {
	if flag {
		panic("sentinel")
	}
}

//go:noinline
func runPlain(branch bool) (out int, rec any) {
	b0 := mk(100)
	b1 := mk(101)
	b2 := mk(102)
	b3 := mk(103)
	b4 := mk(104)
	b5 := mk(105)
	b6 := mk(106)
	b7 := mk(107)
	b8 := mk(108)
	b9 := mk(109)
	b10 := mk(110)
	b11 := mk(111)
	b12 := mk(112)
	b13 := mk(113)
	b14 := mk(114)
	b15 := mk(115)
	defer func() {
		rec = recover()
		b9.mu.Lock()
		b9.mu.Unlock()
		b10.mu.Lock()
		b10.mu.Unlock()
		out = b0.v + b1.v + b2.v + b3.v + b4.v + b5.v + b6.v + b7.v +
			b8.v + b9.v + b10.v + b11.v + b12.v + b13.v + b14.v + b15.v
	}()
	if branch {
		maybePanic(false)
		b0, b1, b2, b3 = mk(200), mk(201), mk(202), mk(203)
		b4, b5, b6, b7 = mk(204), mk(205), mk(206), mk(207)
		b8, b9, b10, b11 = mk(208), mk(209), mk(210), mk(211)
		b12, b13, b14, b15 = mk(212), mk(213), mk(214), mk(215)
		maybePanic(true)
	}
	maybePanic(true)
	return 0, nil
}

//go:noinline
func runCoro(branch bool) (out int, rec any) {
	b0 := mkCoro(100)
	b1 := mkCoro(101)
	b2 := mkCoro(102)
	b3 := mkCoro(103)
	b4 := mkCoro(104)
	b5 := mkCoro(105)
	b6 := mkCoro(106)
	b7 := mkCoro(107)
	b8 := mkCoro(108)
	b9 := mkCoro(109)
	b10 := mkCoro(110)
	b11 := mkCoro(111)
	b12 := mkCoro(112)
	b13 := mkCoro(113)
	b14 := mkCoro(114)
	b15 := mkCoro(115)
	defer func() {
		rec = recover()
		b9.mu.Lock()
		b9.mu.Unlock()
		b10.mu.Lock()
		b10.mu.Unlock()
		out = b0.v + b1.v + b2.v + b3.v + b4.v + b5.v + b6.v + b7.v +
			b8.v + b9.v + b10.v + b11.v + b12.v + b13.v + b14.v + b15.v
	}()
	if branch {
		maybePanic(false)
		b0, b1, b2, b3 = mkCoro(200), mkCoro(201), mkCoro(202), mkCoro(203)
		b4, b5, b6, b7 = mkCoro(204), mkCoro(205), mkCoro(206), mkCoro(207)
		b8, b9, b10, b11 = mkCoro(208), mkCoro(209), mkCoro(210), mkCoro(211)
		b12, b13, b14, b15 = mkCoro(212), mkCoro(213), mkCoro(214), mkCoro(215)
		maybePanic(true)
	}
	maybePanic(true)
	return 0, nil
}

//go:noinline
func stringAndMapOpsWithDefer(a, b string, rs []rune) (out string) {
	defer func() {
		_ = recover()
	}()
	m := make(map[string]int, 16)
	m[a] = len(a)
	delete(m, a)
	clear(m)
	c := a + b
	r := []rune(c)
	return string(r) + string(rs)
}

func main() {
	s1, r1 := runPlain(false)
	s2, r2 := runPlain(true)
	s3, r3 := runCoro(false)
	s4, r4 := runCoro(true)
	s5 := stringAndMapOpsWithDefer("hel", "lo-", []rune("world"))
	if s1 != 1720 || r1 != "sentinel" ||
		s2 != 3320 || r2 != "sentinel" ||
		s3 != 1720 || r3 != "sentinel" ||
		s4 != 3320 || r4 != "sentinel" ||
		s5 != "hello-world" {
		println("mismatch", s1, s2, s3, s4, s5)
		panic("mismatch")
	}
	println("EH_LPAD_O0_OK")
}
`)

	cfg := build.Config{
		Dir:        modDir,
		OutputPath: filepath.Join(t.TempDir(), "ehlpad_o0"),
		Target:     spec,
		Mode:       build.ModeExe,
		OptLevel:   build.OptO0,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}

	arts, _, err := drv.InspectSelectedPackages(context.Background(), cfg, false, map[string]bool{"main": true}, ".")
	if err != nil {
		t.Fatalf("InspectPackages(-O0): %v", err)
	}
	mainArt := arts["main"]
	if mainArt == nil || mainArt.IR == "" {
		t.Fatal("missing main package IR")
	}
	for _, line := range strings.Split(mainArt.IR, "\n") {
		if strings.Contains(line, "invoke ") && !strings.Contains(line, `"runtime.ehFaultAnchor"`) {
			t.Fatalf("expected pure-Go -O0 defer/recover calls to use Tier-2 Return-Flag EH (only cold ehFaultAnchor may invoke), got: %s", strings.TrimSpace(line))
		}
	}
	mainMod := parseIRModule(mainArt.IR)
	if strMapFn := mainMod.funcs["main.stringAndMapOpsWithDefer"]; strMapFn == nil ||
		strings.Contains(strMapFn.raw, "landingpad") || strings.Contains(strMapFn.raw, "invoke ") {
		t.Fatalf("expected pointer-free main.stringAndMapOpsWithDefer to have 0 landingpad/invoke:\n%v", strMapFn)
	}
	if !strings.Contains(mainArt.IR, `"runtime.ehTakeUnwind"`) {
		t.Fatalf("expected Tier-2 Return-Flag unwind consumer runtime.ehTakeUnwind in main IR:\n%s", mainArt.IR)
	}
	for _, sym := range []string{
		"runtime.concatstrings",
		"runtime.stringtoslicerune",
		"runtime.slicerunetostring",
		"runtime.mapclear",
		"runtime.makemap",
		"runtime.mapdelete_faststr",
	} {
		for _, line := range strings.Split(mainArt.IR, "\n") {
			if strings.Contains(line, `"`+sym+`"`) && strings.Contains(line, "nounwind") {
				t.Fatalf("panicking helper %s must not carry nounwind: %s", sym, line)
			}
		}
	}

	res, err := drv.Build(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("Build(-O0): %v", err)
	}
	if got := runNativeBinary(t, res.OutputPath); got != "EH_LPAD_O0_OK" {
		t.Fatalf("expected EH_LPAD_O0_OK, got %q", got)
	}
}
