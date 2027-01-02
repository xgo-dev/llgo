package irgate_test

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/lower"
	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

const coreMechanismProbeSrc = `package main

import (
	"runtime"
	"unsafe"
)

//llgo:nonblocking
//go:linkname cmFastTick C.cm_fast_tick
func cmFastTick(x int64) int64

//llgo:cdecl
type cmCmp func(a, b unsafe.Pointer) int32

//go:linkname cmInvokeCmp C.cm_invoke_cmp
func cmInvokeCmp(a, b unsafe.Pointer, cmp cmCmp) int32

type cmPairPtr struct {
	a, b, c, d *int
}

type cmNoScan64 struct {
	d [8]uint64
}

type cmDensePtrs struct {
	f0, f1, f2, f3 *int
	f4, f5, f6, f7 *int
}

type cmBigStruct struct {
	pad  [4096]byte
	tail int
}

var (
	cmAnchor  int = 7
	cmSinkI   int
	cmSinkI64 int64
	cmSinkB   bool
	cmSinkP   *cmPairPtr
	cmSinkN   *cmNoScan64
)

//go:noinline
func AllocSmallScan(p *int) *cmPairPtr {
	return &cmPairPtr{a: &cmAnchor, b: p, c: &cmAnchor, d: p}
}

//go:noinline
func AllocSmallNoScan(v uint64) *cmNoScan64 {
	o := &cmNoScan64{}
	o.d[0] = v
	o.d[7] = v * 3
	return o
}

//go:noinline
func WriteBarrierSingle(dst *cmPairPtr, v *int) {
	dst.a = v
}

//go:noinline
func WriteBarrierDense(dst *cmDensePtrs, a, b *int) {
	dst.f0 = a
	dst.f1 = b
	dst.f2 = a
	dst.f3 = b
	dst.f4 = a
	dst.f5 = b
	dst.f6 = a
	dst.f7 = b
}

//go:noinline
func DerefBig(p *cmBigStruct) int {
	return p.tail
}

//go:noinline
func PureNoPanicCompute(a, b int) int {
	sum := 0
	for i := 0; i < b; i++ {
		sum += a*3 + i
	}
	return sum
}

//go:noinline
func CallNoPanicStrEq(a, b string) bool {
	return a == b
}

//go:noinline
func MayPanicLeaf(x int) int {
	if x < 0 {
		panic("cm-neg")
	}
	return x + 1
}

//go:noinline
func DeferNoRecover(x int) int {
	defer func() {
		cmSinkI += x
	}()
	return MayPanicLeaf(x)
}

//go:noinline
func DeferRecover(x int) (res int) {
	defer func() {
		if r := recover(); r != nil {
			res = -1
		}
	}()
	return MayPanicLeaf(x)
}

//go:noinline
func NonBlockingCCall(x int64) int64 {
	return cmFastTick(x) + 1
}

func pureLeafCmp(a, b unsafe.Pointer) int32 {
	return *(*int32)(a) - *(*int32)(b)
}

//export ExportPureScalar
func ExportPureScalar(a, b int32) int32 {
	return a*3 + b
}

func main() {
	var x, y int32 = 1, 2
	cmSinkP = AllocSmallScan(&cmAnchor)
	cmSinkN = AllocSmallNoScan(9)
	WriteBarrierSingle(cmSinkP, &cmAnchor)
	WriteBarrierDense(&cmDensePtrs{}, &cmAnchor, &cmAnchor)
	cmSinkI += DerefBig(&cmBigStruct{tail: 3})
	cmSinkI += PureNoPanicCompute(5, 4)
	cmSinkB = CallNoPanicStrEq("ab", "cd")
	cmSinkI += DeferNoRecover(cmSinkI)
	cmSinkI += DeferRecover(cmSinkI - 10)
	cmSinkI64 += NonBlockingCCall(cmSinkI64)
	cmSinkI += int(cmInvokeCmp(unsafe.Pointer(&x), unsafe.Pointer(&y), pureLeafCmp))
	cmSinkI += int(ExportPureScalar(x, y))
	go func() {
		runtime.Gosched()
	}()
	runtime.Gosched()
}
`

const coreMechanismRaceProbeSrc = `package main

import (
	"bytes"
	"os"
	"os/exec"
	"os/signal"
	"runtime/pprof"
)

func main() {
	if os.Getenv("RUN_CM_RACE") != "" {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, os.Interrupt)
		var buf bytes.Buffer
		_ = pprof.StartCPUProfile(&buf)
		_ = exec.Command("/bin/true").Run()
		pprof.StopCPUProfile()
		signal.Stop(ch)
	}
}
`

type compiledCoreMechTarget struct {
	info    asmTargetInfo
	spec    *target.Spec
	mainIR  *parsedIRFull
	rtIR    *parsedIRFull
	mainAsm *parsedAsmModule
	rtAsm   *parsedAsmModule
}

func enforceAsmContracts(t *testing.T, asmMod *parsedAsmModule, irMod *parsedIRFull, contracts []asmFuncContract) {
	t.Helper()
	for _, c := range contracts {
		errs := checkAsmFuncContract(asmMod, irMod, c)
		if len(errs) == 0 {
			continue
		}
		var diag strings.Builder
		for _, e := range errs {
			diag.WriteString(e)
			diag.WriteByte('\n')
		}
		if fn := asmMod.funcs[c.Sym]; fn != nil {
			limit := min(len(fn.insts), 40)
			fmt.Fprintf(&diag, "--- %s asm (%d insts, calls=%v) ---\n", c.Sym, len(fn.insts), fn.uniqueCallSyms())
			for i := 0; i < limit; i++ {
				fmt.Fprintf(&diag, "  %02d: %s\n", i, fn.insts[i])
			}
		}
		t.Error(diag.String())
	}
}

func enforceIRGlobalContracts(t *testing.T, irMod *parsedIRFull, targetName string, contracts []irGlobalContract) {
	t.Helper()
	for _, c := range contracts {
		for _, e := range checkIRGlobalContract(irMod, targetName, c) {
			t.Error(e)
		}
	}
}

func enforceIRDeclContracts(t *testing.T, irMod *parsedIRFull, targetName string, contracts []irDeclContract) {
	t.Helper()
	for _, c := range contracts {
		for _, e := range checkIRDeclContract(irMod, targetName, c) {
			t.Error(e)
		}
	}
}

func compileCoreMechArtifactToAsm(t *testing.T, be *llvm.Backend, spec *target.Spec, ti asmTargetInfo, irText string, opt backend.OptLevel, race bool) *parsedAsmModule {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	asm, stderr, err := be.CompileIRToAsm(ctx, irText, backend.Options{
		Target:   spec,
		OptLevel: opt,
		Race:     race,
	})
	if err != nil {
		if strings.Contains(stderr, "unable to create target") || strings.Contains(stderr, "unknown target") {
			t.Skipf("clang lacks cross-target %s", spec.Triple)
		}
		t.Fatalf("CompileIRToAsm(%s): %v\n%s", ti.name, err, stderr)
	}
	return parseTargetAsm(asm, ti)
}

func compileCoreMechTarget(t *testing.T, drv *dag.Driver, be *llvm.Backend, dir string, ti asmTargetInfo) *compiledCoreMechTarget {
	t.Helper()
	spec, err := target.Resolve(ti.goos, ti.goarch, "")
	if err != nil {
		t.Fatalf("target.Resolve(%s): %v", ti.name, err)
	}
	ti.triple = spec.Triple
	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:       dir,
		Target:    spec,
		OptLevel:  build.OptO2,
		GCProfile: "precise",
		CoroMode:  "stackless",
		TrimPath:  true,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(%s): %v", ti.name, err)
	}
	mainArt, rtArt := arts["main"], arts["runtime"]
	if mainArt == nil || rtArt == nil {
		t.Fatalf("%s: missing artifacts (main=%v runtime=%v)", ti.name, mainArt != nil, rtArt != nil)
	}
	return &compiledCoreMechTarget{
		info:    ti,
		spec:    spec,
		mainIR:  parseIRFull(mainArt.IR),
		rtIR:    parseIRFull(rtArt.IR),
		mainAsm: compileCoreMechArtifactToAsm(t, be, spec, ti, mainArt.IR, backend.OptO2, false),
		rtAsm:   compileCoreMechArtifactToAsm(t, be, spec, ti, rtArt.IR, backend.OptO2, false),
	}
}

func reSwiftselfOffset(ti asmTargetInfo, off int64) *regexp.Regexp {
	if ti.arch == asmArchARM64 {
		return regexp.MustCompile(fmt.Sprintf(`\[x20,\s*#%d\]`, off))
	}
	return regexp.MustCompile(fmt.Sprintf(`(?:^|[^0-9-])%d\(%s\)`, off, `%r13`))
}

func reAnyNonFPRegOffset(ti asmTargetInfo, off int64) *regexp.Regexp {
	if ti.arch == asmArchARM64 {
		return regexp.MustCompile(fmt.Sprintf(`\[x(?:[0-9]|1[0-9]|2[0-8]|30),\s*#%d\]`, off))
	}
	return regexp.MustCompile(fmt.Sprintf(`(?:^|[^0-9-])%d\(%s(?:ax|bx|cx|dx|si|di|8|9|10|11|12|13|14|15)\)`, off, `%r`))
}

func reNonSwiftselfNonFPRegOffset(ti asmTargetInfo, off int64) *regexp.Regexp {
	if ti.arch == asmArchARM64 {
		return regexp.MustCompile(fmt.Sprintf(`\[x(?:[0-9]|1[0-9]|2[1-8]|30),\s*#%d\]`, off))
	}
	return regexp.MustCompile(fmt.Sprintf(`(?:^|[^0-9-])%d\(%s(?:ax|bx|cx|dx|si|di|8|9|10|11|12|14|15)\)`, off, `%r`))
}

func reSTWFrameCall(ti asmTargetInfo) *regexp.Regexp {
	if ti.arch == asmArchARM64 {
		return regexp.MustCompile(`\bbl\s+"?_?runtime\.rtSaveSTWFrame"?\b`)
	}
	return regexp.MustCompile(`\bcallq?\s+"?runtime\.rtSaveSTWFrame"?\b`)
}

func reReleaseStoreIdle(ti asmTargetInfo) *regexp.Regexp {
	if ti.arch == asmArchARM64 {
		return regexp.MustCompile(`\bstlr\s+w\d+,\s*\[x\d+\]`)
	}
	return regexp.MustCompile(`\bxchgl\s+%e[a-z]+,\s*\(%r[a-z0-9]+\)`)
}

func reWBCheckFastInst(ti asmTargetInfo) *regexp.Regexp {
	if ti.arch == asmArchARM64 {
		return regexp.MustCompile(`\btbnz\s+w\d+,\s*#0,`)
	}
	return regexp.MustCompile(`\btestb\s+\$1,`)
}

func reTLSPtrReturnInst(ti asmTargetInfo) *regexp.Regexp {
	if ti.arch == asmArchARM64 {
		return regexp.MustCompile(`\bmov\s+x0,\s*x20\b`)
	}
	return regexp.MustCompile(`\bmovq\s+%r13,\s*%rax\b`)
}

func verifyRTContractRegistryAnchors(t *testing.T) {
	t.Helper()
	checks := []struct {
		sym  string
		mask rtcontract.SymAttr
	}{
		{"runtime.tlsPtr", rtcontract.AttrNoPanic | rtcontract.AttrNoSafepoint},
		{"runtime.ehTakeUnwind", rtcontract.AttrNoPanic | rtcontract.AttrNoSafepoint},
		{"runtime.memequal", rtcontract.AttrNoPanic | rtcontract.AttrNoSafepoint | rtcontract.AttrReadOnly},
		{"runtime.gcAlloc", rtcontract.AttrNoPanic | rtcontract.AttrAlloc | rtcontract.AttrRetNonNull},
		{"runtime.gcAllocNoScan", rtcontract.AttrNoPanic | rtcontract.AttrAlloc | rtcontract.AttrRetNonNull},
		{"runtime.gcAllocObjectSlow", rtcontract.AttrNoPanic | rtcontract.AttrRetNonNull},
		{"runtime.preemptPoll", rtcontract.AttrNoPanic | rtcontract.AttrCold},
		{"runtime.panicNil", rtcontract.AttrDirectPanic | rtcontract.AttrNoReturn | rtcontract.AttrCold},
		{"runtime.gopanic", rtcontract.AttrDirectPanic | rtcontract.AttrNoReturn | rtcontract.AttrCold},
		{"runtime.rtProfRecordSample", rtcontract.AttrNoPanic | rtcontract.AttrNoSafepoint},
	}
	for _, tc := range checks {
		if !rtcontract.HasAttr(tc.sym, tc.mask) {
			t.Errorf("rtcontract drift: %s missing expected attribute mask %#x", tc.sym, uint32(tc.mask))
		}
	}
}

func verifyCoreMechTargetContracts(t *testing.T, ct *compiledCoreMechTarget) {
	t.Helper()
	ti := ct.info
	tls := gc.TLSLayoutForTarget(ti.wordSize, ti.addrSize)
	bin32, _, ok32 := gc.TLABSmallBin(32, false)
	bin64, _, ok64 := gc.TLABSmallBin(64, true)
	if !ok32 || !ok64 {
		t.Fatalf("%s: unexpected TLABSmallBin miss (32B=%v, 64B=%v)", ti.name, ok32, ok64)
	}
	cur32Off, end32Off := gc.TLABCurOffset(bin32, ti.addrSize), gc.TLABEndOffset(bin32, ti.addrSize)
	cur64Off, end64Off := gc.TLABCurOffset(bin64, ti.addrSize), gc.TLABEndOffset(bin64, ti.addrSize)
	hasPM := lower.TargetSupportsPreserveMostCC(ct.spec)

	// A. Runtime Globals & TLS Declaration Contract.
	enforceIRGlobalContracts(t, ct.rtIR, ti.name+"/runtime", []irGlobalContract{
		{Sym: "runtime.gTLS", TLSModel: "initialexec", MinAlign: int(tls.Align), MustContain: []string{"hidden", "thread_local(initialexec)"}},
	})
	enforceIRGlobalContracts(t, ct.mainIR, ti.name+"/main", []irGlobalContract{
		{Sym: "runtime.gTLS", TLSModel: "initialexec", MustContain: []string{"external", "thread_local(initialexec)"}},
	})
	forbidTLSBoot := []string{"__tls_get_addr", "___tlv_bootstrap", "__tlv_bootstrap", "_tlv_get_addr"}
	var forbidDarwinTLV []*regexp.Regexp
	if ti.format == asmFormatMachO {
		forbidDarwinTLV = []*regexp.Regexp{regexp.MustCompile(`TLVPPAGE`)}
	}
	enforceAsmContracts(t, ct.rtAsm, ct.rtIR, []asmFuncContract{
		{
			Sym: "runtime.tlsPtr", MustNotCall: forbidTLSBoot, MustMatchInst: []*regexp.Regexp{reTLSPtrReturnInst(ti)},
			MustNotMatchInst: forbidDarwinTLV, MaxInsts: 10, IRAttrs: []string{"nounwind", "swiftself"},
		},
		{
			Sym: "runtime.Gosched", MustNotCall: forbidTLSBoot, MustNotMatchInst: forbidDarwinTLV, IRAttrs: []string{"swiftself"},
		},
		{
			Sym: "runtime.cgocallbackExit", MustNotCall: forbidTLSBoot, MustNotCallPrefix: []string{"runtime.gcPush", "runtime.gcAlloc"},
			MustNotMatchInst: forbidDarwinTLV, IRAttrs: []string{"swiftself"},
		},
	})

	// B. Core Runtime Declaration & Attribute Contract (rtcontract consistency).
	mainDecls := []irDeclContract{
		{Sym: "runtime.panicNil", RequireDeclOnly: true, IRAttrs: []string{"cold"}},
		{Sym: "runtime.gopanic", RequireDeclOnly: true, IRAttrs: []string{"cold"}},
		{Sym: "runtime.preemptPoll", RequireDeclOnly: true, IRAttrs: []string{"cold", "nounwind"}},
		{Sym: "runtime.gcAlloc", RequireDeclOnly: true, IRAttrs: []string{"nonnull", "nounwind"}},
		{Sym: "runtime.gcAllocNoScan", RequireDeclOnly: true, IRAttrs: []string{"nonnull", "nounwind"}},
		{Sym: "runtime.memequal", RequireDeclOnly: true, IRAttrs: []string{"nounwind", "memory(read)"}},
	}
	if hasPM {
		mainDecls = append(mainDecls,
			irDeclContract{Sym: "__llgo.pm.gcAlloc", IRAttrs: []string{"preserve_mostcc", "cold", "noinline", "nounwind", "nonnull"}},
			irDeclContract{Sym: "__llgo.pm.gcAllocNoScan", IRAttrs: []string{"preserve_mostcc", "cold", "noinline", "nounwind", "nonnull"}},
			irDeclContract{Sym: "__llgo.pm.gcWriteBarrier", IRAttrs: []string{"preserve_mostcc", "cold", "noinline", "nounwind"}},
			irDeclContract{Sym: "__llgo.pm.gcWriteBarrierCheck", IRAttrs: []string{"preserve_mostcc", "cold", "noinline", "nounwind"}},
		)
	}
	enforceIRDeclContracts(t, ct.mainIR, ti.name+"/main", mainDecls)
	enforceIRDeclContracts(t, ct.rtIR, ti.name+"/runtime", []irDeclContract{
		{Sym: "runtime.rtSaveSTWFrame", IRAttrs: []string{"noinline", "nounwind", `"frame-pointer"="all"`}},
		{Sym: "runtime.gcAllocObjectSlow", IRAttrs: []string{"noinline", "nonnull", "nounwind"}},
	})

	// C, E, F. Inline TLAB, Write Barrier, Return-Flag EH, Defer, Non-Blocking CGo & Leaf Callbacks.
	allocScanCall, allocNoScanCall, wbSingleCall, wbDenseCall := "runtime.gcAlloc", "runtime.gcAllocNoScan", "runtime.gcWriteBarrier", "runtime.gcWriteBarrier"
	allocScanForbid := []string{"malloc", "free", "memset", "pthread_mutex_lock", "__tls_get_addr", "___tlv_bootstrap"}
	allocNoScanForbid := []string{"malloc", "free", "memset", "pthread_mutex_lock", "__tls_get_addr", "___tlv_bootstrap"}
	wbSingleForbid := []string{"malloc", "free", "memset", "pthread_mutex_lock", "runtime.gcAlloc", "runtime.gcAllocNoScan"}
	wbDenseForbid := []string{"malloc", "free", "memset", "pthread_mutex_lock"}
	if hasPM {
		allocScanCall, allocNoScanCall = "__llgo.pm.gcAlloc", "__llgo.pm.gcAllocNoScan"
		wbSingleCall, wbDenseCall = "__llgo.pm.gcWriteBarrier", "__llgo.pm.gcWriteBarrierCheck"
		allocScanForbid = append(allocScanForbid, "runtime.gcAlloc")
		allocNoScanForbid = append(allocNoScanForbid, "runtime.gcAllocNoScan", "runtime.gcAlloc")
		wbSingleForbid = append(wbSingleForbid, "runtime.gcWriteBarrier")
		wbDenseForbid = append(wbDenseForbid, "runtime.gcWriteBarrier", "__llgo.pm.gcWriteBarrier")
	}

	forbidNativeEH := []string{"_Unwind_Resume", "_Unwind_RaiseException", "_Unwind_ForcedUnwind", "setjmp", "sigsetjmp", "_setjmp"}
	enforceAsmContracts(t, ct.mainAsm, ct.mainIR, []asmFuncContract{
		{
			Sym: "main.AllocSmallScan", MustCall: []string{allocScanCall}, MustNotCall: allocScanForbid,
			MustMatchInst: []*regexp.Regexp{reNonSwiftselfNonFPRegOffset(ti, end32Off)},
			InstOrder:     []*regexp.Regexp{reSwiftselfOffset(ti, tls.MCacheOffset), reNonSwiftselfNonFPRegOffset(ti, cur32Off)},
			MaxInsts:      60,
		},
		{
			Sym: "main.AllocSmallNoScan", MustCall: []string{allocNoScanCall}, MustNotCall: allocNoScanForbid,
			MustMatchInst: []*regexp.Regexp{reNonSwiftselfNonFPRegOffset(ti, end64Off)},
			InstOrder:     []*regexp.Regexp{reSwiftselfOffset(ti, tls.MCacheOffset), reNonSwiftselfNonFPRegOffset(ti, cur64Off)},
			MaxInsts:      36,
		},
		{
			Sym: "main.WriteBarrierSingle", MustCall: []string{wbSingleCall}, MustNotCall: wbSingleForbid,
			MustMatchInst: []*regexp.Regexp{reWBCheckFastInst(ti)}, MaxInsts: 28,
		},
		{
			Sym: "main.WriteBarrierDense", MustCall: []string{wbDenseCall}, MustNotCall: wbDenseForbid,
		},
		{
			Sym: "main.DerefBig", MustCall: []string{"runtime.panicNil"}, MustNotCall: []string{"runtime.checkNil", "malloc", "free"}, MaxInsts: 16,
		},
		{
			Sym: "main.PureNoPanicCompute", MustNotCall: append(append([]string(nil), forbidNativeEH...), "runtime.ehTakeUnwind", "runtime.gopanic"),
			MustNotMatchInst: []*regexp.Regexp{reAnyNonFPRegOffset(ti, tls.EHPendingOffset)}, IRAttrs: []string{"nounwind"}, IRNotAttrs: []string{"returns_twice"},
		},
		{
			Sym: "main.CallNoPanicStrEq", MustCall: []string{"runtime.memequal"},
			MustNotCall:      append(append([]string(nil), forbidNativeEH...), "runtime.ehTakeUnwind"),
			MustNotMatchInst: []*regexp.Regexp{reAnyNonFPRegOffset(ti, tls.EHPendingOffset)}, IRAttrs: []string{"nounwind"},
		},
		{
			Sym: "main.DeferNoRecover", MustCall: []string{"main.MayPanicLeaf", "runtime.ehTakeUnwind", "runtime.ehSetUnwind"},
			MustNotCall: forbidNativeEH, MustMatchInst: []*regexp.Regexp{reSwiftselfOffset(ti, tls.EHPendingOffset)}, IRNotAttrs: []string{"returns_twice"},
		},
		{
			Sym: "main.DeferRecover", MustCall: []string{"main.MayPanicLeaf", "runtime.ehTakeUnwind", "runtime.ehSetUnwind"},
			MustNotCall: forbidNativeEH, MustMatchInst: []*regexp.Regexp{reSwiftselfOffset(ti, tls.EHPendingOffset)}, IRNotAttrs: []string{"returns_twice"},
		},
		{
			Sym: "main.NonBlockingCCall", MustCall: []string{"cm_fast_tick"},
			MustNotCall:       []string{"runtime.entersyscall", "runtime.entersyscallblock", "runtime.exitsyscall", "pthread_mutex_lock", "runtime.cgocallbackEnter", "runtime.cgocallbackExit", "__tls_get_addr", "___tlv_bootstrap"},
			MustNotCallPrefix: []string{"runtime.gcPush", "runtime.gcAlloc"}, MaxInsts: 12,
		},
		{
			Sym:               "main.pureLeafCmp$ctram.cdecl",
			MustNotCall:       []string{"runtime.cgocallbackEnter", "runtime.cgocallbackExit", "runtime.cgocallbackUnwind", "runtime.tlsPtr", "runtime.entersyscall", "runtime.exitsyscall", "__tls_get_addr", "___tlv_bootstrap", "__tlv_bootstrap"},
			MustNotCallPrefix: []string{"runtime.gcPush", "runtime.gcAlloc"}, MaxInsts: 16,
		},
		{
			Sym: "ExportPureScalar", MustNotCall: []string{"runtime.cgocallbackEnter", "runtime.cgocallbackExit", "runtime.cgocallbackUnwind", "runtime.tlsPtr", "__tls_get_addr", "___tlv_bootstrap"}, MaxInsts: 8,
		},
	})

	// D. Scheduler STW-Safe Idle Publish & P-Handoff Ordering.
	stwOrder := []*regexp.Regexp{reSTWFrameCall(ti), reReleaseStoreIdle(ti)}
	forbidSTWCalls := []string{"malloc", "free", "memset", "runtime.gcAlloc", "runtime.gcAllocNoScan", "runtime.gopanic", "__tls_get_addr", "___tlv_bootstrap"}
	forbidSTWPrefixes := []string{"runtime.gcPush", "runtime.gcAlloc", "__tsan_"}
	rtSTWContracts := []asmFuncContract{
		{
			Sym: "runtime.rtPublishIdleAfterSTWSave", MustMatchInst: []*regexp.Regexp{reReleaseStoreIdle(ti)},
			MustNotCall: append(append([]string(nil), forbidSTWCalls...), "memcpy", "memmove"), MustNotCallPrefix: forbidSTWPrefixes, MaxInsts: 12,
		},
		{
			Sym: "runtime.rtAcquireIdlePUncontended", MustNotCall: forbidSTWCalls, MustNotCallPrefix: forbidSTWPrefixes,
		},
	}
	for _, sym := range []string{
		"runtime.rtEnsurePForGo",
		"runtime.rtAcquirePForForeignPin",
		"runtime.rtTryYieldPForWaiter",
		"runtime.gcSTWPark",
		"runtime.rtLockedMParkWaitFlag",
	} {
		rtSTWContracts = append(rtSTWContracts, asmFuncContract{
			Sym: sym, MustCall: []string{"runtime.rtSaveSTWFrame"}, InstOrder: stwOrder,
			MustNotCall: forbidSTWCalls, MustNotCallPrefix: forbidSTWPrefixes,
		})
	}
	enforceAsmContracts(t, ct.rtAsm, ct.rtIR, rtSTWContracts)
}

// TestCoreMechanismAsmContracts verifies post-backend machine-instruction and
// IR/declaration/global contracts across linux/arm64, linux/amd64, darwin/arm64,
// and windows/amd64 using one shared compile-once-per-target probe per target.
func TestCoreMechanismAsmContracts(t *testing.T) {
	t.Parallel()
	drv, be := sharedTestDriverWithBackend(t)
	if !be.SupportsIR21Clang() {
		t.Skipf("skipping target asm contract gate (clang=%q ver=%q major=%d; requires non-Apple LLVM >= 21)",
			be.ClangPath(), be.ClangVersion(), be.ClangMajorVersion())
	}
	verifyRTContractRegistryAnchors(t)

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/cmgate\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", coreMechanismProbeSrc)

	targets := []asmTargetInfo{
		{name: "linux/arm64", goos: "linux", goarch: "arm64", format: asmFormatELF, arch: asmArchARM64, wordSize: 8, addrSize: 8},
		{name: "linux/amd64", goos: "linux", goarch: "amd64", format: asmFormatELF, arch: asmArchAMD64, wordSize: 8, addrSize: 8},
		{name: "darwin/arm64", goos: "darwin", goarch: "arm64", format: asmFormatMachO, arch: asmArchARM64, wordSize: 8, addrSize: 8},
		{name: "windows/amd64", goos: "windows", goarch: "amd64", format: asmFormatCOFF, arch: asmArchAMD64, wordSize: 8, addrSize: 8},
	}

	for _, ti := range targets {
		ti := ti
		t.Run(strings.ReplaceAll(ti.name, "/", "_"), func(t *testing.T) {
			t.Parallel()
			ct := compileCoreMechTarget(t, drv, be, dir, ti)
			verifyCoreMechTargetContracts(t, ct)
		})
	}
}

// TestCoreMechanismRaceSignalForkAsmContracts verifies machine-instruction
// contracts for //go:norace signal and post-fork handlers under Linux -race
// across both arm64 and amd64 at -O2 and -Os (including transitive checking
// through AArch64 MachineOutliner OUTLINED_FUNCTION_* helpers).
func TestCoreMechanismRaceSignalForkAsmContracts(t *testing.T) {
	t.Parallel()
	drv, be := sharedTestDriverWithBackend(t)
	if !be.SupportsIR21Clang() {
		t.Skipf("skipping -race signal/fork asm contract gate (clang=%q ver=%q major=%d; requires non-Apple LLVM >= 21)",
			be.ClangPath(), be.ClangVersion(), be.ClangMajorVersion())
	}

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/cmracegate\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", coreMechanismRaceProbeSrc)

	type raceCase struct {
		goarch string
		arch   asmArch
		optTag string
		bo     build.OptLevel
		beo    backend.OptLevel
	}
	cases := []raceCase{
		{"arm64", asmArchARM64, "O2", build.OptO2, backend.OptO2},
		{"arm64", asmArchARM64, "Os", build.OptOs, backend.OptOs},
		{"amd64", asmArchAMD64, "O2", build.OptO2, backend.OptO2},
		{"amd64", asmArchAMD64, "Os", build.OptOs, backend.OptOs},
	}

	forbidNoRaceCalls := []string{
		"memset", "memcpy", "memmove", "bzero",
		"malloc", "calloc", "realloc", "free",
		"__tls_get_addr", "runtime.gopanic", "_Unwind_Resume",
	}
	forbidNoRacePrefixes := []string{
		"__tsan_", "runtime.gcAlloc", "runtime.rtAlloc", "runtime.gcPush", "runtime.preempt",
	}

	for _, tc := range cases {
		tc := tc
		t.Run(fmt.Sprintf("linux_%s_race_%s", tc.goarch, tc.optTag), func(t *testing.T) {
			t.Parallel()
			spec, err := target.Resolve("linux", tc.goarch, "")
			if err != nil {
				t.Fatalf("target.Resolve(linux/%s): %v", tc.goarch, err)
			}
			ti := asmTargetInfo{
				name: fmt.Sprintf("linux/%s-race-%s", tc.goarch, tc.optTag), goos: "linux", goarch: tc.goarch,
				triple: spec.Triple, format: asmFormatELF, arch: tc.arch, wordSize: 8, addrSize: 8,
			}
			arts, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir: dir, Target: spec, OptLevel: tc.bo, GCProfile: "precise", CoroMode: "stackless", Race: true, TrimPath: true,
			}, false, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s): %v", ti.name, err)
			}
			rtArt, sysArt := arts["runtime"], arts["syscall"]
			if rtArt == nil || sysArt == nil {
				t.Fatalf("%s: missing runtime=%v or syscall=%v artifact", ti.name, rtArt != nil, sysArt != nil)
			}

			rtIR, sysIR := parseIRFull(rtArt.IR), parseIRFull(sysArt.IR)
			rtAsm := compileCoreMechArtifactToAsm(t, be, spec, ti, rtArt.IR, tc.beo, true)
			sysAsm := compileCoreMechArtifactToAsm(t, be, spec, ti, sysArt.IR, tc.beo, true)

			tls := gc.TLSLayoutForTarget(ti.wordSize, ti.addrSize)
			var profMatch []*regexp.Regexp
			if ti.arch == asmArchARM64 {
				profMatch = []*regexp.Regexp{regexp.MustCompile(`\bmrs\s+x\d+,\s*TPIDR_EL0\b`)}
			} else {
				profMatch = []*regexp.Regexp{regexp.MustCompile(`%fs:`)}
			}
			profNoMatch := []*regexp.Regexp{reAnyNonFPRegOffset(ti, tls.EHPendingOffset)}

			rtContracts := []asmFuncContract{
				{
					Sym: "runtime.rtProfSigHandler", MustNotCall: forbidNoRaceCalls, MustNotCallPrefix: forbidNoRacePrefixes,
					MustMatchInst: profMatch, MustNotMatchInst: profNoMatch, IRNotAttrs: []string{"sanitize_thread"},
				},
			}
			for _, sym := range []string{
				"runtime.rtProfRecordSample",
				"runtime.rtSigHandler",
				"runtime.rtLinuxFaultSigHandler",
				"runtime.gcAfterForkInChild",
				"runtime.gcAfterCOWForkInChild",
				"runtime.gcConcResetAfterCOWFork",
				"syscall.runtime_AfterForkInChild",
			} {
				rtContracts = append(rtContracts, asmFuncContract{
					Sym: sym, MustNotCall: forbidNoRaceCalls, MustNotCallPrefix: forbidNoRacePrefixes, IRNotAttrs: []string{"sanitize_thread"},
				})
			}
			enforceAsmContracts(t, rtAsm, rtIR, rtContracts)

			sysContracts := []asmFuncContract{
				{Sym: "syscall.RawSyscall", MustNotCall: forbidNoRaceCalls, MustNotCallPrefix: forbidNoRacePrefixes, IRNotAttrs: []string{"sanitize_thread"}},
				{Sym: "syscall.RawSyscall6", MustNotCall: forbidNoRaceCalls, MustNotCallPrefix: forbidNoRacePrefixes, IRNotAttrs: []string{"sanitize_thread"}},
				{Sym: "syscall.doCheckClonePidfd", MustNotCall: forbidNoRaceCalls, MustNotCallPrefix: forbidNoRacePrefixes, IRNotAttrs: []string{"sanitize_thread"}},
			}
			enforceAsmContracts(t, sysAsm, sysIR, sysContracts)
		})
	}
}
