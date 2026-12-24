package sys_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/internal/runtime/sys"
	"github.com/xgo-dev/llgo/target"
)

func TestHostTLSStateMatchesCanonicalLayout(t *testing.T) {
	ws := int64(unsafe.Sizeof(unsafe.Pointer(nil)))
	want := sys.TLSLayoutForTarget(ws, ws)

	var s sys.HostTLSState
	if got := int64(unsafe.Offsetof(s.GCFrame)); got != want.GCFrameOffset {
		t.Fatalf("GCFrame offset = %d, want %d", got, want.GCFrameOffset)
	}
	if got := int64(unsafe.Offsetof(s.SuspFrame)); got != want.SuspFrameOffset {
		t.Fatalf("SuspFrame offset = %d, want %d", got, want.SuspFrameOffset)
	}
	if got := int64(unsafe.Offsetof(s.CurM)); got != want.CurMOffset {
		t.Fatalf("CurM offset = %d, want %d", got, want.CurMOffset)
	}
	if got := int64(unsafe.Offsetof(s.CurG)); got != want.CurGOffset {
		t.Fatalf("CurG offset = %d, want %d", got, want.CurGOffset)
	}
	if got := int64(unsafe.Offsetof(s.ClosureCtx)); got != want.ClosureCtxOffset {
		t.Fatalf("ClosureCtx offset = %d, want %d", got, want.ClosureCtxOffset)
	}
	if got := int64(unsafe.Sizeof(s)); got != want.Size {
		t.Fatalf("HostTLSState size = %d, want %d", got, want.Size)
	}
	if got := int64(unsafe.Alignof(s)); got != want.Align {
		t.Fatalf("HostTLSState align = %d, want %d", got, want.Align)
	}

	var m sys.HostMState
	if got := int64(unsafe.Offsetof(m.CState)); got != want.MCStateOffset {
		t.Fatalf("HostMState.CState offset = %d, want %d", got, want.MCStateOffset)
	}

	// Verify LP64, ILP32, and Wasm32 (64-bit Go word, 32-bit phys addr) contracts.
	lp64 := sys.TLSLayoutForTarget(8, 8)
	if lp64.Size != 40 || lp64.GCFrameOffset != 0 || lp64.SuspFrameOffset != 8 ||
		lp64.CurMOffset != 16 || lp64.CurGOffset != 24 || lp64.ClosureCtxOffset != 32 || lp64.MCStateOffset != 0 {
		t.Fatalf("unexpected LP64 TLS layout: %+v", lp64)
	}
	ilp32 := sys.TLSLayoutForTarget(4, 4)
	if ilp32.Size != 20 || ilp32.GCFrameOffset != 0 || ilp32.SuspFrameOffset != 4 ||
		ilp32.CurMOffset != 8 || ilp32.CurGOffset != 12 || ilp32.ClosureCtxOffset != 16 || ilp32.MCStateOffset != 0 {
		t.Fatalf("unexpected ILP32 TLS layout: %+v", ilp32)
	}
	wasm32 := sys.TLSLayoutForTarget(8, 4)
	if wasm32.Size != 40 || wasm32.GCFrameOffset != 0 || wasm32.SuspFrameOffset != 8 ||
		wasm32.CurMOffset != 16 || wasm32.CurGOffset != 24 || wasm32.ClosureCtxOffset != 32 || wasm32.MCStateOffset != 0 {
		t.Fatalf("unexpected Wasm32 TLS layout: %+v", wasm32)
	}
}

func TestCFenceEpochSaturationAndConcurrency(t *testing.T) {
	if got := sys.CFenceNextEpoch(sys.CFenceEpochInitial); got != 3 {
		t.Fatalf("next(1) = %d, want 3", got)
	}
	if got := sys.CFenceNextEpoch(sys.CFenceEpochMaxActive); got != sys.CFenceEpochSaturated {
		t.Fatalf("next(MaxActive) = %#x, want Saturated (%#x)", got, sys.CFenceEpochSaturated)
	}
	if got := sys.CFenceNextEpoch(sys.CFenceEpochSaturated); got != sys.CFenceEpochSaturated {
		t.Fatalf("next(Saturated) = %#x, must stay saturated", got)
	}

	ctrl := sys.NewCFenceController()
	var siteSafe, siteUnsafe atomic.Uint32

	// Site 1 probes safe, caches epoch 1; site 2 probes unsafe, caches epoch 2.
	if dec := ctrl.Decide(&siteSafe, func() bool { return true }); dec != sys.CFenceDirectSafe {
		t.Fatalf("siteSafe initial = %v, want DirectSafe", dec)
	}
	if dec := ctrl.Decide(&siteUnsafe, func() bool { return false }); dec != sys.CFenceFenced {
		t.Fatalf("siteUnsafe initial = %v, want Fenced", dec)
	}
	if siteSafe.Load() != 1 || siteUnsafe.Load() != 2 {
		t.Fatalf("unexpected site tokens: safe=%d unsafe=%d", siteSafe.Load(), siteUnsafe.Load())
	}

	// Fast-path hits must not invoke probe callback.
	if dec := ctrl.Decide(&siteSafe, func() bool { t.Fatal("unexpected re-probe on safe hit"); return false }); dec != sys.CFenceDirectSafe {
		t.Fatalf("siteSafe cached = %v, want DirectSafe", dec)
	}
	if dec := ctrl.Decide(&siteUnsafe, func() bool { t.Fatal("unexpected re-probe on fenced hit"); return true }); dec != sys.CFenceFenced {
		t.Fatalf("siteUnsafe cached = %v, want Fenced", dec)
	}

	// Advance global epoch (unsafe DSO loaded): siteSafe must re-probe cleanly.
	if next := ctrl.AdvanceUnsafe(); next != 3 {
		t.Fatalf("AdvanceUnsafe = %d, want 3", next)
	}
	reprobed := false
	if dec := ctrl.Decide(&siteSafe, func() bool { reprobed = true; return false }); dec != sys.CFenceFenced || !reprobed {
		t.Fatalf("post-advance siteSafe = %v (reprobed=%v), want Fenced+reprobed", dec, reprobed)
	}

	// Saturated epoch always forces Fenced regardless of site token.
	for _, tok := range []uint32{0, 1, 2, sys.CFenceEpochMaxActive, sys.CFenceEpochSaturated} {
		if dec := sys.CFenceClassifySite(tok, sys.CFenceEpochSaturated); dec != sys.CFenceFenced {
			t.Fatalf("ClassifySite(%#x, Saturated) = %v, want Fenced", tok, dec)
		}
	}

	// Concurrent readers and epoch advances under -race.
	var wg sync.WaitGroup
	var sharedSite atomic.Uint32
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				if i%25 == 0 {
					ctrl.AdvanceUnsafe()
				}
				dec := ctrl.Decide(&sharedSite, func() bool { return i%2 == 0 })
				if dec != sys.CFenceDirectSafe && dec != sys.CFenceFenced {
					t.Errorf("unexpected Decide result %v", dec)
				}
			}
		}()
	}
	wg.Wait()
}

func TestPlatformSpecsAndNativeAsmStubs(t *testing.T) {
	specs := []struct {
		goos, goarch string
		wantLink     sys.LinkMode
		wantEH       sys.EHModel
		wantPage     int64
		wantSyscalls bool
	}{
		{"linux", "amd64", sys.LinkModeDirectSyscall, sys.EHDWARF, 4096, true},
		{"linux", "arm64", sys.LinkModeDirectSyscall, sys.EHDWARF, 4096, true},
		{"darwin", "arm64", sys.LinkModeLibSystem, sys.EHDWARF, 16384, false},
		{"darwin", "amd64", sys.LinkModeLibSystem, sys.EHDWARF, 4096, false},
		{"windows", "amd64", sys.LinkModeWin32DLL, sys.EHSEH, 4096, false},
		{"windows", "arm64", sys.LinkModeWin32DLL, sys.EHSEH, 4096, false},
		{"windows", "386", sys.LinkModeWin32DLL, sys.EHSEH, 4096, false},
		{"wasip1", "wasm", sys.LinkModeWasmImport, sys.EHSJLJ, 65536, false},
		{"js", "wasm", sys.LinkModeWasmImport, sys.EHSJLJ, 65536, false},
	}

	for _, tc := range specs {
		ps, err := sys.PlatformSpecFor(&target.Spec{GOOS: tc.goos, GOARCH: tc.goarch})
		if err != nil {
			t.Fatalf("PlatformSpecFor(%s/%s): %v", tc.goos, tc.goarch, err)
		}
		if ps.LinkMode != tc.wantLink || ps.EHModel != tc.wantEH || ps.PageSize != tc.wantPage {
			t.Fatalf("PlatformSpecFor(%s/%s) = %+v", tc.goos, tc.goarch, ps)
		}
		if tc.wantSyscalls {
			if ps.LinuxSyscalls == nil || ps.LinuxSyscalls.Mmap == 0 || ps.LinuxSyscalls.Futex == 0 || ps.LinuxSyscalls.ExitGroup == 0 {
				t.Fatalf("missing Linux syscall numbers for %s/%s: %+v", tc.goos, tc.goarch, ps.LinuxSyscalls)
			}
		} else if len(ps.DirectSymbols) == 0 {
			t.Fatalf("missing DirectSymbols for %s/%s", tc.goos, tc.goarch)
		}
	}

	// Verify asm stubs exist for all 4 native targets and compile cleanly with host clang.
	for _, pair := range [][2]string{{"darwin", "arm64"}, {"linux", "arm64"}, {"darwin", "amd64"}, {"linux", "amd64"}} {
		asm, err := sys.AsmStubs(&target.Spec{GOOS: pair[0], GOARCH: pair[1]})
		if err != nil || !strings.Contains(asm, "llgo_setjmp") || !strings.Contains(asm, "llgo_longjmp") {
			t.Fatalf("AsmStubs(%s/%s) invalid: err=%v", pair[0], pair[1], err)
		}
		if pair[0] == "linux" && !strings.Contains(asm, "llgo_syscall6") {
			t.Fatalf("Linux AsmStubs(%s/%s) missing llgo_syscall6", pair[0], pair[1])
		}
		if pair[1] == "arm64" {
			// 21 callee-saved 8-byte regs (x19..x30, sp, d8..d15) span [0..168).
			if !strings.Contains(asm, "[x0, #152]") || strings.Contains(asm, "[x0, #168]") {
				t.Fatalf("ARM64 AsmStubs(%s/%s) unexpected jmpbuf offsets", pair[0], pair[1])
			}
		}
	}

	if clang, err := exec.LookPath("clang"); err == nil && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") && (runtime.GOARCH == "arm64" || runtime.GOARCH == "amd64") {
		asm, err := sys.AsmStubs(&target.Spec{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH})
		if err != nil {
			t.Fatalf("AsmStubs(host): %v", err)
		}
		outObj := filepath.Join(t.TempDir(), "stubs.o")
		cmd := exec.Command(clang, "-x", "assembler", "-c", "-o", outObj, "-")
		cmd.Stdin = strings.NewReader(asm)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("clang failed to assemble host sys stubs: %v\n%s", err, stderr.String())
		}
		if info, err := os.Stat(outObj); err != nil || info.Size() == 0 {
			t.Fatalf("expected non-empty stubs.o: err=%v", err)
		}
	}
}

func TestForkSTWCoordinatorAndOSPrimitives(t *testing.T) {
	var coord sys.ForkSTWCoordinator
	var active atomic.Int32
	var wg sync.WaitGroup

	// Interleave BeforeFork/AfterForkParent with EnterSTW/ExitSTW and WithRTLock under -race.
	for w := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 100 {
				if (id+i)%2 == 0 {
					coord.BeforeFork()
					if active.Add(1) != 1 {
						t.Errorf("BeforeFork overlapped with STW or another fork")
					}
					coord.WithRTLock(func() {})
					active.Add(-1)
					coord.AfterForkParent()
				} else {
					coord.EnterSTW()
					if active.Add(1) != 1 {
						t.Errorf("EnterSTW overlapped with BeforeFork or another STW")
					}
					coord.WithRTLock(func() {})
					active.Add(-1)
					coord.ExitSTW()
				}
			}
		}(w)
	}
	wg.Wait()

	// Simulated child reset leaves locks usable.
	coord.BeforeFork()
	coord.AfterForkChild()
	coord.EnterSTW()
	if !coord.InSTW() || coord.InFork() {
		t.Fatal("unexpected coordinator state after child reset")
	}
	coord.ExitSTW()

	// OS page allocation, read/write, and release.
	buf, err := sys.OSAlloc(sys.PageSize() + 123)
	if err != nil {
		t.Fatalf("OSAlloc: %v", err)
	}
	if len(buf) < sys.PageSize()*2 || len(buf)%sys.PageSize() != 0 {
		t.Fatalf("OSAlloc len = %d, want page-aligned >= %d", len(buf), sys.PageSize()*2)
	}
	buf[0] = 0xAB
	buf[len(buf)-1] = 0xCD
	if err := sys.OSFree(buf); err != nil {
		t.Fatalf("OSFree: %v", err)
	}

	t0 := sys.MonotonicNanos()
	t1 := sys.MonotonicNanos()
	if t1 < t0 {
		t.Fatalf("MonotonicNanos went backwards: %d -> %d", t0, t1)
	}

	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		defer r.Close()
		n, err := sys.WriteFD(int(w.Fd()), []byte("llgo-sys"))
		_ = w.Close()
		if err != nil || n != 8 {
			t.Fatalf("WriteFD = (%d, %v), want (8, nil)", n, err)
		}
		got := make([]byte, 16)
		rn, _ := r.Read(got)
		if string(got[:rn]) != "llgo-sys" {
			t.Fatalf("pipe read %q, want %q", string(got[:rn]), "llgo-sys")
		}
	}
}
