package irgate_test

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
)

const sizeEHDStackGCPopNoFaultSrc = `package main

import (
	"sync/atomic"
)

type asciiSet [8]uint32

//go:noinline
func (as *asciiSet) Contains(c byte) bool {
	return (as[c&7] & (1 << (c & 31))) != 0
}

//go:noinline
func AtomicLoadU32(p *uint32) uint32 {
	return atomic.LoadUint32(p)
}

type reader interface {
	ReadByte() byte
}

type byteReader struct{ v byte }

//go:noinline
func (b *byteReader) ReadByte() byte { return b.v }

var sinkVal int

//go:noinline
func mayPanicWork(p *int, x int) int {
	if x < 0 {
		panic("work-boom")
	}
	return *p + x
}

//go:noinline
func MultiReturnCompactGCPop(p *int, s []int, mode int) int {
	a := mayPanicWork(p, mode)
	if mode == 1 {
		return *p + a + 1
	}
	if mode == 2 {
		return *p + a + 2
	}
	if mode == 3 {
		return *p + a + 3
	}
	b := s[a]
	c := mayPanicWork(p, b)
	return b + c + *p
}

//go:noinline
func escapePtr(x *int) int {
	sinkVal += *x
	return *x
}

//go:noinline
func PureDStackMultiInvokeNoFault(p *int, a, b, c int) int {
	var local [4]int
	local[0] = a
	s0 := escapePtr(&local[0])
	r1 := mayPanicWork(p, a)
	r2 := mayPanicWork(p, b)
	r3 := mayPanicWork(p, c)
	return s0 + r1 + r2 + r3 + *p
}

//go:noinline
func catchNil(fn func()) (caught bool) {
	defer func() {
		if r := recover(); r != nil {
			caught = true
		}
	}()
	fn()
	return false
}

func main() {
	var as asciiSet
	as['A'&7] = 1 << ('A' & 31)
	if !as.Contains('A') || as.Contains('B') {
		panic("ascii")
	}
	if !catchNil(func() { var nilAS *asciiSet; _ = nilAS.Contains('A') }) {
		panic("ascii-nil")
	}
	var u uint32 = 42
	if AtomicLoadU32(&u) != 42 {
		panic("atomic")
	}
	if !catchNil(func() { _ = AtomicLoadU32(nil) }) {
		panic("atomic-nil")
	}
	x := 10
	sl := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	if MultiReturnCompactGCPop(&x, sl, 1) != 22 || MultiReturnCompactGCPop(&x, sl, 2) != 24 {
		panic("multiret")
	}
	if !catchNil(func() { _ = MultiReturnCompactGCPop(&x, sl, 5) }) {
		panic("multiret-bounds")
	}
	if PureDStackMultiInvokeNoFault(&x, 1, 2, 3) != 47 {
		panic("dstack-ok")
	}
	if !catchNil(func() { _ = PureDStackMultiInvokeNoFault(&x, 1, -1, 3) }) {
		panic("dstack-panic")
	}
	var r reader = &byteReader{v: 7}
	if r.ReadByte() != 7 {
		panic("iface")
	}
	println("SIZE_EH_DSTACK_GCPOP_NOFAULT_OK")
}
`

const sizeEHDStackGCPopFaultB1Src = `package main

import (
	"runtime/debug"
)

var faultGateSink int

//go:noinline
func mayPanicStep(p *int, x int) int {
	if x < 0 {
		panic("step-boom")
	}
	return *p + x
}

//go:noinline
func escapeInt(x *int) int {
	faultGateSink += *x
	return *x
}

//go:noinline
func PureDStackMultiInvokeFaultB1(p *int, a, b, c int) int {
	var local [4]int
	local[0] = a
	s0 := escapeInt(&local[0])
	r1 := mayPanicStep(p, a)
	r2 := mayPanicStep(p, b)
	r3 := mayPanicStep(p, c)
	return s0 + r1 + r2 + r3 + *p
}

//go:noinline
func DeferWithFaultNilDeref(p *int, x int) (out int) {
	defer func() {
		if r := recover(); r != nil {
			out = -77
		}
	}()
	v := *p
	return mayPanicStep(p, v+x)
}

func main() {
	debug.SetPanicOnFault(true)
	x := 5
	if PureDStackMultiInvokeFaultB1(&x, 1, 2, 3) != 27 {
		panic("dstack-b1-ok")
	}
	if DeferWithFaultNilDeref(&x, 2) != 12 {
		panic("defer-b1-ok")
	}
	if DeferWithFaultNilDeref(nil, 2) != -77 {
		panic("defer-b1-nil")
	}
	var recovered bool
	func() {
		defer func() {
			if recover() != nil {
				recovered = true
			}
		}()
		_ = PureDStackMultiInvokeFaultB1(nil, 1, 2, 3)
	}()
	if !recovered {
		panic("dstack-b1-nil")
	}
	println("SIZE_EH_DSTACK_GCPOP_FAULTB1_OK")
}
`

// TestE2E_SizeEHDStackGCPopNilCheckGoldenGate locks down:
//  1. -Os single-exit gcPop merging (normal BlockRet + unwExit + pre-trap elision
//     collapse to 1 __llgo.pm.gcPop) while -O2 retains inline gcPop;
//  2. Pure dstack cleanup consolidation: 0 ehTakeUnwind & 1 dstackUnwindIncluding
//     without HasPanicOnFault, and unified 1 ehTakeUnwind + 1 dstackUnwindIncluding
//     + volatile dstack_anchor with HasPanicOnFault;
//  3. Extended implicit HW nil checks for bounded fixed-array dynamic indexing
//     (asciiSet.Contains), inline sync/atomic intrinsics (AtomicLoadU32), and
//     HasPanicOnFault defer-bearing functions (DeferWithFaultNilDeref).
func TestE2E_SizeEHDStackGCPopNilCheckGoldenGate(t *testing.T) {
	t.Parallel()
	_ = atomic.LoadUint32 // keep import documented; used inside embedded Go program
	drv, be := sharedTestDriverWithBackend(t)

	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}

	noFaultDir := t.TempDir()
	writeTestFile(t, noFaultDir, "go.mod", "module example.com/sizeehnofault\n\ngo 1.24\n")
	writeTestFile(t, noFaultDir, "main.go", sizeEHDStackGCPopNoFaultSrc)

	faultDir := t.TempDir()
	writeTestFile(t, faultDir, "go.mod", "module example.com/sizeehfaultb1\n\ngo 1.24\n")
	writeTestFile(t, faultDir, "main.go", sizeEHDStackGCPopFaultB1Src)

	inspectMain := func(dir string, opt build.OptLevel) (string, *parsedIRModule) {
		cfg := build.Config{
			Dir:       dir,
			Mode:      build.ModeExe,
			Target:    linSpec,
			OptLevel:  opt,
			GCProfile: "precise",
			CoroMode:  "stackless",
		}
		arts, _, err := drv.InspectSelectedPackages(context.Background(), cfg, false, map[string]bool{"main": true}, ".")
		if err != nil {
			t.Fatalf("InspectSelectedPackages(%s, %v): %v", dir, opt, err)
		}
		if err := verifyArtifactsParallel(be.ClangPath(), arts); err != nil {
			t.Fatalf("LLVM verify (%s, %v): %v", dir, opt, err)
		}
		raw := arts["main"].IR
		mod := parseIRModule(raw)
		if errs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"main": mod}); len(errs) > 0 {
			t.Fatalf("poison/undef (%s, %v): %s", dir, opt, strings.Join(errs, "; "))
		}
		return raw, mod
	}

	nfOsIR, nfOsMod := inspectMain(noFaultDir, build.OptOs)
	nfO2IR, _ := inspectMain(noFaultDir, build.OptO2)
	fbOsIR, fbOsMod := inspectMain(faultDir, build.OptOs)

	// 1. MultiReturnCompactGCPop (-Os): 1 __llgo.pm.gcPop total; -O2 stays inline.
	mrOs := llvm.ExtractFuncIR(nfOsIR, "main.MultiReturnCompactGCPop")
	if got := strings.Count(mrOs, `"__llgo.pm.gcPop"`); got != 1 {
		t.Fatalf("-Os MultiReturnCompactGCPop __llgo.pm.gcPop count = %d, want 1:\n%s", got, mrOs)
	}
	mrO2 := llvm.ExtractFuncIR(nfO2IR, "main.MultiReturnCompactGCPop")
	if strings.Contains(mrO2, `"__llgo.pm.gcPop"`) {
		t.Fatalf("-O2 MultiReturnCompactGCPop must keep inline gcPop:\n%s", mrO2)
	}

	// 2. Bounded fixed-array dynamic index & inline sync/atomic intrinsic: 0 panicNil!
	for _, sym := range []string{"(*main.asciiSet).Contains", "main.AtomicLoadU32"} {
		fnIR := llvm.ExtractFuncIR(nfOsIR, sym)
		if fnIR == "" {
			t.Fatalf("missing IR for %s", sym)
		}
		if strings.Contains(fnIR, `"runtime.panicNil"`) {
			t.Errorf("%s must elide explicit runtime.panicNil via HW nil check:\n%s", sym, fnIR)
		}
	}

	// 3. PureDStackMultiInvokeNoFault: 0 ehTakeUnwind, 0 ehFaultAnchor, <= 1 dstackUnwindIncluding.
	dsNo := llvm.ExtractFuncIR(nfOsIR, "main.PureDStackMultiInvokeNoFault")
	if strings.Contains(dsNo, `"runtime.ehTakeUnwind"`) || strings.Contains(dsNo, `"runtime.ehFaultAnchor"`) {
		t.Errorf("PureDStackMultiInvokeNoFault must emit 0 ehTakeUnwind and 0 ehFaultAnchor:\n%s", dsNo)
	}
	if got := strings.Count(dsNo, `"runtime.dstackUnwindIncluding"`); got > 1 {
		t.Errorf("PureDStackMultiInvokeNoFault dstackUnwindIncluding count = %d, want <= 1:\n%s", got, dsNo)
	}

	// 4. PureDStackMultiInvokeFaultB1: unified 1 ehTakeUnwind, 1 dstackUnwindIncluding, 1 ehFaultAnchor.
	dsB1 := llvm.ExtractFuncIR(fbOsIR, "main.PureDStackMultiInvokeFaultB1")
	if strings.Contains(dsB1, `"runtime.dstackUnwindIncluding"`) {
		if got := strings.Count(dsB1, `"runtime.ehTakeUnwind"`); got != 1 {
			t.Errorf("PureDStackMultiInvokeFaultB1 ehTakeUnwind = %d, want 1:\n%s", got, dsB1)
		}
		if got := strings.Count(dsB1, `"runtime.dstackUnwindIncluding"`); got != 1 {
			t.Errorf("PureDStackMultiInvokeFaultB1 dstackUnwindIncluding = %d, want 1:\n%s", got, dsB1)
		}
		if got := strings.Count(dsB1, `"runtime.ehFaultAnchor"`); got != 1 {
			t.Errorf("PureDStackMultiInvokeFaultB1 ehFaultAnchor = %d, want 1:\n%s", got, dsB1)
		}
	}

	// 5. DeferWithFaultNilDeref (HasPanicOnFault): 0 panicNil, 1 ehFaultAnchor.
	dfB1 := llvm.ExtractFuncIR(fbOsIR, "main.DeferWithFaultNilDeref")
	if strings.Contains(dfB1, `"runtime.panicNil"`) {
		t.Errorf("DeferWithFaultNilDeref must elide explicit runtime.panicNil under HasPanicOnFault:\n%s", dfB1)
	}
	if got := strings.Count(dfB1, `"runtime.ehFaultAnchor"`); got != 1 {
		t.Errorf("DeferWithFaultNilDeref ehFaultAnchor = %d, want 1:\n%s", got, dfB1)
	}

	// 6. Golden IR snapshot.
	snap := "; LLGo Canonical Normalized LLVM IR Snapshot (target: linux/amd64, -Os)\n" +
		"; Regenerate intentionally with: go test ./internal/irgate -run TestE2E_SizeEHDStackGCPopNilCheckGoldenGate -update-ir-snapshots\n\n" +
		"; === !HasPanicOnFault (-Os) ===\n" +
		buildFullIRSnapshot(nfOsMod, []string{
			"(*main.asciiSet).Contains",
			"main.AtomicLoadU32",
			"main.MultiReturnCompactGCPop",
			"main.PureDStackMultiInvokeNoFault",
		}) +
		"\n; === HasPanicOnFault (-Os) ===\n" +
		buildFullIRSnapshot(fbOsMod, []string{
			"main.PureDStackMultiInvokeFaultB1",
			"main.DeferWithFaultNilDeref",
		})
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "size_eh_dstack_gcpop_nilcheck.ir.snap"), snap)

	// 7. Native runtime E2E execution across -Os, -Oz, and -O2.
	if runtime.GOOS != "windows" && runtime.GOARCH != "wasm" {
		hostSpec, _ := requireNativeToolchain(t)
		for _, tc := range []struct {
			name, dir, want string
		}{
			{"nofault", noFaultDir, "SIZE_EH_DSTACK_GCPOP_NOFAULT_OK"},
			{"faultb1", faultDir, "SIZE_EH_DSTACK_GCPOP_FAULTB1_OK"},
		} {
			for _, optLvl := range []build.OptLevel{build.OptOs, build.OptOz, build.OptO2} {
				hostCfg := build.Config{
					Dir:        tc.dir,
					Mode:       build.ModeExe,
					Target:     hostSpec,
					OptLevel:   optLvl,
					GCProfile:  "precise",
					CoroMode:   "stackless",
					OutputPath: filepath.Join(t.TempDir(), fmt.Sprintf("%s_%d", tc.name, optLvl)),
				}
				res, err := drv.Build(context.Background(), hostCfg, ".")
				if err != nil {
					t.Fatalf("Build(%s, %v): %v", tc.name, optLvl, err)
				}
				if got := runNativeBinary(t, res.OutputPath); got != tc.want {
					t.Fatalf("Run(%s, %v): got %q, want %q", tc.name, optLvl, got, tc.want)
				}
			}
		}
	}
}
