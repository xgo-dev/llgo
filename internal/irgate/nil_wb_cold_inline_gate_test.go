package irgate_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
)

const nilWBColdInlineShowcaseSrc = `package main

import "errors"

type Pair struct {
	A int
	B int
}

type BigStruct struct {
	Pad  [4096]byte
	Tail int
}

type PairPtr struct {
	A *int
	B *int
}

var (
	sinkInt int
	sinkErr error
	sinkBuf []byte
)

//go:noinline
func DerefSmall(p *Pair) int {
	return p.B
}

//go:noinline
func DerefBig(p *BigStruct) int {
	return p.Tail
}

type Reader interface {
	Read(n int) int
}

//go:noinline
func CallIface(r Reader) int {
	return r.Read(1)
}

//go:noinline
func CallFunc(f func(int) int) int {
	return f(1)
}

type DensePtrs struct {
	F0, F1, F2, F3 *int
	F4, F5, F6, F7 *int
}

//go:noinline
func NonLoopStore(dst *PairPtr, v *int) {
	dst.A = v
}

//go:noinline
func DenseNonLoopInit(dst *DensePtrs, a, b *int) {
	dst.F0 = a
	dst.F1 = b
	dst.F2 = a
	dst.F3 = b
	dst.F4 = a
	dst.F5 = b
	dst.F6 = a
	dst.F7 = b
}

//go:noinline
func NewPairPtr(a, b *int) *PairPtr {
	return &PairPtr{A: a, B: b}
}

//go:noinline
func LoopStore(dst []*int, v *int) {
	for i := range dst {
		dst[i] = v
	}
}

//go:noinline
func LoopTwoFieldStores(nodes []PairPtr, a, b *int) {
	for i := range nodes {
		nodes[i].A = a
		nodes[i].B = b
	}
}

func smallStep(x int) int {
	return x*3 + 1
}

//go:noinline
func HotLoopCaller(n int) int {
	acc := 0
	for i := 0; i < n; i++ {
		acc += smallStep(i)
	}
	return acc
}

// Multi-use medium allocating helper: must NOT be duplicated into cold
// error-return blocks or init() at -O2.
func makeAllocErr(code int, tag string) error {
	buf := make([]byte, 0, len(tag)+16)
	buf = append(buf, tag...)
	buf = append(buf, ':')
	if code < 0 {
		buf = append(buf, '-')
		code = -code
	}
	buf = append(buf, byte('0'+code%10))
	buf = append(buf, byte('0'+(code/10)%10))
	sinkBuf = buf
	return errors.New(string(buf))
}

//go:noinline
func ColdErrorCallerA(x int) (int, error) {
	if x < 0 {
		return 0, makeAllocErr(x, "negA")
	}
	return x + 1, nil
}

//go:noinline
func ColdErrorCallerB(x int) (int, error) {
	if x < 0 {
		return 0, makeAllocErr(x, "negB")
	}
	return x + 2, nil
}

func init() {
	sinkErr = makeAllocErr(1, "init")
}

type dummyReaderA struct{ v int }

func (d *dummyReaderA) Read(n int) int { return d.v + n }

type dummyReaderB struct{ v int }

func (d *dummyReaderB) Read(n int) int { return d.v * n }

func main() {
	p := &Pair{A: 1, B: 2}
	b := &BigStruct{Tail: 9}
	x, y := 10, 20
	pp := NewPairPtr(&x, &y)
	NonLoopStore(pp, &y)
	DenseNonLoopInit(&DensePtrs{}, &x, &y)
	s := []*int{&x, &y}
	LoopStore(s, &x)
	ns := []PairPtr{{A: &x, B: &y}}
	LoopTwoFieldStores(ns, &y, &x)
	v1, _ := ColdErrorCallerA(3)
	v2, _ := ColdErrorCallerB(4)
	sinkInt = DerefSmall(p) + DerefBig(b) + CallIface(&dummyReaderA{v: 3}) + CallIface(&dummyReaderB{v: 4}) + CallFunc(smallStep) + HotLoopCaller(8) + v1 + v2
}
`

func TestIRGate_ImplicitNilWBAndColdInline(t *testing.T) {
	t.Parallel()
	_, be := requireNativeToolchain(t)
	drv := sharedTestDriver(t)
	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/nilwbinl\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", nilWBColdInlineShowcaseSrc)

	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:       dir,
		Target:    linSpec,
		OptLevel:  build.OptO2,
		GCProfile: "precise",
		CoroMode:  "stackless",
		TrimPath:  true,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(linux/amd64 -O2): %v", err)
	}
	if err := verifyArtifactsParallel(be.ClangPath(), arts); err != nil {
		t.Fatalf("opt verify failed: %v", err)
	}

	mainMod := parseIRModule(arts["main"].IR)
	if poison := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"main": mainMod}); len(poison) > 0 {
		t.Fatalf("poison/undef: %s", strings.Join(poison, "; "))
	}

	// 1. Implicit HW nil check: < 4096 deref, iface call, and func call emit 0 nil traps; >= 4096 keeps explicit panicNil.
	for _, sym := range []string{"main.DerefSmall", "main.CallIface", "main.CallFunc"} {
		fn := mainMod.funcs[sym]
		if fn == nil {
			t.Fatalf("missing %s", sym)
		}
		if strings.Contains(fn.raw, "runtime.checkNil") || strings.Contains(fn.raw, "runtime.panicNil") {
			t.Fatalf("%s must elide explicit nil check via HW page-0 fault:\n%s", sym, fn.raw)
		}
		if !strings.Contains(fn.raw, "load volatile ") {
			t.Fatalf("%s implicit HW nil-check load must be volatile to prevent LLVM DCE/poison folding:\n%s", sym, fn.raw)
		}
	}
	derefBig := mainMod.funcs["main.DerefBig"]
	if derefBig == nil || !strings.Contains(derefBig.raw, `"runtime.panicNil"`) {
		t.Fatalf("DerefBig (offset >= 4096) must retain explicit runtime.panicNil:\n%v", derefBig)
	}

	// 2. Write barrier policy:
	//   - Small hot non-loop (NonLoopStore, < 8 WBs) keeps compact inline bit-0 WB.
	//   - Fresh 2-ptr struct (NewPairPtr) coalesces 2 stores into 1 Range WB.
	//   - WB-dense non-loop (DenseNonLoopInit, >= 8 WBs) and cold init() outline via preserve_mostcc Check.
	//   - Loop single store keeps inline WB; loop 2-field stores coalesce under 1 gcPhase load via Cond.
	nonLoopWB := mainMod.funcs["main.NonLoopStore"]
	if nonLoopWB == nil || !strings.Contains(nonLoopWB.raw, `"__llgo.inline.gcWriteBarrier"`) {
		t.Fatalf("NonLoopStore (< 8 non-loop WBs) must keep inline fast-path WB:\n%v", nonLoopWB)
	}
	denseWB := mainMod.funcs["main.DenseNonLoopInit"]
	if denseWB == nil || strings.Count(denseWB.raw, `"__llgo.pm.gcWriteBarrierCheck"`) != 8 ||
		strings.Contains(denseWB.raw, `"__llgo.inline.gcWriteBarrier`) {
		t.Fatalf("DenseNonLoopInit (>= 8 non-loop WBs) must outline via preserve_mostcc gcWriteBarrierCheck:\n%v", denseWB)
	}
	newPair := mainMod.funcs["main.NewPairPtr"]
	if newPair == nil || strings.Count(newPair.raw, `"__llgo.inline.gcWriteBarrierRange"`) != 1 ||
		strings.Contains(newPair.raw, `"__llgo.inline.gcWriteBarrier"`) {
		t.Fatalf("NewPairPtr must coalesce 2 fresh pointer stores into 1 gcWriteBarrierRange:\n%v", newPair)
	}
	loopStore := mainMod.funcs["main.LoopStore"]
	if loopStore == nil || !strings.Contains(loopStore.raw, `"__llgo.inline.gcWriteBarrier"`) {
		t.Fatalf("LoopStore must keep inline loop write barrier:\n%v", loopStore)
	}
	loopTwo := mainMod.funcs["main.LoopTwoFieldStores"]
	if loopTwo == nil || strings.Count(loopTwo.raw, `"__llgo.inline.gcWriteBarrierCond"`) != 2 ||
		strings.Count(loopTwo.raw, `@"runtime.gcPhase"`) != 1 {
		t.Fatalf("LoopTwoFieldStores must coalesce both loop WBs under 1 runtime.gcPhase load:\n%v", loopTwo)
	}

	// 3. Hot/cold -O2 inlining: hot loop inlines smallStep; cold error-return & init() do not duplicate makeAllocErr.
	hotLoop := mainMod.funcs["main.HotLoopCaller"]
	if hotLoop == nil || strings.Contains(hotLoop.raw, `"main.smallStep"`) {
		t.Fatalf("HotLoopCaller must inline smallStep inside loop:\n%v", hotLoop)
	}
	for _, sym := range []string{"main.ColdErrorCallerA", "main.ColdErrorCallerB", "main.init"} {
		fn := mainMod.funcs[sym]
		if fn == nil || !strings.Contains(fn.raw, `"main.makeAllocErr"`) {
			t.Fatalf("%s must NOT duplicate multi-use allocating helper main.makeAllocErr:\n%v", sym, fn)
		}
	}

	// 4. Target & sanitizer safety: -race, Wasm, and baremetal MUST keep explicit panicNil on DerefSmall.
	for _, tc := range []struct {
		name      string
		goos      string
		goarch    string
		preset    string
		race      bool
		gcProfile string
		coroMode  string
	}{
		{name: "linux_amd64_race", goos: "linux", goarch: "amd64", race: true, gcProfile: "precise", coroMode: "stackless"},
		{name: "wasip1_wasm", goos: "wasip1", goarch: "wasm", gcProfile: "precise", coroMode: "stackless"},
		{name: "cortex_m3_baremetal", preset: "cortex-m3", gcProfile: "none", coroMode: "none"},
	} {
		tc := tc
		t.Run("explicit_nil_"+tc.name, func(t *testing.T) {
			t.Parallel()
			sp, err := target.Resolve(tc.goos, tc.goarch, tc.preset)
			if err != nil {
				t.Fatalf("target.Resolve(%s): %v", tc.name, err)
			}
			cfg := build.Config{
				Dir:       dir,
				Target:    sp,
				OptLevel:  build.OptO2,
				GCProfile: tc.gcProfile,
				CoroMode:  tc.coroMode,
				Race:      tc.race,
				TrimPath:  true,
			}
			subArts, _, err := drv.InspectPackages(context.Background(), cfg, false, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s): %v", tc.name, err)
			}
			subMod := parseIRModule(subArts["main"].IR)
			fn := subMod.funcs["main.DerefSmall"]
			if fn == nil || !strings.Contains(fn.raw, `"runtime.panicNil"`) {
				t.Fatalf("%s: DerefSmall MUST retain explicit runtime.panicNil:\n%v", tc.name, fn)
			}
		})
	}

	// 5. Golden normalized IR snapshot gate.
	snap := buildFullIRSnapshot(mainMod, []string{
		"main.DerefSmall",
		"main.DerefBig",
		"main.CallIface",
		"main.CallFunc",
		"main.NonLoopStore",
		"main.DenseNonLoopInit",
		"main.NewPairPtr",
		"main.LoopStore",
		"main.LoopTwoFieldStores",
		"main.HotLoopCaller",
		"main.ColdErrorCallerA",
		"main.init",
	})
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "nil_wb_cold_inline.ir.snap"), snap)
}

func TestE2E_ImplicitNilCheckDeferRecover(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/impnilrun\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", `package main

import (
	"fmt"
	"runtime"
	"strings"
)

type Pair struct {
	A int
	B int
}

type BigStruct struct {
	Pad  [4096]byte
	Tail int
}

var sink int

//go:noinline
func slowHelper(x int) int {
	sink += x
	return sink
}

//go:noinline
func leafLoad(p *Pair) int {
	return p.B
}

//go:noinline
func shrinkWrappedLoad(p *Pair, takeSlow bool) int {
	if takeSlow {
		return slowHelper(1) + 1
	}
	return p.B
}

//go:noinline
func leafStore(p *Pair, v int) {
	p.B = v
}

//go:noinline
func bigStructLoad(p *BigStruct) int {
	return p.Tail
}

//go:noinline
func deadLoad(p *Pair) {
	_ = p.B
}

func checkNilPanic(label string, fn func()) {
	var rec any
	func() {
		defer func() { rec = recover() }()
		fn()
	}()
	if rec == nil {
		panic(label + ": expected nil deref panic, got nil")
	}
	err, ok := rec.(runtime.Error)
	if !ok || !strings.Contains(err.Error(), "invalid memory address") {
		panic(fmt.Sprintf("%s: unexpected panic %T (%v)", label, rec, rec))
	}
	if _, hasAddr := rec.(interface{ Addr() uintptr }); hasAddr {
		panic(fmt.Sprintf("%s: normal nil deref must not implement Addr()", label))
	}
}

type Node struct {
	Tag  int
	Next *Node
}

type Runner interface {
	Run(int) int
}

//go:noinline
func nilIfaceCall(r Runner) int {
	return r.Run(1)
}

//go:noinline
func nilFuncCall(f func(int) int) int {
	return f(1)
}

//go:noinline
func nilPtrFieldStore(n *Node, child *Node) {
	n.Next = child
}

//go:noinline
func deferSameFuncWithInvoke(p *Pair) (rec any) {
	defer func() { rec = recover() }()
	slowHelper(1)
	return p.B
}

//go:noinline
func condDerefNoSink(p *Pair, cond bool) int {
	ok := p.B >= 0
	if !cond || !ok {
		return 5
	}
	return 6
}

func main() {
	checkNilPanic("leafLoad", func() { sink = leafLoad(nil) })
	checkNilPanic("leafLoadUnused", func() { _ = leafLoad(nil) })
	checkNilPanic("condDerefNoSink", func() { _ = condDerefNoSink(nil, false) })
	checkNilPanic("shrinkWrappedLoad", func() { sink = shrinkWrappedLoad(nil, false) })
	checkNilPanic("leafStore", func() { leafStore(nil, 7) })
	checkNilPanic("bigStructLoad", func() { sink = bigStructLoad(nil) })
	checkNilPanic("deadLoad", func() { deadLoad(nil) })
	checkNilPanic("nilIfaceCall", func() { sink = nilIfaceCall(nil) })
	checkNilPanic("nilFuncCall", func() { sink = nilFuncCall(nil) })
	child := &Node{Tag: 1}
	runtime.GC()
	checkNilPanic("nilPtrFieldStore", func() { nilPtrFieldStore(nil, child) })
	checkNilPanic("directDeferSameFunc", func() {
		var p *Pair
		_ = p.B
	})
	if rec := deferSameFuncWithInvoke(nil); rec == nil {
		panic("deferSameFuncWithInvoke: expected recover() to catch nil deref")
	}
	fmt.Println("IMPLICIT_NIL_RECOVER_OK")
}
`)

	for _, tc := range []struct {
		name    string
		opt     build.OptLevel
		ldFlags []string
	}{
		{name: "O0", opt: build.OptO0},
		{name: "O2", opt: build.OptO2},
		{name: "O2_stripped", opt: build.OptO2, ldFlags: []string{"-s", "-w"}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			outBin := filepath.Join(t.TempDir(), "impnil_"+tc.name)
			if spec.IsWindows() {
				outBin += ".exe"
			}
			res, err := drv.Build(context.Background(), build.Config{
				Dir:        dir,
				OutputPath: outBin,
				Target:     spec,
				Mode:       build.ModeExe,
				OptLevel:   tc.opt,
				GCProfile:  "precise",
				CoroMode:   "stackless",
				LDFlags:    tc.ldFlags,
			}, ".")
			if err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}
			out, errOut := runNativeBinaryStreams(t, res.OutputPath)
			if errOut != "" || strings.TrimSpace(out) != "IMPLICIT_NIL_RECOVER_OK" {
				t.Fatalf("%s (%s/%s): stdout=%q stderr=%q", tc.name, runtime.GOOS, runtime.GOARCH, out, errOut)
			}
		})
	}
}

func TestIRGate_StructuralNilAndWBDensityCeiling(t *testing.T) {
	t.Parallel()
	_, be := requireNativeToolchain(t)
	drv := sharedTestDriver(t)
	linSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(linux/amd64): %v", err)
	}

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/densitygate\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", `package main

import (
	"encoding/json"
	"fmt"
	"text/template"
)

type Item struct {
	Name string
	Vals []int
}

func main() {
	raw, _ := json.Marshal(Item{Name: "x", Vals: []int{1, 2, 3}})
	var it Item
	_ = json.Unmarshal(raw, &it)
	t := template.Must(template.New("t").Parse("{{.Name}}"))
	fmt.Println(t.Name(), it.Name)
}
`)

	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:       dir,
		Target:    linSpec,
		OptLevel:  build.OptO2,
		GCProfile: "precise",
		CoroMode:  "stackless",
		TrimPath:  true,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages: %v", err)
	}
	if err := verifyArtifactsParallel(be.ClangPath(), arts); err != nil {
		t.Fatalf("opt verify failed: %v", err)
	}

	var checkNilCalls, panicNilCalls, inlineWBCalls, pmCheckWBCalls int
	for pkgPath, art := range arts {
		if pkgPath == "runtime" || art == nil {
			continue
		}
		checkNilCalls += strings.Count(art.IR, `call void @"runtime.checkNil"`) + strings.Count(art.IR, `invoke void @"runtime.checkNil"`)
		panicNilCalls += strings.Count(art.IR, `call void @"runtime.panicNil"`) + strings.Count(art.IR, `invoke void @"runtime.panicNil"`)
		inlineWBCalls += strings.Count(art.IR, `call void @"__llgo.inline.gcWriteBarrier`)
		pmCheckWBCalls += strings.Count(art.IR, `call preserve_mostcc void @"__llgo.pm.gcWriteBarrierCheck"`) +
			strings.Count(art.IR, `call preserve_mostcc void @"__llgo.pm.gcWriteBarrierRangeCheck"`)
	}
	t.Logf("density gate (json+template+fmt): checkNil=%d panicNil=%d inlineWB=%d pmCheckWB=%d",
		checkNilCalls, panicNilCalls, inlineWBCalls, pmCheckWBCalls)
	if checkNilCalls != 0 {
		t.Fatalf("expected 0 legacy runtime.checkNil calls in non-runtime packages, got %d", checkNilCalls)
	}
	if panicNilCalls > 1050 {
		t.Fatalf("explicit runtime.panicNil count regressed: got %d, ceiling 1050", panicNilCalls)
	}
	if pmCheckWBCalls < 340 {
		t.Fatalf("expected cold/$resume/dense non-loop write barriers to route through preserve_mostcc gcWriteBarrier*Check, got %d (floor 340)", pmCheckWBCalls)
	}
	if inlineWBCalls > 720 {
		t.Fatalf("inline WB count regressed: got %d, ceiling 720", inlineWBCalls)
	}
}
