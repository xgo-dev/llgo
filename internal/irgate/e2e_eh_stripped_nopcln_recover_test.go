package irgate_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_EHStrippedNoPCLNRecover verifies that direct-defer recover(),
// iter.Pull Goexit/defer panic recovery, suspended single-body/dual-body defer
// recovery, range-over-func defer chains, defer recover() across inner
// suspended recovery, bound method value defers, and nested panic supersession
// all work identically under -pclntab=none -ldflags="-s -w" (zero PCLN, zero
// symbols) at both -O0 and -O2, while indirect recover() boundary controls
// strictly return nil and propagate the panic.
func TestE2E_EHStrippedNoPCLNRecover(t *testing.T) {
	t.Parallel()
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ehstripped\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"iter"
	"runtime"
	"time"
)

//go:noinline
func parkBriefly() {
	time.Sleep(500 * time.Microsecond)
}

//go:noinline
func helperIndirectRecover() any {
	return recover()
}

//go:noinline
func singleBodyDirectRecover(out *any) {
	defer func() {
		// Presence of a defer forces single-body coroutine lowering ($resume wrapper).
	}()
	parkBriefly()
	parkBriefly()
	*out = recover()
}

//go:noinline
func singleBodyIndirectRecover(out *any) {
	defer func() {}()
	parkBriefly()
	parkBriefly()
	*out = helperIndirectRecover()
}

//go:noinline
func paramDirectRecover(tag string, out *string) {
	if r := recover(); r != nil {
		*out = fmt.Sprintf("%s:%v", tag, r)
	}
}

type mvalBox struct {
	prefix string
	got    string
}

//go:noinline
func (b *mvalBox) Rec() {
	if r := recover(); r != nil {
		b.got = fmt.Sprintf("%s:%v", b.prefix, r)
	}
}

func oneShotSeq(yield func(int) bool) {
	yield(1)
}

// 1. iter.Pull producer Goexit -> defer panic "boom" -> consumer direct recover().
func testIterPullGoexitDeferPanic() {
	var got any
	func() {
		defer func() {
			parkBriefly()
			got = recover()
		}()
		next, stop := iter.Pull(func(yield func(int) bool) {
			defer func() {
				panic("boom")
			}()
			runtime.Goexit()
		})
		defer stop()
		next()
	}()
	if got != "boom" {
		panic(fmt.Sprintf("iter.Pull goexit-panic got=%v, want boom", got))
	}
}

// 2. Direct recover() inside suspended dual-body and single-body defer ($deferUnwind).
func testSuspendedDirectRecover() {
	var dualGot any
	func() {
		defer func() {
			parkBriefly()
			dualGot = recover()
		}()
		defer func() {
			parkBriefly()
		}()
		panic("dual-ok")
	}()
	if dualGot != "dual-ok" {
		panic(fmt.Sprintf("dual suspended recover got=%v, want dual-ok", dualGot))
	}

	var singleGot any
	func() {
		defer singleBodyDirectRecover(&singleGot)
		defer func() {
			parkBriefly()
		}()
		panic("single-ok")
	}()
	if singleGot != "single-ok" {
		panic(fmt.Sprintf("single-body suspended recover got=%v, want single-ok", singleGot))
	}
}

// 3. Parameterized defer thunk ($deferN), range-over-func ($deferChain+$dwrap),
//    and bound method value ($mvalN) direct recover().
func testDeferThunksAndRangeChain() {
	var paramOut string
	func() {
		defer paramDirectRecover("p", &paramOut)
		defer func() { parkBriefly() }()
		panic("arg-ok")
	}()
	if paramOut != "p:arg-ok" {
		panic(fmt.Sprintf("param defer got=%q, want p:arg-ok", paramOut))
	}

	var rangeOut string
	func() {
		for range oneShotSeq {
			defer paramDirectRecover("r", &rangeOut)
		}
		defer func() { parkBriefly() }()
		panic("range-ok")
	}()
	if rangeOut != "r:range-ok" {
		panic(fmt.Sprintf("range defer got=%q, want r:range-ok", rangeOut))
	}

	box := &mvalBox{prefix: "m"}
	func() {
		fn := box.Rec
		defer fn()
		defer func() { parkBriefly() }()
		panic("mval-ok")
	}()
	if box.got != "m:mval-ok" {
		panic(fmt.Sprintf("mval defer got=%q, want m:mval-ok", box.got))
	}
}

// 4. Nested panic supersession + test6 (defer recover() after inner suspended recovery).
func testNestedSupersessionAndTest6() {
	count := 0
	func() {
		defer func() {
			parkBriefly()
			if r := recover(); r != nil {
				panic(fmt.Sprintf("expected nil after inner recover, got %v", r))
			}
			count++
		}()
		defer func() {
			parkBriefly()
			if r := recover(); r != "inner" {
				panic(fmt.Sprintf("expected inner, got %v", r))
			}
			count++
		}()
		defer func() {
			parkBriefly()
			panic("inner")
		}()
		panic("outer")
	}()
	if count != 2 {
		panic(fmt.Sprintf("nested supersession count=%d, want 2", count))
	}

	// test6: F defers H; H runs defer recover() after parkedRecover() recovers "inner".
	var fNext any = "UNSET"
	var hInner any = "UNSET"
	func() {
		defer func() { fNext = recover() }()
		defer func() {
			defer recover()
			defer func() {
				parkBriefly()
				hInner = recover()
			}()
			panic("inner6")
		}()
		panic("outer6")
	}()
	if hInner != "inner6" || fNext != nil {
		panic(fmt.Sprintf("test6 hInner=%v fNext=%v, want inner6/<nil>", hInner, fNext))
	}
}

// 5. NEGATIVE BOUNDARY CONTROLS: indirect recover() MUST return nil and
//    propagate the panic; normal-returning child range panic MUST NOT supersede F.
func testNegativeBoundaryControls() {
	// 5a. Indirect helper inside coroutine $deferUnwind.
	var indGot any = "UNSET"
	var escaped any
	func() {
		defer func() { escaped = recover() }()
		func() {
			defer func() {
				parkBriefly()
				indGot = helperIndirectRecover()
			}()
			defer func() { parkBriefly() }()
			panic("indirect-must-escape")
		}()
	}()
	if indGot != nil || escaped != "indirect-must-escape" {
		panic(fmt.Sprintf("5a indirect got=%v escaped=%v, want <nil>/indirect-must-escape", indGot, escaped))
	}

	// 5b. Indirect helper inside suspended single-body defer.
	var sbGot any = "UNSET"
	var sbEscaped any
	func() {
		defer func() { sbEscaped = recover() }()
		func() {
			defer singleBodyIndirectRecover(&sbGot)
			defer func() { parkBriefly() }()
			panic("sb-indirect-must-escape")
		}()
	}()
	if sbGot != nil || sbEscaped != "sb-indirect-must-escape" {
		panic(fmt.Sprintf("5b single-body indirect got=%v escaped=%v", sbGot, sbEscaped))
	}

	// 5c. Indirect defer recover() via non-deferred callee H (F -> defer M -> call H -> defer recover()).
	var fGot any
	func() {
		defer func() { fGot = recover() }()
		defer func() {
			func() {
				defer recover()
				defer func() { parkBriefly() }()
			}()
		}()
		panic("indirect-defer-recover-must-escape")
	}()
	if fGot != "indirect-defer-recover-must-escape" {
		panic(fmt.Sprintf("5c indirect defer recover fGot=%v", fGot))
	}

	// 5d. Normal-returning child H with range-over-func panic+recover must NOT supersede F.
	var childRec any
	var fOuter any
	func() {
		defer func() { fOuter = recover() }()
		defer func() {
			for range oneShotSeq {
				defer func() { childRec = recover() }()
				defer func() {
					parkBriefly()
					panic("B")
				}()
			}
		}()
		panic("F-outer")
	}()
	if childRec != "B" || fOuter != "F-outer" {
		panic(fmt.Sprintf("5d childRec=%v fOuter=%v, want B/F-outer", childRec, fOuter))
	}
}

func main() {
	testIterPullGoexitDeferPanic()
	testSuspendedDirectRecover()
	testDeferThunksAndRangeChain()
	testNestedSupersessionAndTest6()
	testNegativeBoundaryControls()
	fmt.Println("STRIPPED_NOPCLN_EH_OK")
}
`)

	for _, tc := range []struct {
		name string
		opt  build.OptLevel
	}{
		{name: "O0_stripped_nopcln", opt: build.OptO0},
		{name: "O2_stripped_nopcln", opt: build.OptO2},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			outBin := filepath.Join(t.TempDir(), "eh_stripped_"+tc.name)
			if spec.IsWindows() {
				outBin += ".exe"
			}
			cfg := build.Config{
				Dir:        modDir,
				OutputPath: outBin,
				Target:     spec,
				Mode:       build.ModeExe,
				OptLevel:   tc.opt,
				GCProfile:  "precise",
				CoroMode:   "stackless",
				PCLNMode:   build.PCLNNone,
				DebugInfo:  false,
				LDFlags:    []string{"-s", "-w"},
			}
			res, err := drv.Build(context.Background(), cfg, ".")
			if err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}
			gotOut, gotErr := runNativeBinaryStreams(t, res.OutputPath)
			if strings.TrimSpace(gotOut) != "STRIPPED_NOPCLN_EH_OK" || gotErr != "" {
				t.Fatalf("%s: stdout=%q stderr=%q, want STRIPPED_NOPCLN_EH_OK / \"\"", tc.name, gotOut, gotErr)
			}
		})
	}
}
