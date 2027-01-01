package lower_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/internal/ssa"
	"github.com/xgo-dev/llgo/target"
)

func TestLowerUsesDirectiveCAllowlistAndNoCFence(t *testing.T) {
	// Include:
	//  1. No-CFence symbols from directive/safety.go (_setjmpex, __vfork, __siglongjmp, llgo_setjmp, savectx).
	//  2. Allowlisted non-blocking libc symbols from directive/safety.go (hypot, strchr, isblank, aligned_alloc).
	//  3. An ordinary blocking external C function (c_user_blocking) that must get $cfence when HasCCallback is true.
	//  4. An exported Go callback so facts.HasCCallback() == true.
	src := `package cgopol

import "unsafe"

//llgo:link cSetjmpEx C._setjmpex
func cSetjmpEx(buf unsafe.Pointer) int32 { return 0 }

//llgo:link cVfork C.__vfork
func cVfork() int32 { return 0 }

//llgo:link cSiglongjmp C.__siglongjmp
func cSiglongjmp(buf unsafe.Pointer, val int32) {}

//llgo:link cLLGoSetjmp C.llgo_setjmp
func cLLGoSetjmp(buf unsafe.Pointer) int32 { return 0 }

//llgo:link cSavectx C.savectx
func cSavectx(buf unsafe.Pointer) int32 { return 0 }

//llgo:link cHypot C.hypot
func cHypot(x, y float64) float64 { return 0 }

//llgo:link cStrchr C.strchr
func cStrchr(s unsafe.Pointer, c int32) unsafe.Pointer { return nil }

//llgo:link cIsblank C.isblank
func cIsblank(c int32) int32 { return 0 }

//llgo:link cAlignedAlloc C.aligned_alloc
func cAlignedAlloc(align, sz uintptr) unsafe.Pointer { return nil }

//llgo:link cUserBlocking C.c_user_blocking
func cUserBlocking(p unsafe.Pointer) int32 { return 0 }

//export ExportTriggerCallback
func ExportTriggerCallback(buf unsafe.Pointer) int32 {
	r := CallNoCFence(buf) + CallBlocking(buf)
	_, _, b, _ := CallAllowlisted(buf)
	_ = CallAllowlistedFuncVal()
	return r + b
}

func CallNoCFence(buf unsafe.Pointer) int32 {
	r := cSetjmpEx(buf) + cVfork() + cLLGoSetjmp(buf) + cSavectx(buf)
	cSiglongjmp(buf, r)
	return r
}

func CallAllowlisted(p unsafe.Pointer) (float64, unsafe.Pointer, int32, unsafe.Pointer) {
	return cHypot(3, 4), cStrchr(p, 65), cIsblank(32), cAlignedAlloc(16, 64)
}

func CallAllowlistedFuncVal() func(float64, float64) float64 {
	return cHypot
}

func CallBlocking(p unsafe.Pointer) int32 {
	return cUserBlocking(p)
}
`
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkg := buildGoIRFromSource(t, "example.com/cgopol", src, spec, directive.ScopeUser)
	facts := ipa.Analyze([]*goir.RawSummary{pkg.Summary()}, ipa.PlanOptions{EntryID: "example.com/cgopol"})
	if !facts.HasCCallback() {
		t.Fatal("expected facts.HasCCallback() == true")
	}

	cgu, err := lower.Run(pkg, facts, lower.Options{
		Target: spec,
		GCCaps: gc.ProfilePrecise.Caps(),
	})
	if err != nil {
		t.Fatalf("lower.Run: %v", err)
	}
	if err := cgu.Verify(); err != nil {
		t.Fatalf("cgu.Verify: %v", err)
	}

	// 1. CallNoCFence must lower all 5 no-CFence symbols directly without $cfence or $site.
	noCFenceFn := cgu.Func("example.com/cgopol.CallNoCFence")
	if noCFenceFn == nil {
		t.Fatal("missing lowered CallNoCFence")
	}
	noCFenceSyms := []string{"_setjmpex", "__vfork", "__siglongjmp", "llgo_setjmp", "savectx"}
	for _, sym := range noCFenceSyms {
		if countCallSym(noCFenceFn, sym) != 1 {
			t.Errorf("CallNoCFence expected 1 direct OpCall to %q, got %d", sym, countCallSym(noCFenceFn, sym))
		}
	}
	for _, fn := range cgu.Funcs {
		if strings.HasSuffix(fn.Spec.Sym, "$cfence") {
			for _, bad := range noCFenceSyms {
				if strings.Contains(fn.Spec.Sym, "."+bad+".") {
					t.Errorf("no-CFence symbol %q unexpectedly emitted CFence wrapper %s", bad, fn.Spec.Sym)
				}
			}
		}
	}
	for _, g := range cgu.Globals {
		if strings.HasSuffix(g.Sym, "$site") {
			for _, bad := range noCFenceSyms {
				if strings.Contains(g.Sym, "."+bad+".") {
					t.Errorf("no-CFence symbol %q unexpectedly emitted CFence site global %s", bad, g.Sym)
				}
			}
		}
	}

	// 2. Ordinary blocking C call must still emit $cfence when HasCCallback is true.
	foundBlockingCFence := false
	for _, fn := range cgu.Funcs {
		if strings.Contains(fn.Spec.Sym, ".c_user_blocking.") && strings.HasSuffix(fn.Spec.Sym, "$cfence") {
			foundBlockingCFence = true
			break
		}
	}
	if !foundBlockingCFence {
		t.Fatal("expected blocking C call c_user_blocking to emit $cfence wrapper under HasCCallback")
	}

	// 3. Allowlisted libc functions lower directly with FlagNoUnwind and zero exitsyscall / ex_root_slot.
	allowFn := cgu.Func("example.com/cgopol.CallAllowlisted")
	if allowFn == nil {
		t.Fatal("missing CallAllowlisted")
	}
	if countCallSym(allowFn, "runtime.exitsyscall") != 0 {
		t.Fatalf("CallAllowlisted must not emit runtime.exitsyscall, got %d", countCallSym(allowFn, "runtime.exitsyscall"))
	}
	seenAllow := make(map[string]bool)
	for bi := range allowFn.NumBlocks() {
		b := allowFn.Block(ssa.BlockID(bi))
		for vi := range b.NumValues() {
			v := allowFn.Value(b.ValueID(vi))
			if v.Op == lir.OpStackAlloc && v.AuxSym == "ex_root_slot" {
				t.Error("CallAllowlisted unexpectedly allocated ex_root_slot for allowlisted non-blocking C calls")
			}
			if v.Op == lir.OpCall {
				seenAllow[v.AuxSym] = true
				if !v.HasFlag(lir.FlagNoUnwind) {
					t.Errorf("allowlisted C call %q missing FlagNoUnwind", v.AuxSym)
				}
			}
		}
	}
	for _, want := range []string{"hypot", "strchr", "isblank", "aligned_alloc"} {
		if !seenAllow[want] {
			t.Errorf("CallAllowlisted missing direct call to %q", want)
		}
	}

	// 4. Funcval wrapper for allowlisted libc function gets AttrNoUnwind and zero exitsyscall.
	wHypot := cgu.Func("hypot$gowrap")
	if wHypot == nil {
		t.Fatal("missing hypot$gowrap")
	}
	if !wHypot.Spec.HasAttr(lir.AttrNoUnwind) {
		t.Fatal("hypot$gowrap missing AttrNoUnwind")
	}
	if countCallSym(wHypot, "runtime.exitsyscall") != 0 {
		t.Fatalf("hypot$gowrap must not emit runtime.exitsyscall, got %d", countCallSym(wHypot, "runtime.exitsyscall"))
	}
}

func TestCGOCallbackUsesTargetDwarfEH(t *testing.T) {
	src := `package cbeh

var cbState int32

//export ExportCB
func ExportCB(x int32) int32 {
	cbState += x
	return cbState
}
`
	cases := []struct {
		name   string
		spec   *target.Spec
		wantEH bool
	}{
		{"linux_amd64_resolved", mustResolve(t, "linux", "amd64"), true},
		{"darwin_arm64_unfinalized", &target.Spec{GOOS: "darwin", GOARCH: "arm64"}, true},
		{"windows_amd64_resolved", mustResolve(t, "windows", "amd64"), true},
		{"windows_amd64_unfinalized", &target.Spec{GOOS: "windows", GOARCH: "amd64"}, true},
		{"wasip1_wasm_unfinalized", &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := buildGoIRFromSource(t, "example.com/cbeh", src, tc.spec, directive.ScopeUser)
			cgu, err := lower.Run(pkg, nil, lower.Options{
				Target: tc.spec,
				GCCaps: gc.ProfilePrecise.Caps(),
			})
			if err != nil {
				t.Fatalf("lower.Run: %v", err)
			}
			w := cgu.Func("ExportCB")
			if w == nil {
				t.Fatal("missing ExportCB wrapper")
			}
			gotEH := countCallSym(w, "runtime.ehBridgeRaiseNative") > 0
			if gotEH != tc.wantEH {
				t.Fatalf("%s: wrapper has ehBridgeRaiseNative=%v, want %v", tc.name, gotEH, tc.wantEH)
			}
		})
	}
}

func mustResolve(t *testing.T, goos, goarch string) *target.Spec {
	t.Helper()
	spec, err := target.Resolve(goos, goarch, "")
	if err != nil {
		t.Fatalf("target.Resolve(%s, %s): %v", goos, goarch, err)
	}
	return spec
}
