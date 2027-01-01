package irgate_test

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
)

const coroDeferUnwindShowcaseSrc = `package main

import "runtime"

var sink int

//go:noinline
func suspCleanup(ch chan int, tag int) {
	sink += <-ch + tag
}

//go:noinline
func pureCleanup(tag int) {
	sink += tag
}

// 1. Multi-defer suspending function (normal suspend + two suspending defers).
//go:noinline
func MultiDeferSuspend(ch chan int) int {
	defer suspCleanup(ch, 1)
	defer suspCleanup(ch, 2)
	return <-ch
}

// 2. Panic-only multi-defer suspending function (zero normal suspend ops in body).
//go:noinline
func PanicOnlyMultiDeferSuspend(ch chan int) {
	defer suspCleanup(ch, 10)
	defer suspCleanup(ch, 20)
	panic("boom")
}

// 3. Self-recursive user function with loop-resident suspending defer.
//go:noinline
func SelfLoopDeferSuspend(ch chan int, n int) {
	if n == 0 {
		sink += <-ch
		return
	}
	for i := 0; i < n; i++ {
		defer SelfLoopDeferSuspend(ch, 0)
	}
	panic("self")
}

// 4. Multi-defer suspending recover with named result.
//go:noinline
func DeferSuspendRecover(ch chan int) (res int) {
	defer func() {
		sink += <-ch
		if r := recover(); r != nil {
			res = 99
		}
	}()
	defer func() {
		sink += <-ch
		sink++
		if sink == 12345 {
			panic("inner")
		}
	}()
	panic("rec")
}

// 5a. Indirect tail-call defer whose callee may recover (MUST NOT tail-elide).
//go:noinline
func parkedRecover(ch chan int) {
	sink += <-ch
	if recover() != nil {
		sink += 100
	}
}

//go:noinline
func tailMayRecover(ch chan int) {
	parkedRecover(ch)
}

//go:noinline
func TailDeferMayRecover(ch chan int) {
	defer tailMayRecover(ch)
	panic("outer")
}

// 5b. Indirect tail-call defer whose callee never recovers (tail-elided control).
//go:noinline
func parkedNoRecover(ch chan int) {
	sink += <-ch
}

//go:noinline
func tailNoRecover(ch chan int) {
	parkedNoRecover(ch)
}

//go:noinline
func TailDeferNoRecover(ch chan int) {
	defer tailNoRecover(ch)
	panic("outer")
}

// 6. Direct defer recover() thunk (MUST call runtime.gorecoverDefer so
//    linker ICF cannot fold it with normal defer func() { recover() }()).
//go:noinline
func DeferRecoverBuiltin(ch chan int) {
	defer recover()
	defer suspCleanup(ch, 30)
	panic("builtin-rec")
}

// 7. Range-over-func defer recover() ($dwrap -> runtime.gorecoverDefer) and
//    coroutine-split .$deferChain$resume with self-defer $resumeUnwind.
//go:noinline
func RangeDeferRecoverAndChain(ch chan int) {
	seq := func(yield func(int) bool) {
		yield(1)
	}
	for range seq {
		defer recover()
		defer suspCleanup(ch, 40)
	}
	panic("range-boom")
}

// 8. Pure non-suspending multi-defer control (zero coro/unwind-split overhead).
//go:noinline
func MultiDeferPure(x int) int {
	defer pureCleanup(1)
	defer pureCleanup(2)
	return x + 1
}

func main() {
	ch := make(chan int, 8)
	ch <- 1
	ch <- 2
	ch <- 3
	_ = MultiDeferSuspend(ch)
	_ = DeferSuspendRecover(ch)
	_ = MultiDeferPure(7)
	if sink < 0 {
		PanicOnlyMultiDeferSuspend(ch)
		SelfLoopDeferSuspend(ch, 2)
		TailDeferMayRecover(ch)
		TailDeferNoRecover(ch)
		DeferRecoverBuiltin(ch)
		RangeDeferRecoverAndChain(ch)
		runtime.Goexit()
	}
}
`

func runCoroDeferUnwindShowcase(t *testing.T, env *showcaseEnv) {
	t.Helper()

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/corodeferunwind\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", coroDeferUnwindShowcaseSrc)
	arts := env.inspectO2(t, dir)
	verifyErr := verifyArtifactsParallel(env.clangPath, arts)
	if arts["main"] == nil || arts["runtime"] == nil {
		t.Fatalf("missing expected artifacts: main=%v runtime=%v", arts["main"] != nil, arts["runtime"] != nil)
	}
	mainMod := parseIRModule(arts["main"].IR)
	rtMod := parseIRModule(arts["runtime"].IR)
	poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{
		"main":    mainMod,
		"runtime": rtMod,
	})

	var checks []irCheckResult
	add := func(id string, passed bool, detail string) {
		checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
	}
	add("coro_defer_unwind:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
	add("coro_defer_unwind:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))

	// 1. MultiDeferSuspend: dual-body $deferUnwind split, lazy gcAlloc ONLY on D1
	//    cold suspend (NOT on final defer D0 where $deferState is dead), cold+minsize+noinline $resume,
	//    and $deferUnwind$resumeUnwind calling ehSupersedePanicDeferChild + nil-guarded drain.
	multiUnw := mainMod.funcs["main.MultiDeferSuspend$deferUnwind"]
	multiUnwRes := mainMod.funcs["main.MultiDeferSuspend$deferUnwind$resume"]
	multiUnwResUnw := mainMod.funcs["main.MultiDeferSuspend$deferUnwind$resumeUnwind"]
	gcAllocInMultiUnw := 0
	if multiUnw != nil {
		for _, c := range multiUnw.calls {
			if c == "runtime.gcAlloc" || c == "runtime.gcAllocNoScan" {
				gcAllocInMultiUnw++
			}
		}
	}
	multiUnwNorm := ""
	if multiUnw != nil {
		multiUnwNorm = normalizeFuncBodyIR(multiUnw.raw)
	}
	multiUnwResUnwNorm := ""
	if multiUnwResUnw != nil {
		multiUnwResUnwNorm = normalizeFuncBodyIR(multiUnwResUnw.raw)
	}
	add("coro_defer_unwind:multi_defer_unwind_lazy_single_alloc",
		multiUnw != nil && strings.Contains(multiUnwNorm, "getelementptr inbounds i8, ptr %arg1, i64 8") &&
			strings.Contains(multiUnwNorm, "llvm.expect.i1") &&
			gcAllocInMultiUnw == 1 &&
			(strings.Contains(multiUnwNorm, "runtime.coroAllocFrame") || strings.Contains(multiUnwNorm, "__llgo.pm.coroAllocFrame")),
		fmt.Sprintf("MultiDeferSuspend$deferUnwind must check swiftself tls.suspFrame and emit exactly 1 lazy gcAlloc (D1 only, 0 on dead final D0), got gcAlloc=%d", gcAllocInMultiUnw))
	add("coro_defer_unwind:multi_defer_unwind_resume_dual_cold",
		multiUnwRes != nil &&
			!strings.Contains(multiUnwRes.raw, `@"main.MultiDeferSuspend$deferUnwind"(`) &&
			!strings.Contains(multiUnwRes.raw, "landingpad") &&
			strings.Contains(multiUnwRes.raw, "runtime.ehTakeUnwind") &&
			strings.Contains(multiUnwRes.raw, "MultiDeferSuspend$deferUnwind$resumeUnwind"),
		"MultiDeferSuspend$deferUnwind$resume must be dual-body with Return-Flag EH (0 landingpad) calling $resumeUnwind")
	add("coro_defer_unwind:multi_defer_unwind_resunwind_supersede_and_nil_guard",
		multiUnwResUnw != nil &&
			strings.Contains(multiUnwResUnwNorm, "runtime.ehSupersedePanicDeferChild") &&
			strings.Contains(multiUnwResUnwNorm, "icmp ne ptr %arg2, null") &&
			strings.Contains(multiUnwResUnwNorm, "MultiDeferSuspend$deferUnwind"),
		"MultiDeferSuspend$deferUnwind$resumeUnwind must call ehSupersedePanicDeferChild and guard nil state")

	// 2. PanicOnlyMultiDeferSuspend: NO F$resume/$sb$resume, YES $deferUnwind$resume.
	add("coro_defer_unwind:panic_only_splits_only_defer_unwind",
		mainMod.funcs["main.PanicOnlyMultiDeferSuspend"] != nil &&
			hasNoResume(mainMod, "main.PanicOnlyMultiDeferSuspend") &&
			mainMod.funcs["main.PanicOnlyMultiDeferSuspend$deferUnwind"] != nil &&
			mainMod.funcs["main.PanicOnlyMultiDeferSuspend$deferUnwind$resume"] != nil,
		"PanicOnlyMultiDeferSuspend must omit F$resume/$sb$resume while emitting $deferUnwind$resume")

	// 3. SelfLoopDeferSuspend: recursive user function loop-defer MUST emit $deferUnwind$resume.
	add("coro_defer_unwind:self_loop_defer_emits_unwind_resume",
		mainMod.funcs["main.SelfLoopDeferSuspend"] != nil &&
			mainMod.funcs["main.SelfLoopDeferSuspend$deferUnwind"] != nil &&
			mainMod.funcs["main.SelfLoopDeferSuspend$deferUnwind$resume"] != nil,
		"SelfLoopDeferSuspend must desugar loop-resident self-defer and emit $deferUnwind$resume")

	// 4. DeferSuspendRecover: Tier-2 Return-Flag (0 landingpad) + __llgo_eh_end_catch + runtime.gorecover + non-inlined defer calls.
	recFn := mainMod.funcs["main.DeferSuspendRecover"]
	recUnw := mainMod.funcs["main.DeferSuspendRecover$deferUnwind"]
	recUnwRes := mainMod.funcs["main.DeferSuspendRecover$deferUnwind$resume"]
	recClos0 := mainMod.funcs["main.DeferSuspendRecover$func1"]
	add("coro_defer_unwind:recover_preserves_retflag_endcatch_gorecover",
		recFn != nil && recUnw != nil && recUnwRes != nil &&
			!strings.Contains(recFn.raw, "landingpad") &&
			strings.Contains(recFn.raw, "runtime.ehTakeUnwind") &&
			strings.Contains(recFn.raw, "__llgo_eh_end_catch") &&
			!strings.Contains(recUnwRes.raw, "landingpad") &&
			strings.Contains(recUnwRes.raw, "runtime.ehTakeUnwind") &&
			strings.Contains(recUnwRes.raw, "__llgo_eh_end_catch") &&
			recClos0 != nil && strings.Contains(recClos0.raw, "runtime.gorecover") &&
			!strings.Contains(recUnwRes.raw, "runtime.gorecover"),
		"DeferSuspendRecover must preserve Tier-2 Return-Flag (0 landingpad + ehTakeUnwind), __llgo_eh_end_catch, and un-inlined gorecover defer")

	// 5. TailDeferMayRecover vs TailDeferNoRecover: recover-capable tail callee MUST retain $resume;
	//    non-recovering control MUST stay tail-elided (no $resume).
	add("coro_defer_unwind:tail_may_recover_retains_resume",
		mainMod.funcs["main.tailMayRecover"] != nil &&
			mainMod.funcs["main.tailMayRecover$resume"] != nil,
		"tailMayRecover must NOT be tail-elided so parkedRecover keeps indirect recover() depth")
	add("coro_defer_unwind:tail_no_recover_stays_elided",
		mainMod.funcs["main.tailNoRecover"] != nil &&
			hasNoResume(mainMod, "main.tailNoRecover"),
		"tailNoRecover control must remain tail-elided with zero $resume/$sb$resume")

	// 6. Direct `defer recover()` thunk calls dedicated runtime.gorecoverDefer
	//    (distinct from runtime.gorecover used by normal closures so linker ICF
	//    on Linux --icf=safe and Windows /OPT:ICF can never merge them).
	builtinRecThunk := mainMod.funcs["main.DeferRecoverBuiltin$defer1"]
	add("coro_defer_unwind:defer_recover_builtin_uses_gorecoverDefer",
		builtinRecThunk != nil &&
			strings.Contains(builtinRecThunk.raw, "runtime.gorecoverDefer") &&
			!strings.Contains(builtinRecThunk.raw, `@"runtime.gorecover"(`),
		"DeferRecoverBuiltin$defer1 must call runtime.gorecoverDefer instead of runtime.gorecover")

	// 7. Range-over-func `defer recover()` ($dwrap -> runtime.gorecoverDefer) and
	//    coroutine-split `.$deferChain$resume` with landingpad + `$resumeUnwind`.
	var rangeDwrap *parsedIRFunc
	var rangeDwrapName string
	for name, fn := range mainMod.funcs {
		if strings.Contains(name, "RangeDeferRecoverAndChain") && strings.Contains(name, "$dwrap") {
			rangeDwrap = fn
			rangeDwrapName = name
			break
		}
	}
	chainFn := mainMod.funcs["main.$deferChain"]
	chainRes := mainMod.funcs["main.$deferChain$resume"]
	chainResUnw := mainMod.funcs["main.$deferChain$resumeUnwind"]
	add("coro_defer_unwind:range_dwrap_uses_gorecoverDefer",
		rangeDwrap != nil &&
			strings.Contains(rangeDwrap.raw, "runtime.gorecoverDefer") &&
			!strings.Contains(rangeDwrap.raw, `@"runtime.gorecover"(`),
		fmt.Sprintf("range-over-func $dwrap (%s) must call runtime.gorecoverDefer", rangeDwrapName))
	chainOnlyFaultAnchorInvoke := func(raw string) bool {
		for _, line := range strings.Split(raw, "\n") {
			if strings.Contains(line, "invoke ") && !strings.Contains(line, `"runtime.ehFaultAnchor"`) {
				return false
			}
		}
		return true
	}
	add("coro_defer_unwind:defer_chain_resume_has_retflag_and_resumeUnwind",
		chainFn != nil && chainRes != nil && chainResUnw != nil &&
			chainOnlyFaultAnchorInvoke(chainRes.raw) &&
			strings.Contains(chainRes.raw, "runtime.ehTakeUnwind") &&
			strings.Contains(chainRes.raw, "main.$deferChain$resumeUnwind") &&
			strings.Contains(chainResUnw.raw, "runtime.ehSupersedePanicDeferChild") &&
			strings.Contains(chainResUnw.raw, "main.$deferChain"),
		"main.$deferChain$resume must use Return-Flag EH (only cold ehFaultAnchor may invoke) calling $resumeUnwind with ehSupersedePanicDeferChild")

	// 8. MultiDeferPure control: ZERO $resume/$sb$resume, ZERO $deferUnwind$resume, ZERO coroAllocFrame, ZERO gcAlloc.
	pureFn := mainMod.funcs["main.MultiDeferPure"]
	add("coro_defer_unwind:pure_multi_defer_zero_coro_overhead",
		pureFn != nil &&
			hasNoResume(mainMod, "main.MultiDeferPure") &&
			hasNoResume(mainMod, "main.MultiDeferPure$deferUnwind") &&
			!strings.Contains(pureFn.raw, "coroAllocFrame") &&
			!strings.Contains(pureFn.raw, "gcAlloc"),
		"MultiDeferPure must emit zero $resume/$sb$resume, zero coroAllocFrame, zero gcAlloc")

	// 8. Core runtime unwind-wrap IR from arts["runtime"]:
	//    __llgo_eh_end_catch, runtime.ehWrapSuspendedPanicDefer, runtime.panicDeferResume,
	//    runtime.goexitDeferResume, runtime.ehDrivePanicDeferChild, runtime.ehSupersedePanicDeferChild.
	rtEndCatch := rtMod.funcs["__llgo_eh_end_catch"]
	rtWrapPanic := rtMod.funcs["runtime.ehWrapSuspendedPanicDefer"]
	rtPanicResume := rtMod.funcs["runtime.panicDeferResume"]
	rtGoexitResume := rtMod.funcs["runtime.goexitDeferResume"]
	rtDriveChild := rtMod.funcs["runtime.ehDrivePanicDeferChild"]
	rtSupersede := rtMod.funcs["runtime.ehSupersedePanicDeferChild"]
	rtSupersedeNative := rtMod.funcs["runtime.ehSupersedePanicDeferNative"]
	rtEnterWrap := rtMod.funcs["runtime.ehEnterWrap"]
	rtLeaveWrap := rtMod.funcs["runtime.ehLeaveWrap"]
	add("coro_defer_unwind:runtime_unwind_helpers_present",
		rtEndCatch != nil && rtWrapPanic != nil && rtPanicResume != nil &&
			rtGoexitResume != nil && rtDriveChild != nil && rtSupersede != nil &&
			rtSupersedeNative != nil && rtEnterWrap != nil && rtLeaveWrap != nil,
		fmt.Sprintf("runtime helpers present: endCatch=%v wrapPanic=%v panicResume=%v goexitResume=%v driveChild=%v supersede=%v supersedeNative=%v enterWrap=%v leaveWrap=%v",
			rtEndCatch != nil, rtWrapPanic != nil, rtPanicResume != nil, rtGoexitResume != nil, rtDriveChild != nil, rtSupersede != nil, rtSupersedeNative != nil, rtEnterWrap != nil, rtLeaveWrap != nil))
	add("coro_defer_unwind:symbol_independent_eh_wrap_guards",
		recUnw != nil && recUnwRes != nil && chainFn != nil && chainRes != nil &&
			strings.Contains(recUnw.raw, "runtime.ehEnterWrap") && strings.Contains(recUnw.raw, "runtime.ehLeaveWrap") &&
			strings.Contains(recUnwRes.raw, "runtime.ehEnterWrap") && strings.Contains(recUnwRes.raw, "runtime.ehLeaveWrap") &&
			strings.Contains(chainFn.raw, "runtime.ehEnterWrap") && strings.Contains(chainFn.raw, "runtime.ehLeaveWrap") &&
			strings.Contains(chainRes.raw, "runtime.ehEnterWrap") && strings.Contains(chainRes.raw, "runtime.ehLeaveWrap"),
		"deferUnwind and deferChain helpers must bracket execution with runtime.ehEnterWrap/ehLeaveWrap for symbol-independent recover()")
	add("coro_defer_unwind:goexit_defer_resume_zero_panic_stack_capture",
		rtGoexitResume != nil && !strings.Contains(rtGoexitResume.raw, "__llgo_rt_capture_panic_stack"),
		"runtime.goexitDeferResume must not capture panic stack on Goexit resume")
	for _, item := range []struct {
		name string
		fn   *parsedIRFunc
	}{
		{"__llgo_eh_end_catch", rtEndCatch},
		{"runtime.ehWrapSuspendedPanicDefer", rtWrapPanic},
		{"runtime.ehSupersedePanicDeferChild", rtSupersede},
		{"runtime.ehEnterWrap", rtEnterWrap},
		{"runtime.ehLeaveWrap", rtLeaveWrap},
	} {
		add("coro_defer_unwind:nosplit_zero_gcpush_gcalloc_"+item.name,
			item.fn != nil &&
				!strings.Contains(item.fn.raw, "runtime.gcPush") &&
				!strings.Contains(item.fn.raw, "runtime.gcAlloc"),
			fmt.Sprintf("%s must emit zero gcPush and zero gcAlloc", item.name))
	}

	// 8. Post-LLVM-opt -O2 IR cleanliness audit on linux/amd64:
	//    Verify LLVM -O2 eliminates all dead defer/eh_slot allocas on nounwind
	//    MultiDeferSuspend$deferUnwind while preserving exact 1 lazy gcAlloc
	//    on D1 cold suspend and 0 gcAlloc on final defer D0 and fast path.
	cmd := exec.Command(env.clangPath, "-target", "x86_64-unknown-linux-gnu", "-x", "ir", "-O2", "-S", "-emit-llvm", "-Wno-override-module", "-", "-o", "-")
	cmd.Stdin = strings.NewReader(arts["main"].IR)
	var optOut, optErr bytes.Buffer
	cmd.Stdout = &optOut
	cmd.Stderr = &optErr
	o2RunErr := cmd.Run()
	add("coro_defer_unwind:post_opt_O2_compiles_clean",
		o2RunErr == nil && optOut.Len() > 0,
		fmt.Sprintf("clang -O2 err=%v stderr=%s", o2RunErr, optErr.String()))
	if o2RunErr == nil {
		optMod := parseIRModule(optOut.String())
		optMultiUnw := optMod.funcs["main.MultiDeferSuspend$deferUnwind"]
		optRecUnw := optMod.funcs["main.DeferSuspendRecover$deferUnwind"]
		optMultiAlloc := 0
		if optMultiUnw != nil {
			for _, c := range optMultiUnw.calls {
				if c == "runtime.gcAlloc" || c == "runtime.gcAllocNoScan" {
					optMultiAlloc++
				}
			}
		}
		optRecAlloc := 0
		if optRecUnw != nil {
			for _, c := range optRecUnw.calls {
				if c == "runtime.gcAlloc" || c == "runtime.gcAllocNoScan" {
					optRecAlloc++
				}
			}
		}
		add("coro_defer_unwind:post_opt_O2_nounwind_defer_unwind_zero_dead_allocas",
			optMultiUnw != nil &&
				!strings.Contains(optMultiUnw.raw, "alloca [64 x i8]") &&
				!strings.Contains(optMultiUnw.raw, "alloca [8 x i8]") &&
				!strings.Contains(optMultiUnw.raw, "landingpad") &&
				optMultiAlloc == 1,
			fmt.Sprintf("post-O2 MultiDeferSuspend$deferUnwind must eliminate dead eh_slot/mask allocas and keep 1 lazy gcAlloc (got gcAlloc=%d)", optMultiAlloc))
		add("coro_defer_unwind:post_opt_O2_maypanic_defer_unwind_single_lazy_alloc",
			optRecUnw != nil &&
				!strings.Contains(optRecUnw.raw, "landingpad") &&
				strings.Contains(optRecUnw.raw, "runtime.ehTakeUnwind") &&
				strings.Contains(optRecUnw.raw, "runtime.ehSupersedePanicDeferNative") &&
				optRecAlloc == 1,
			fmt.Sprintf("post-O2 DeferSuspendRecover$deferUnwind must use Return-Flag (0 landingpad + ehTakeUnwind) + supersede and 1 lazy gcAlloc (got gcAlloc=%d)", optRecAlloc))
	}

	snap := buildFullIRSnapshot(mainMod, []string{
		"main.MultiDeferSuspend",
		"main.MultiDeferSuspend$deferUnwind",
		"main.MultiDeferSuspend$deferUnwind$resume",
		"main.MultiDeferSuspend$deferUnwind$resumeUnwind",
		"main.PanicOnlyMultiDeferSuspend",
		"main.PanicOnlyMultiDeferSuspend$deferUnwind",
		"main.PanicOnlyMultiDeferSuspend$deferUnwind$resume",
		"main.SelfLoopDeferSuspend",
		"main.SelfLoopDeferSuspend$deferUnwind",
		"main.SelfLoopDeferSuspend$deferUnwind$resume",
		"main.DeferSuspendRecover",
		"main.DeferSuspendRecover$deferUnwind",
		"main.DeferSuspendRecover$deferUnwind$resume",
		"main.tailMayRecover",
		"main.tailMayRecover$resume",
		"main.tailNoRecover",
		"main.DeferRecoverBuiltin$defer1",
		rangeDwrapName,
		"main.$deferChain",
		"main.$deferChain$resume",
		"main.$deferChain$resumeUnwind",
		"main.MultiDeferPure",
	}) +
		"; --- Core Runtime Panic-Defer Suspension & Supersession Helpers (package runtime) ---\n\n" +
		normalizeFuncBodyIR(rtEndCatch.raw) + "\n\n" +
		normalizeFuncBodyIR(rtWrapPanic.raw) + "\n\n" +
		normalizeFuncBodyIR(rtPanicResume.raw) + "\n\n" +
		normalizeFuncBodyIR(rtGoexitResume.raw) + "\n\n" +
		normalizeFuncBodyIR(rtDriveChild.raw) + "\n\n" +
		normalizeFuncBodyIR(rtSupersede.raw) + "\n"

	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "coro_defer_unwind.ir.snap"), snap)
	enforceIRRatchet(t, "IR Showcase: coro_defer_unwind", checks, nil)
}

func TestCoroDeferUnwindWin64SEHVerify(t *testing.T) {
	t.Parallel()
	env := newShowcaseEnv(t)
	winSpec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve(windows/amd64): %v", err)
	}
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/corodeferunwindwin64\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", coroDeferUnwindShowcaseSrc)
	writeTestFile(t, dir, "round3_win64.go", `package main

import (
	"runtime"
	"sync"
)

func r3WinSeqOne(yield func(int) bool) { yield(1) }

//go:noinline
func r3NormalChildRangeDefer(ch <-chan struct{}, mu *sync.Mutex, log *[]string) {
	for range r3WinSeqOne {
		defer func() {
			_ = recover()
			mu.Lock()
			*log = append(*log, "rec")
			mu.Unlock()
		}()
		defer func() {
			<-ch
			panic("B")
		}()
	}
}

//go:noinline
func r3PoppedHostResumedChainPanics(ch <-chan struct{}, mu *sync.Mutex, log *[]string) {
	defer recover()
	for range r3WinSeqOne {
		defer func() {
			_ = recover()
			mu.Lock()
			*log = append(*log, "rec")
			mu.Unlock()
		}()
	}
	defer func() {
		<-ch
		panic("B")
	}()
	panic("H")
}

var r3WinCallersPCs [16]uintptr

//go:noinline
func r3RangeCallersRec() {
	_ = runtime.Callers(1, r3WinCallersPCs[:])
	_ = recover()
}

//go:noinline
func r3RangeCallersHost() {
	for range r3WinSeqOne {
		defer r3RangeCallersRec()
	}
	panic("callers")
}

//go:noinline
func r3WinPinAndRound3Entry(ch <-chan struct{}) {
	var p runtime.Pinner
	buf := make([]byte, 64)
	p.Pin(&buf[0])
	defer p.Unpin()
	var mu sync.Mutex
	var log []string
	if sink < -10 {
		r3NormalChildRangeDefer(ch, &mu, &log)
		r3PoppedHostResumedChainPanics(ch, &mu, &log)
		r3RangeCallersHost()
	}
}

func init() {
	if sink < -100 {
		r3WinPinAndRound3Entry(make(chan struct{}))
	}
}
`)
	arts, _, err := env.drv.InspectPackages(context.Background(), build.Config{
		Dir:      dir,
		Target:   winSpec,
		OptLevel: build.OptO2,
		TrimPath: true,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(windows/amd64 -O2): %v", err)
	}
	if err := verifyArtifactsParallel(env.clangPath, arts); err != nil {
		t.Fatalf("Win64 IR verify failed: %v", err)
	}
	if arts["main"] == nil || arts["runtime"] == nil {
		t.Fatalf("missing Win64 artifacts: main=%v runtime=%v", arts["main"] != nil, arts["runtime"] != nil)
	}
	rtIR, mainIR := arts["runtime"].IR, arts["main"].IR
	for _, sym := range []string{
		"__llgo_eh_end_catch",
		"runtime.ehTakeUnwind",
		"runtime.ehSetUnwind",
		"runtime.ehWrapSuspendedPanicDefer",
		"runtime.ehClearDeferChainWrapHost",
		"runtime.ehSupersedePanicDeferChild",
		"runtime.ehSupersedePanicDeferNative",
		"runtime.panicDeferResume",
		"runtime.goexitDeferResume",
		"runtime.ehDrivePanicDeferChild",
		"runtime.ehRecoverDirect",
		"runtime.gorecoverDefer",
		"runtime.gcPinEnsureCapacityLocked",
		"runtime.gcPinFreeBufs",
	} {
		if !strings.Contains(rtIR, sym) {
			t.Fatalf("Win64 runtime IR missing %s", sym)
		}
	}
	for _, sym := range []string{
		"runtime.gorecoverDefer",
		"main.$deferChain$resume",
		"main.$deferChain$resumeUnwind",
		"runtime.ehSupersedePanicDeferChild",
		"runtime.ehSupersedePanicDeferNative",
		"main.r3NormalChildRangeDefer",
		"main.r3PoppedHostResumedChainPanics",
		"main.r3RangeCallersHost",
		"main.r3RangeCallersRec",
	} {
		if !strings.Contains(mainIR, sym) {
			t.Fatalf("Win64 main IR missing %s", sym)
		}
	}
	// Verify both Win64 runtime and main compile cleanly to x86_64-pc-windows-msvc -O2 ASM.
	asmItems := []struct {
		name string
		ir   string
	}{
		{"runtime", rtIR},
		{"main", mainIR},
	}
	asmErrs := make([]string, len(asmItems))
	asmLogs := make([]string, len(asmItems))
	var asmWG sync.WaitGroup
	for i, item := range asmItems {
		asmWG.Add(1)
		go func(idx int, name, ir string) {
			defer asmWG.Done()
			cmd := exec.Command(env.clangPath, "--target=x86_64-pc-windows-msvc", "-x", "ir", "-O2", "-S", "-Wno-override-module", "-", "-o", "-")
			cmd.Stdin = strings.NewReader(ir)
			var out, stderr bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				asmErrs[idx] = fmt.Sprintf("Win64 clang -O2 -S failed for %s: %v\n%s", name, err, stderr.String())
				return
			}
			if out.Len() == 0 {
				asmErrs[idx] = fmt.Sprintf("Win64 clang -O2 -S produced empty ASM for %s", name)
				return
			}
			asmLogs[idx] = fmt.Sprintf("Win64 %s verified: %d bytes IR -> %d bytes x86_64-msvc -O2 ASM", name, len(ir), out.Len())
		}(i, item.name, item.ir)
	}
	asmWG.Wait()
	for i := range asmItems {
		if asmErrs[i] != "" {
			t.Fatal(asmErrs[i])
		}
		t.Log(asmLogs[i])
	}
}

func TestIRShowcaseHasNoResumeRejectsSingleBody(t *testing.T) {
	t.Parallel()
	mod := &parsedIRModule{funcs: map[string]*parsedIRFunc{
		"main.Pure":             {},
		"main.PureSB$sb$resume": {},
		"main.PureDual$resume":  {},
	}}
	if !hasNoResume(mod, "main.Pure") {
		t.Fatal("expected clean pure function to pass hasNoResume")
	}
	if hasNoResume(mod, "main.PureSB") {
		t.Fatal("hasNoResume failed to reject bogus $sb$resume on pure function")
	}
	if hasNoResume(mod, "main.PureDual") {
		t.Fatal("hasNoResume failed to reject bogus $resume on pure function")
	}
}
