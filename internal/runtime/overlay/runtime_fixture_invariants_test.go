package overlay_test

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

// TestRuntimeFixtureCacheConcurrencyAndFreezeInvariants verifies onceCache and
// retryableSingleflight deduplication, bounded parallelism, panic/Goexit error
// propagation, non-cached transient errors, strict freeze invariants
// (including cloneFilteredFrozenCGU), and full compilation config key isolation.
func TestRuntimeFixtureCacheConcurrencyAndFreezeInvariants(t *testing.T) {
	t.Parallel()

	// 1. Identical key executes build exactly once across concurrent callers.
	var cache onceCache[string, int]
	var sameBuilds atomic.Int32
	var wg sync.WaitGroup
	wg.Add(8)
	for range 8 {
		go func() {
			defer wg.Done()
			v, err := cache.get("same", func() (int, error) {
				sameBuilds.Add(1)
				return 42, nil
			})
			if err != nil || v != 42 {
				t.Errorf("cache.get(same) = (%d, %v), want (42, nil)", v, err)
			}
		}()
	}
	wg.Wait()
	if got := sameBuilds.Load(); got != 1 {
		t.Fatalf("identical key built %d times, want 1", got)
	}
	if v, err, ok := cache.peek("same"); !ok || err != nil || v != 42 {
		t.Fatalf("cache.peek(same) = (%d, %v, %v), want (42, nil, true)", v, err, ok)
	}

	// 2. Distinct keys execute concurrently (bounded timeout prevents hang on regression).
	enteredA, enteredB := make(chan struct{}), make(chan struct{})
	const barrierTimeout = 5 * time.Second
	var pwg sync.WaitGroup
	pwg.Add(2)
	go func() {
		defer pwg.Done()
		_, _ = cache.get("keyA", func() (int, error) {
			close(enteredA)
			select {
			case <-enteredB:
			case <-time.After(barrierTimeout):
				t.Errorf("onceCache.get serialized distinct keys (keyA waited >%v for keyB)", barrierTimeout)
			}
			return 1, nil
		})
	}()
	go func() {
		defer pwg.Done()
		_, _ = cache.get("keyB", func() (int, error) {
			close(enteredB)
			select {
			case <-enteredA:
			case <-time.After(barrierTimeout):
				t.Errorf("onceCache.get serialized distinct keys (keyB waited >%v for keyA)", barrierTimeout)
			}
			return 2, nil
		})
	}()
	pwg.Wait()

	// 3. Panic inside build() is recovered with stack trace and returned as an
	// error to ALL concurrent callers (never zero value with err == nil).
	var panicCache onceCache[string, *int]
	started := make(chan struct{})
	release := make(chan struct{})
	const panicWaiters = 4
	var panicWG sync.WaitGroup
	panicWG.Add(panicWaiters)
	var builderStarted atomic.Bool
	for range panicWaiters {
		go func() {
			defer panicWG.Done()
			v, err := panicCache.get("boom", func() (*int, error) {
				if builderStarted.CompareAndSwap(false, true) {
					close(started)
				}
				<-release
				panic("synthetic fixture build boom")
			})
			if v != nil {
				t.Errorf("expected nil value on panic, got %v", v)
			}
			if err == nil || !strings.Contains(err.Error(), "synthetic fixture build boom") || !strings.Contains(err.Error(), "goroutine ") {
				t.Errorf("expected recovered panic error with stack trace, got %v", err)
			}
		}()
	}
	select {
	case <-started:
	case <-time.After(barrierTimeout):
		t.Fatal("panic recovery builder did not start in time")
	}
	close(release)
	panicWG.Wait()

	// 3b. Abnormal runtime.Goexit inside build() marks an error for concurrent
	// waiters instead of leaving (zero, nil).
	var goexitCache onceCache[string, *int]
	goexitDone := make(chan struct{})
	go func() {
		defer close(goexitDone)
		_, _ = goexitCache.get("goexit", func() (*int, error) {
			runtime.Goexit()
			return nil, nil
		})
	}()
	select {
	case <-goexitDone:
	case <-time.After(barrierTimeout):
		t.Fatal("goexit builder goroutine did not exit in time")
	}
	if v, err := goexitCache.get("goexit", func() (*int, error) { return new(int), nil }); v != nil || err == nil || !strings.Contains(err.Error(), "runtime.Goexit") {
		t.Fatalf("expected runtime.Goexit error for subsequent waiter, got (%v, %v)", v, err)
	}

	// 3c. Optional semaphore bounds simultaneous distinct-key builds.
	semCache := onceCache[int, int]{sem: make(chan struct{}, 2)}
	var curInFlight, maxInFlight atomic.Int32
	var semWG sync.WaitGroup
	semWG.Add(6)
	for i := range 6 {
		go func(k int) {
			defer semWG.Done()
			_, err := semCache.get(k, func() (int, error) {
				n := curInFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if n <= prev || maxInFlight.CompareAndSwap(prev, n) {
						break
					}
				}
				time.Sleep(15 * time.Millisecond)
				curInFlight.Add(-1)
				return k, nil
			})
			if err != nil {
				t.Errorf("semCache.get(%d): %v", k, err)
			}
		}(i)
	}
	semWG.Wait()
	if got := maxInFlight.Load(); got > 2 {
		t.Fatalf("onceCache semaphore exceeded cap 2: maxInFlight=%d", got)
	}

	// 3d. retryableSingleflight never caches transient errors, and a tight
	// callerCtx timeout never cancels or poisons the independent shared build.
	sf := newRetryableSingleflight[string, int](2, 5*time.Second)
	defer sf.close()
	var transientAttempts atomic.Int32
	if _, err := sf.get(context.Background(), "retry", func(context.Context) (int, error) {
		if transientAttempts.Add(1) == 1 {
			return 0, errors.New("transient clang error")
		}
		return 77, nil
	}); err == nil {
		t.Fatal("expected first attempt to return transient error")
	}
	if v, err := sf.get(context.Background(), "retry", func(context.Context) (int, error) {
		transientAttempts.Add(1)
		return 77, nil
	}); err != nil || v != 77 || transientAttempts.Load() != 2 {
		t.Fatalf("expected second attempt to retry and succeed, got (%d, %v, attempts=%d)", v, err, transientAttempts.Load())
	}
	sfStarted, sfRelease := make(chan struct{}), make(chan struct{})
	var isoBuilds atomic.Int32
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	if _, err := sf.get(shortCtx, "iso", func(buildCtx context.Context) (int, error) {
		isoBuilds.Add(1)
		close(sfStarted)
		select {
		case <-sfRelease:
			return 99, nil
		case <-buildCtx.Done():
			return 0, buildCtx.Err()
		}
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected callerCtx DeadlineExceeded, got %v", err)
	}
	<-sfStarted
	close(sfRelease)
	if v, err := sf.get(context.Background(), "iso", func(context.Context) (int, error) {
		isoBuilds.Add(1)
		return -1, nil
	}); err != nil || v != 99 || isoBuilds.Load() != 1 {
		t.Fatalf("expected shared build to complete cleanly once despite earlier caller timeout, got (%d, %v, builds=%d)", v, err, isoBuilds.Load())
	}

	// 4. Cached GoIR/LIR fixtures and filtered CGU clones are strictly frozen,
	// and cloneFilteredFrozenCGU rejects CGUs carrying DWARF Debug/DebugMeta.
	spec := hostTarget()
	if fe := getSharedRuntimeFrontend(t, spec, freestandingClosedO2Config()); !fe.goPkg.IsFrozen() {
		t.Fatal("cached frontend *goir.Package must be frozen")
	}
	kClosed, closedPipe, err := loadRuntimePipeline(spec, freestandingClosedO2Config())
	if err != nil || !closedPipe.cgu.IsFrozen() {
		t.Fatalf("closed pipeline invalid/unfrozen: err=%v", err)
	}
	filtered, ferr := cloneFilteredFrozenCGU(closedPipe.cgu, map[string]bool{"runtime.rtInitMainThread": true})
	if ferr != nil {
		t.Fatalf("cloneFilteredFrozenCGU: %v", ferr)
	}
	if !closedPipe.cgu.IsFrozen() || !filtered.IsFrozen() {
		t.Fatal("both source and filtered CGUs must remain frozen")
	}
	if filtered.Func("runtime.rtInitMainThread") != nil || closedPipe.cgu.Func("runtime.rtInitMainThread") == nil {
		t.Fatal("cloneFilteredFrozenCGU did not isolate skipped function without mutating source")
	}
	dbgCGU := lir.NewCGU("dbg", 8)
	dbgCGU.Debug = &lir.DebugInfo{AddrSize: 8, DWARFVersion: 5}
	if err := dbgCGU.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(dbgCGU): %v", err)
	}
	if _, err := cloneFilteredFrozenCGU(dbgCGU, nil); err == nil || !strings.Contains(err.Error(), "DWARF Debug") {
		t.Fatalf("expected cloneFilteredFrozenCGU to reject CGU.Debug, got %v", err)
	}
	metaCGU := lir.NewCGU("meta", 8)
	fn := metaCGU.AddFunc(lir.FuncSpec{Sym: "example.f"})
	fn.DebugMeta = &lir.FuncDebugMeta{}
	if err := metaCGU.VerifyAndFreeze(); err != nil {
		t.Fatalf("VerifyAndFreeze(metaCGU): %v", err)
	}
	if _, err := cloneFilteredFrozenCGU(metaCGU, nil); err == nil || !strings.Contains(err.Error(), "DebugMeta") {
		t.Fatalf("expected cloneFilteredFrozenCGU to reject Func.DebugMeta, got %v", err)
	}

	kOpen, openPipe, err := loadRuntimePipeline(spec, freestandingOpenWorldConfig(backend.OptO2))
	if err != nil || openPipe.coroPkg == nil || !openPipe.coroPkg.IsFrozen() || !openPipe.cgu.IsFrozen() {
		t.Fatalf("open-world pipeline invalid/unfrozen: err=%v", err)
	}

	// 5. Distinct compilation config knobs must produce distinct cache keys.
	baseFE, _, err := frontendKeyForConfig(spec, freestandingClosedO2Config())
	if err != nil {
		t.Fatalf("frontendKeyForConfig(base): %v", err)
	}
	sanCfg := freestandingClosedO2Config()
	sanCfg.sanitizer = true
	sanFE, _, _ := frontendKeyForConfig(spec, sanCfg)
	gcCfg := freestandingClosedO2Config()
	gcCfg.gcProfile = "compact"
	gcFE, _, _ := frontendKeyForConfig(spec, gcCfg)
	schedCfg := freestandingClosedO2Config()
	schedCfg.scheduler = "cooperative"
	schedFE, _, _ := frontendKeyForConfig(spec, schedCfg)
	minorCfg := freestandingClosedO2Config()
	minorCfg.goMinor = 26
	minorFE, _, _ := frontendKeyForConfig(spec, minorCfg)
	otherSpec := resolveSpec(t, "linux", "amd64")
	if otherSpec.GOOS == spec.GOOS && otherSpec.GOARCH == spec.GOARCH {
		otherSpec = resolveSpec(t, "darwin", "arm64")
	}
	otherFE, _, _ := frontendKeyForConfig(otherSpec, freestandingClosedO2Config())
	for name, other := range map[string]runtimeFrontendKey{
		"sanitizer": sanFE,
		"gcProfile": gcFE,
		"scheduler": schedFE,
		"goMinor":   minorFE,
		"target":    otherFE,
	} {
		if other == baseFE {
			t.Fatalf("frontend key failed to distinguish %s", name)
		}
	}

	kO0 := runtimePipelineKey{ipa: kOpen.ipa, optLevel: backend.OptO0, gcCapsProfile: gc.ProfilePrecise}
	kPreempt := runtimePipelineKey{
		ipa: runtimeIPAKey{
			frontend: kOpen.ipa.frontend, openWorld: kOpen.ipa.openWorld,
			includeDepSums: kOpen.ipa.includeDepSums, loopPreempt: true,
		},
		optLevel: backend.OptO2, gcCapsProfile: gc.ProfilePrecise,
	}
	kGC := runtimePipelineKey{ipa: kOpen.ipa, optLevel: backend.OptO2, gcCapsProfile: gc.ProfileLinear}
	if kClosed == kOpen || kO0 == kOpen || kPreempt == kOpen || kGC == kOpen {
		t.Fatal("distinct runtime compilation configs must map to distinct pipeline keys")
	}
}

// TestRuntimeTargetKeyCoversSpecFields uses reflection to verify that EVERY
// exported field of target.Spec either affects makeRuntimeTargetKey or is
// explicitly listed as a non-compilation hardware/flash/debug-only field.
func TestRuntimeTargetKeyCoversSpecFields(t *testing.T) {
	t.Parallel()

	// Hardware flashing, serial monitor, and external debugger fields do not
	// affect runtime compilation, GoIR/LIR lowering, or codegen.
	nonCompilationFields := map[string]bool{
		"Emulator":          true,
		"DebugServer":       true,
		"GDB":               true,
		"OpenOCDInterface":  true,
		"OpenOCDTransport":  true,
		"OpenOCDTarget":     true,
		"OpenOCDCommands":   true,
		"OpenOCDVerify":     true,
		"JLinkDevice":       true,
		"UF2FamilyID":       true,
		"FlashMethod":       true,
		"FlashCommand":      true,
		"FlashSize":         true,
		"Flash1200BpsReset": true,
		"Serial":            true,
		"SerialPort":        true,
		"MSDVolumeName":     true,
		"MSDFirmwareName":   true,
		"RP2040BootPatch":   true,
	}

	base := *resolveSpec(t, "linux", "amd64")
	baseKey := makeRuntimeTargetKey(&base)

	rt := reflect.TypeOf(target.Spec{})
	for i := range rt.NumField() {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		if nonCompilationFields[f.Name] {
			continue
		}
		mut := base
		fv := reflect.ValueOf(&mut).Elem().Field(i)
		switch fv.Kind() {
		case reflect.String:
			fv.SetString(fv.String() + "_mutated")
		case reflect.Slice:
			if fv.Type().Elem().Kind() == reflect.String {
				cur := slices.Clone(fv.Interface().([]string))
				fv.Set(reflect.ValueOf(append(cur, "mutated_entry")))
			} else {
				t.Fatalf("unhandled slice field type on target.Spec.%s: %v", f.Name, fv.Type())
			}
		case reflect.Int64:
			fv.SetInt(fv.Int() + 4096)
		case reflect.Uint64:
			fv.SetUint(fv.Uint() + 65536)
		case reflect.Bool:
			fv.SetBool(!fv.Bool())
		default:
			t.Fatalf("unhandled exported field kind on target.Spec.%s: %v", f.Name, fv.Kind())
		}
		if makeRuntimeTargetKey(&mut) == baseKey {
			t.Errorf("makeRuntimeTargetKey did not change when target.Spec.%s was mutated (update makeRuntimeTargetKey or nonCompilationFields)", f.Name)
		}
	}

	// Derived capability difference (e.g. Finalize() setting CapDwarfEH / widths).
	unfinalized := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	finalized := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	finalized.Finalize()
	if makeRuntimeTargetKey(unfinalized) == makeRuntimeTargetKey(finalized) {
		t.Fatal("makeRuntimeTargetKey must distinguish derived Spec.Caps()/WordSize()/PtrSize()")
	}
}
