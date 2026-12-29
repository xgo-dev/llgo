package irgate_test

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const runtimeSchedCoreShowcaseSrc = `package main

import (
	"runtime"
	"time"
	_ "unsafe"
)

//go:linkname probeCgoEnter runtime.cgocallbackEnter
func probeCgoEnter(int32) int32

//go:linkname probeCgoExit runtime.cgocallbackExit
func probeCgoExit(int32)

func main() {
	done := make(chan struct{})
	if len(done) > 1 {
		probeCgoExit(probeCgoEnter(0))
	}
	go func() {
		runtime.Gosched()
		time.Sleep(time.Millisecond)
		close(done)
	}()
	runtime.Gosched()
	<-done
}
`

func runRuntimeSchedCoreShowcase(t *testing.T, env *showcaseEnv) {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/schedcoreir\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", runtimeSchedCoreShowcaseSrc)

	arts := env.inspectO2(t, dir)
	rtArt, ok := arts["runtime"]
	if !ok || rtArt == nil || strings.TrimSpace(rtArt.IR) == "" {
		t.Fatalf("missing runtime IR artifact")
	}
	verifyErr := verifyArtifactsParallel(env.clangPath, arts)
	rtMod := parseIRModule(rtArt.IR)
	poisonErrs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"runtimeO2": rtMod})

	snapFuncs := []string{
		"runtime.Gosched",
		"runtime.goreadyMode",
		"runtime.rtStepGResume",
		"runtime.rtNetpollReleaseOwner",
		"runtime.rtWakeExtPoller",
		"runtime.cgocallbackEnter",
		"runtime.cgocallbackExit",
		"runtime.gcSTWPark",
	}

	var checks []irCheckResult
	add := func(id string, passed bool, detail string) {
		checks = append(checks, irCheckResult{id: id, passed: passed, detail: detail})
	}

	add("sched_core:opt_verify_O2_all_modules", verifyErr == nil, fmt.Sprintf("%v", verifyErr))
	add("sched_core:zero_poison_and_noncoro_undef", len(poisonErrs) == 0, strings.Join(poisonErrs, "; "))

	var missing []string
	for _, name := range snapFuncs {
		if rtMod.funcs[name] == nil {
			missing = append(missing, name)
		}
	}
	add("sched_core:all_core_funcs_present", len(missing) == 0, fmt.Sprintf("missing=%v", missing))

	// 1. Register-pinned swiftself TLS pointer used directly (zero __tls_get_addr calls).
	tlsHotFuncs := []string{
		"runtime.Gosched",
		"runtime.goreadyMode",
		"runtime.rtStepGResume",
		"runtime.cgocallbackEnter",
		"runtime.cgocallbackExit",
		"runtime.gcSTWPark",
	}
	var tlsBad []string
	for _, name := range tlsHotFuncs {
		fn := rtMod.funcs[name]
		if fn == nil {
			continue
		}
		if !strings.Contains(fn.header, "swiftself") {
			tlsBad = append(tlsBad, name+":missing-swiftself")
		}
		if strings.Contains(fn.raw, "__tls_get_addr") {
			tlsBad = append(tlsBad, name+":calls-__tls_get_addr")
		}
	}
	add("sched_core:swiftself_tls_no_tls_get_addr", len(tlsBad) == 0, strings.Join(tlsBad, "; "))

	// 2. Zero runtime.gcPush* / runtime.gcAlloc* calls on //go:nosplit scheduler hot paths.
	nosplitHot := []string{
		"runtime.goreadyMode",
		"runtime.rtStepGResume",
		"runtime.rtNetpollReleaseOwner",
		"runtime.rtWakeExtPoller",
		"runtime.cgocallbackEnter",
		"runtime.cgocallbackExit",
		"runtime.gcSTWPark",
	}
	var gcLeak []string
	for _, name := range nosplitHot {
		fn := rtMod.funcs[name]
		if fn == nil {
			continue
		}
		for _, c := range fn.calls {
			if strings.HasPrefix(c, "runtime.gcPush") || strings.HasPrefix(c, "runtime.gcAlloc") {
				gcLeak = append(gcLeak, name+"->"+c)
			}
		}
	}
	add("sched_core:nosplit_hotpaths_zero_gc_push_or_alloc", len(gcLeak) == 0, strings.Join(gcLeak, "; "))

	// 3. Compact g.execKind (@64) / g.lockedCount (@88) / g.role (@92) checks
	//    and zero resurrected legacy isMainCoro identifiers in runtime IR.
	goschedFn := rtMod.funcs["runtime.Gosched"]
	goreadyFn := rtMod.funcs["runtime.goreadyMode"]
	releaseFn := rtMod.funcs["runtime.rtNetpollReleaseOwner"]
	wakeExtFn := rtMod.funcs["runtime.rtWakeExtPoller"]

	hasFieldGEP := func(fn *parsedIRFunc, off int) bool {
		if fn == nil {
			return false
		}
		re := regexp.MustCompile(fmt.Sprintf(`getelementptr inbounds i8, ptr %%[a-zA-Z0-9_$.]+, i64 %d\b`, off))
		return re.MatchString(fn.raw)
	}

	add("sched_core:zero_legacy_isMainCoro_in_runtime_ir",
		!strings.Contains(rtArt.IR, "isMainCoro"),
		"legacy isMainCoro symbol must not reappear in runtime IR")
	add("sched_core:gosched_compact_execKind_and_lockedCount_offsets",
		hasFieldGEP(goschedFn, 92) &&
			hasFieldGEP(goschedFn, 64) &&
			hasFieldGEP(goschedFn, 88),
		"runtime.Gosched must GEP g.role (@92), g.execKind (@64), and g.lockedCount (@88)")
	add("sched_core:goready_compact_role_execKind_lockedCount_offsets",
		goreadyFn != nil &&
			hasFieldGEP(goreadyFn, 88) &&
			hasFieldGEP(goreadyFn, 92) &&
			hasFieldGEP(goreadyFn, 64) &&
			!strings.Contains(goreadyFn.raw, "load { ptr, ptr,"),
		"runtime.goreadyMode must GEP g.lockedCount (@88), g.role (@92), g.execKind (@64) without 64B whole-TLS struct load")
	add("sched_core:netpoll_release_has_dekker_fence_and_single_ext_load",
		releaseFn != nil &&
			strings.Contains(releaseFn.raw, "fence seq_cst") &&
			strings.Count(releaseFn.raw, "runtime.rtExtWaiters") == 1 &&
			strings.Contains(releaseFn.raw, "runtime.rtWakeExtPoller"),
		"runtime.rtNetpollReleaseOwner must emit fence seq_cst, load rtExtWaiters once, and call runtime.rtWakeExtPoller")
	add("sched_core:wake_ext_poller_wakes_main_m_and_parked_workers",
		wakeExtFn != nil &&
			strings.Contains(wakeExtFn.raw, "runtime.rtMainParked") &&
			strings.Contains(wakeExtFn.raw, "runtime.rtWakeMainM") &&
			strings.Contains(wakeExtFn.raw, "runtime.rtPWaiters"),
		"runtime.rtWakeExtPoller must wake parked gMainM and include rtPWaiters in helper spawn budget")

	snap := buildFullIRSnapshot(rtMod, snapFuncs)
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "runtime_sched_core.ir.snap"), snap)
	enforceIRRatchet(t, "IR Showcase: runtime_sched_core", checks, nil)
}
