package irgate_test

import (
	"context"
	"path/filepath"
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
	"iter"
	"reflect"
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
		s, ok := r.(string)
		if !ok {
			panic("paramDirectRecover non-string recover")
		}
		*out = tag + ":" + s
	}
}

type mvalBox struct {
	prefix string
	got    string
}

//go:noinline
func (b *mvalBox) Rec() {
	if r := recover(); r != nil {
		s, ok := r.(string)
		if !ok {
			panic("mvalBox.Rec non-string recover")
		}
		b.got = b.prefix + ":" + s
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
		println("iter.Pull goexit-panic mismatch")
		panic("iter.Pull goexit-panic mismatch")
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
		panic("dual suspended recover mismatch")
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
		panic("single-body suspended recover mismatch")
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
		panic("param defer mismatch: " + paramOut)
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
		panic("range defer mismatch: " + rangeOut)
	}

	box := &mvalBox{prefix: "m"}
	func() {
		fn := box.Rec
		defer fn()
		defer func() { parkBriefly() }()
		panic("mval-ok")
	}()
	if box.got != "m:mval-ok" {
		panic("mval defer mismatch: " + box.got)
	}
}

// 4. Nested panic supersession + test6 (defer recover() after inner suspended recovery).
func testNestedSupersessionAndTest6() {
	count := 0
	func() {
		defer func() {
			parkBriefly()
			if r := recover(); r != nil {
				panic("expected nil after inner recover")
			}
			count++
		}()
		defer func() {
			parkBriefly()
			if r := recover(); r != "inner" {
				panic("expected inner")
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
		println("nested supersession count", count)
		panic("nested supersession count mismatch")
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
		panic("test6 mismatch")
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
		panic("5a indirect mismatch")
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
		panic("5b single-body indirect mismatch")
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
		panic("5c indirect defer recover mismatch")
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
		panic("5d child/outer mismatch")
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
		panic("5e mval-in-closure indirect mismatch")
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
		panic("5f nested-in-mval indirect mismatch")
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
		panic("5g param-cb-in-mval indirect mismatch")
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
		panic("7a MakeFunc immediate mismatch")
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
		panic("7b MakeFunc suspended mismatch")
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
			panic("7c MakeFunc indirect mismatch")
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
		panic("7d MethodByName immediate mismatch")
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
		panic("7e MethodByName suspended mismatch")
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
			panic("7f MethodByName mismatch: " + method)
		}
	}
}

// 6. Zero-arg non-void $dwrap, $expr method expression,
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
		panic("6a zero-arg $dwrap mismatch")
	}

	// 6b. Method expression on promoted method: f := promotedOuter.Rec; defer f(o) -> $expr.
	o := promotedOuter{mvalBox: &mvalBox{prefix: "expr"}}
	func() {
		f := promotedOuter.Rec
		defer f(o)
		panic("expr-ok")
	}()
	if o.mvalBox.got != "expr:expr-ok" {
		panic("6b promoted $expr mismatch: " + o.mvalBox.got)
	}

	// 6c. Interface holding pointer to anonymous embedding struct: (*struct{ *mvalBox }).Rec.
	abPtr := &mvalBox{prefix: "anonptr"}
	func() {
		var i recIface = &struct{ *mvalBox }{mvalBox: abPtr}
		defer i.Rec()
		panic("anonptr-ok")
	}()
	if abPtr.got != "anonptr:anonptr-ok" {
		panic("6c anon ptr promoted iface mismatch: " + abPtr.got)
	}

	// 6d. Interface holding value anonymous embedding struct: rtti.thunk.(struct{ *mvalBox }).Rec.
	abVal := &mvalBox{prefix: "anonval"}
	func() {
		var iv recIface = struct{ *mvalBox }{mvalBox: abVal}
		defer iv.Rec()
		panic("anonval-ok")
	}()
	if abVal.got != "anonval:anonval-ok" {
		panic("6d anon val promoted iface mismatch: " + abVal.got)
	}
}

func main() {
	testIterPullGoexitDeferPanic()
	testSuspendedDirectRecover()
	testDeferThunksAndRangeChain()
	testNestedSupersessionAndTest6()
	testNegativeBoundaryControls()
	testZeroArgDwrapAndPromotedWrappers()
	testReflectMakeFuncAndMethodByNameRecover()
	println("STRIPPED_NOPCLN_EH_OK")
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
		{name: "O0_nopcln", opt: build.OptO0, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-w"}},
		{name: "O0_stripped_nopcln", opt: build.OptO0, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-s", "-w"}},
		{name: "O2_default", opt: build.OptO2, pcln: build.PCLNEmbedded, debugInfo: true},
		{name: "O2_nopcln", opt: build.OptO2, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-w"}},
		{name: "O2_stripped_nopcln", opt: build.OptO2, pcln: build.PCLNNone, debugInfo: false, ldFlags: []string{"-s", "-w"}},
	}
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
				if got := runNativeBinary(t, res.OutputPath); got != "STRIPPED_NOPCLN_EH_OK" {
					t.Fatalf("%s: output=%q, want STRIPPED_NOPCLN_EH_OK", tc.name, got)
				}
			})
		}
	})
}
