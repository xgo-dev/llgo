package irgate_test

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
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
	spec, _ := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/ehstripped\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"iter"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
	"unsafe"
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

type emptyRecv struct{}

var emptyIndirectSaw any = "UNSET"

//go:noinline
func (emptyRecv) R() {
	emptyIndirectSaw = recover()
}

var nestedIndirectSaw any = "UNSET"

//go:noinline
func nestedLeafRecover() {
	nestedIndirectSaw = recover()
}

func (emptyRecv) Nested() {
	nestedLeafRecover()
}

func (emptyRecv) CallCB(cb func()) {
	cb()
}

type reflectRecBox struct {
	got any
	ch  chan struct{}
}

//go:noinline
func (b *reflectRecBox) DirectRec() {
	b.got = recover()
}

//go:noinline
func (b *reflectRecBox) SuspRec() {
	parkBriefly()
	<-b.ch
	b.got = recover()
}

//go:noinline
func (b *reflectRecBox) IndirectRec() {
	b.got = helperIndirectRecover()
}

//go:noinline
func (b *reflectRecBox) SuspIndirectRec() {
	parkBriefly()
	b.got = helperIndirectRecover()
}

var zeroArgDwrapSaw any

//go:noinline
func zeroArgRetIntRecover() int {
	zeroArgDwrapSaw = recover()
	return 7
}

type promotedOuter struct {
	*mvalBox
}

type recIface interface {
	Rec()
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

	// 5e. Codex P1 #1: deferred user closure calling Empty{}.R via [1]func() array.
	//     $mval thunk MUST NOT be inlined into the user closure (otherwise ehEnterWrap
	//     would mark the user closure's FP transparent and swallow the panic).
	emptyIndirectSaw = "UNSET"
	var p1aEscaped any
	func() {
		defer func() { p1aEscaped = recover() }()
		func() {
			defer func() {
				a := [1]func(){emptyRecv{}.R}
				a[0]()
			}()
			panic("p1a-must-escape")
		}()
	}()
	if emptyIndirectSaw != nil || p1aEscaped != "p1a-must-escape" {
		panic(fmt.Sprintf("5e mval-in-closure indirect saw=%v escaped=%v, want <nil>/p1a-must-escape", emptyIndirectSaw, p1aEscaped))
	}

	// 5f. Codex P1 #2: f := e.Nested; defer f() where Nested calls noinline H calling recover().
	//     Nested MUST NOT be inlined into $mval (otherwise H would wrongly recover).
	nestedIndirectSaw = "UNSET"
	var p1bEscaped any
	func() {
		defer func() { p1bEscaped = recover() }()
		func() {
			var e emptyRecv
			f := e.Nested
			defer f()
			panic("p1b-must-escape")
		}()
	}()
	if nestedIndirectSaw != nil || p1bEscaped != "p1b-must-escape" {
		panic(fmt.Sprintf("5f nested-in-mval indirect saw=%v escaped=%v, want <nil>/p1b-must-escape", nestedIndirectSaw, p1bEscaped))
	}

	// 5g. Codex P2 #3: f := e.CallCB; defer f(func() { cbSaw = recover() }).
	//     CallCB has ParamCallMask != 0 and must NOT inline into $mval.
	var cbSaw any = "UNSET"
	var p2cEscaped any
	func() {
		defer func() { p2cEscaped = recover() }()
		func() {
			var e emptyRecv
			f := e.CallCB
			defer f(func() { cbSaw = recover() })
			panic("p2c-must-escape")
		}()
	}()
	if cbSaw != nil || p2cEscaped != "p2c-must-escape" {
		panic(fmt.Sprintf("5g param-cb-in-mval indirect saw=%v escaped=%v, want <nil>/p2c-must-escape", cbSaw, p2cEscaped))
	}
}

// 7. Deferred reflect.MakeFunc & reflect.Value.MethodByName direct recover()
//    (both immediate and suspended via time.Sleep/channel) + negative indirect
//    helper controls across default, -pclntab=none, and stripped -s -w builds.
func testReflectMakeFuncAndMethodByNameRecover() {
	fnType := reflect.TypeOf((func())(nil))

	// 7a. MakeFunc immediate direct recover.
	var mfImm any
	func() {
		fn := reflect.MakeFunc(fnType, func([]reflect.Value) []reflect.Value {
			mfImm = recover()
			return nil
		}).Interface().(func())
		defer fn()
		panic("mf-imm")
	}()
	if mfImm != "mf-imm" {
		panic(fmt.Sprintf("7a MakeFunc immediate got=%v, want mf-imm", mfImm))
	}

	// 7b. MakeFunc suspended (time.Sleep + channel) direct recover.
	var mfSusp any
	ch := make(chan struct{})
	go func() {
		time.Sleep(time.Millisecond)
		close(ch)
	}()
	func() {
		fn := reflect.MakeFunc(fnType, func([]reflect.Value) []reflect.Value {
			parkBriefly()
			<-ch
			mfSusp = recover()
			return nil
		}).Interface().(func())
		defer fn()
		panic("mf-susp")
	}()
	if mfSusp != "mf-susp" {
		panic(fmt.Sprintf("7b MakeFunc suspended got=%v, want mf-susp", mfSusp))
	}

	// 7c. MakeFunc negative controls: indirect helper (immediate & suspended) MUST return nil.
	for _, susp := range []bool{false, true} {
		var indSaw any = "UNSET"
		var escaped any
		func() {
			defer func() { escaped = recover() }()
			func() {
				fn := reflect.MakeFunc(fnType, func([]reflect.Value) []reflect.Value {
					if susp {
						parkBriefly()
					}
					indSaw = helperIndirectRecover()
					return nil
				}).Interface().(func())
				defer fn()
				panic("mf-ind-escape")
			}()
		}()
		if indSaw != nil || escaped != "mf-ind-escape" {
			panic(fmt.Sprintf("7c MakeFunc indirect(susp=%v) saw=%v escaped=%v", susp, indSaw, escaped))
		}
	}

	// 7d. MethodByName immediate direct recover.
	boxImm := &reflectRecBox{got: "UNSET"}
	func() {
		fn := reflect.ValueOf(boxImm).MethodByName("DirectRec").Interface().(func())
		defer fn()
		panic("mbn-imm")
	}()
	if boxImm.got != "mbn-imm" {
		panic(fmt.Sprintf("7d MethodByName immediate got=%v, want mbn-imm", boxImm.got))
	}

	// 7e. MethodByName suspended (time.Sleep + channel) direct recover.
	ch2 := make(chan struct{})
	go func() {
		time.Sleep(time.Millisecond)
		close(ch2)
	}()
	boxSusp := &reflectRecBox{got: "UNSET", ch: ch2}
	func() {
		fn := reflect.ValueOf(boxSusp).MethodByName("SuspRec").Interface().(func())
		defer fn()
		panic("mbn-susp")
	}()
	if boxSusp.got != "mbn-susp" {
		panic(fmt.Sprintf("7e MethodByName suspended got=%v, want mbn-susp", boxSusp.got))
	}

	// 7f. MethodByName negative controls: indirect helper (immediate & suspended) MUST return nil.
	for _, method := range []string{"IndirectRec", "SuspIndirectRec"} {
		boxInd := &reflectRecBox{got: "UNSET"}
		var escaped any
		func() {
			defer func() { escaped = recover() }()
			func() {
				fn := reflect.ValueOf(boxInd).MethodByName(method).Interface().(func())
				defer fn()
				panic("mbn-ind-escape")
			}()
		}()
		if boxInd.got != nil || escaped != "mbn-ind-escape" {
			panic(fmt.Sprintf("7f MethodByName %s saw=%v escaped=%v", method, boxInd.got, escaped))
		}
	}
}

// 6. Codex P2 #1 & P2 #2: zero-arg non-void $dwrap, $expr method expression,
//    and promoted methods on anonymous embedded structs (both pointer & value iface).
func testZeroArgDwrapAndPromotedWrappers() {
	// 6a. for range seq { defer H() }; panic(2) where H() int has 0 args -> H$dwrap.
	zeroArgDwrapSaw = nil
	func() {
		for range oneShotSeq {
			defer zeroArgRetIntRecover()
		}
		panic(2)
	}()
	if zeroArgDwrapSaw != 2 {
		panic(fmt.Sprintf("6a zero-arg $dwrap got=%v, want 2", zeroArgDwrapSaw))
	}

	// 6b. Method expression on promoted method: f := promotedOuter.Rec; defer f(o) -> $expr.
	o := promotedOuter{mvalBox: &mvalBox{prefix: "expr"}}
	func() {
		f := promotedOuter.Rec
		defer f(o)
		panic("expr-ok")
	}()
	if o.mvalBox.got != "expr:expr-ok" {
		panic(fmt.Sprintf("6b promoted $expr got=%q, want expr:expr-ok", o.mvalBox.got))
	}

	// 6c. Interface holding pointer to anonymous embedding struct: (*struct{ *mvalBox }).Rec.
	abPtr := &mvalBox{prefix: "anonptr"}
	func() {
		var i recIface = &struct{ *mvalBox }{mvalBox: abPtr}
		defer i.Rec()
		panic("anonptr-ok")
	}()
	if abPtr.got != "anonptr:anonptr-ok" {
		panic(fmt.Sprintf("6c anon ptr promoted iface got=%q, want anonptr:anonptr-ok", abPtr.got))
	}

	// 6d. Interface holding value anonymous embedding struct: rtti.thunk.(struct{ *mvalBox }).Rec.
	abVal := &mvalBox{prefix: "anonval"}
	func() {
		var iv recIface = struct{ *mvalBox }{mvalBox: abVal}
		defer iv.Rec()
		panic("anonval-ok")
	}()
	if abVal.got != "anonval:anonval-ok" {
		panic(fmt.Sprintf("6d anon val promoted iface got=%q, want anonval:anonval-ok", abVal.got))
	}
}

var faultHelperSink byte

//go:noinline
func faultNoopHelper(v byte) byte {
	faultHelperSink ^= v
	return v
}

//go:noinline
func hardwareFaultNonLeafSite(addr uintptr) byte {
	// Side-effecting noinline call AFTER the load keeps a real frame live
	// across the faulting instruction at both -O0 and -O2 on arm64 and amd64.
	v := *(*byte)(unsafe.Pointer(addr))
	return faultNoopHelper(v)
}

//go:noinline
func triggerHardwareFaultLeaf(addr uintptr) byte {
	// Leaf load deliberately exercises x86_64 -O2 shrink-wrapping (rsp%16==8
	// entering runtime.rtPanicFault) and arm64 leaf fault handling.
	return *(*byte)(unsafe.Pointer(addr))
}

var faultSink byte

func supportsHardwareFaultTest() bool {
	if runtime.GOOS == "windows" {
		return runtime.GOARCH == "amd64"
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		return runtime.GOARCH == "arm64" || runtime.GOARCH == "amd64"
	}
	return false
}

// 8. Hardware fault defer-before-recover traces inside iter.Pull must drop
//    runtime.rtPanicFault identically across default PCLN, unstripped
//    -pclntab=none, and stripped -s -w, while keeping the faulting user frame
//    intact (proving skip=4 never over-skips) and realigning misaligned SP on
//    shrink-wrapped x86_64 -O2 leaf faults.
func testHardwareFaultDeferCallers() (int, int) {
	if !supportsHardwareFaultTest() {
		return 0, 0
	}
	runFaultCase := func(label string, wantSiteName string, doFault func(uintptr) byte) int {
		var n int
		var recovered any
		var sawSite bool
		var hasSyms bool
		next, stop := iter.Pull(func(yield func(int) bool) {
			old := debug.SetPanicOnFault(true)
			defer debug.SetPanicOnFault(old)
			defer func() {
				var pcs [64]uintptr
				n = runtime.Callers(1, pcs[:])
				frames := runtime.CallersFrames(pcs[:n])
				for {
					fr, more := frames.Next()
					if fr.Function != "" {
						hasSyms = true
					}
					if strings.Contains(fr.Function, "rtPanicFault") || strings.Contains(fr.Function, "ehRaiseFaultVal") {
						panic(fmt.Sprintf("8 %s fault trace leaked internal trampoline %q", label, fr.Function))
					}
					if wantSiteName != "" && strings.Contains(fr.Function, wantSiteName) {
						sawSite = true
					}
					if !more {
						break
					}
				}
				recovered = recover()
			}()
			if !yield(1) {
				return
			}
			badAddr := uintptr(0x1000)
			faultSink = doFault(badAddr)
		})
		if v, ok := next(); !ok || v != 1 {
			panic(fmt.Sprintf("8 %s iter.Pull first yield got (%d,%v)", label, v, ok))
		}
		if _, ok := next(); ok {
			panic(fmt.Sprintf("8 %s iter.Pull unexpectedly continued after recovered fault", label))
		}
		stop()
		if recovered == nil || n < 3 {
			panic(fmt.Sprintf("8 %s hardware fault defer got recovered=%v n=%d", label, recovered, n))
		}
		if wantSiteName != "" && hasSyms && !sawSite {
			panic(fmt.Sprintf("8 %s fault trace over-skipped faulting frame %q (n=%d)", label, wantSiteName, n))
		}
		return n
	}

	nonLeafN := runFaultCase("nonleaf", "hardwareFaultNonLeafSite", hardwareFaultNonLeafSite)
	leafN := runFaultCase("leaf", "", triggerHardwareFaultLeaf)
	return nonLeafN, leafN
}

func main() {
	testIterPullGoexitDeferPanic()
	testSuspendedDirectRecover()
	testDeferThunksAndRangeChain()
	testNestedSupersessionAndTest6()
	testNegativeBoundaryControls()
	testZeroArgDwrapAndPromotedWrappers()
	testReflectMakeFuncAndMethodByNameRecover()
	nonLeafN, leafN := testHardwareFaultDeferCallers()
	fmt.Printf("STRIPPED_NOPCLN_EH_OK FAULT_NONLEAF=%d FAULT_LEAF=%d\n", nonLeafN, leafN)
}
`)

	type modeCase struct {
		name      string
		opt       build.OptLevel
		pcln      build.PCLNMode
		debugInfo bool
		ldFlags   []string
	}
	cases := []modeCase{
		{name: "O0_default", opt: build.OptO0, pcln: build.PCLNEmbedded, debugInfo: true},
		{name: "O0_nopcln", opt: build.OptO0, pcln: build.PCLNNone, debugInfo: true},
		{name: "O0_stripped_nopcln", opt: build.OptO0, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-s", "-w"}},
		{name: "O2_default", opt: build.OptO2, pcln: build.PCLNEmbedded, debugInfo: true},
		{name: "O2_nopcln", opt: build.OptO2, pcln: build.PCLNNone, debugInfo: true},
		{name: "O2_stripped_nopcln", opt: build.OptO2, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-s", "-w"}},
	}
	var mu sync.Mutex
	gotLines := make(map[string]string, len(cases))
	t.Run("modes", func(t *testing.T) {
		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				outBin := filepath.Join(t.TempDir(), "eh_stripped_"+tc.name)
				if spec.IsWindows() {
					outBin += ".exe"
				}
				cfg := build.Config{
					Dir: modDir, OutputPath: outBin, Target: spec, Mode: build.ModeExe,
					OptLevel: tc.opt, GCProfile: "precise", CoroMode: "stackless",
					PCLNMode: tc.pcln, DebugInfo: tc.debugInfo, LDFlags: tc.ldFlags,
				}
				res, err := drv.Build(context.Background(), cfg, ".")
				if err != nil {
					t.Fatalf("Build(%s): %v", tc.name, err)
				}
				gotOut, gotErr := runNativeBinaryStreams(t, res.OutputPath)
				line := strings.TrimSpace(gotOut)
				if !strings.HasPrefix(line, "STRIPPED_NOPCLN_EH_OK FAULT_NONLEAF=") || gotErr != "" {
					t.Fatalf("%s: stdout=%q stderr=%q, want STRIPPED_NOPCLN_EH_OK FAULT_NONLEAF=... / \"\"", tc.name, gotOut, gotErr)
				}
				mu.Lock()
				gotLines[tc.name] = line
				mu.Unlock()
			})
		}
	})
	for _, grp := range [][]string{{"O0_default", "O0_nopcln", "O0_stripped_nopcln"}, {"O2_default", "O2_nopcln", "O2_stripped_nopcln"}} {
		want := gotLines[grp[0]]
		for _, name := range grp[1:] {
			if got := gotLines[name]; want != "" && got != "" && got != want {
				t.Fatalf("%s: fault Callers count diverged from %s: got %q, want %q", name, grp[0], got, want)
			}
		}
	}
}
