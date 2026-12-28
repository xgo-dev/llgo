package overlay_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/ssa"
)

func funcCallsSym(fn *lir.Func, sym string) bool {
	if fn == nil {
		return false
	}
	for bi := range fn.NumBlocks() {
		blk := fn.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCall && v.AuxSym == sym {
				return true
			}
		}
	}
	return false
}

func funcHasConstInt(fn *lir.Func, want int64) bool {
	if fn == nil {
		return false
	}
	for bi := range fn.NumBlocks() {
		blk := fn.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpConstInt && v.AuxInt == want {
				return true
			}
		}
	}
	return false
}

func funcHasStdcallIndirect(fn *lir.Func) bool {
	if fn == nil {
		return false
	}
	for bi := range fn.NumBlocks() {
		blk := fn.Block(ssa.BlockID(bi))
		for vi := range blk.NumValues() {
			v := blk.Value(vi)
			if v.Op == lir.OpCallIndirect && lir.CallConv(v.AuxInt) == lir.CCStdcall && (v.Flags&lir.FlagNoUnwind) != 0 {
				return true
			}
		}
	}
	return false
}

// TestRuntimeAsymmetricCBarrierOSGate locks down the OS asymmetric memory
// barrier substrate across Linux (amd64/arm64/386/arm sys_membarrier syscall
// numbers and PRIVATE_EXPEDITED / REGISTER_PRIVATE_EXPEDITED commands) and
// Windows (amd64 kernel32.dll FlushProcessWriteBuffers resolution and direct
// non-blocking stdcall indirect invocation with zero write barriers).
func TestRuntimeAsymmetricCBarrierOSGate(t *testing.T) {
	t.Parallel()

	linuxCases := []struct {
		goarch string
		sysNr  int64
	}{
		{"amd64", 324},
		{"arm64", 283},
		{"386", 375},
		{"arm", 389},
	}

	for _, tc := range linuxCases {
		t.Run("linux_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			spec := resolveSpec(t, "linux", tc.goarch)
			cgu := compileRuntimeOverlayCGU(t, spec)

			fn := cgu.Func("runtime.osAsymBarrier")
			if fn == nil {
				t.Fatalf("linux/%s: missing runtime.osAsymBarrier", tc.goarch)
			}
			if !funcHasConstInt(fn, tc.sysNr) {
				t.Errorf("linux/%s: runtime.osAsymBarrier missing sys_membarrier syscall nr %d", tc.goarch, tc.sysNr)
			}
			// MEMBARRIER_CMD_PRIVATE_EXPEDITED = 1<<3 (8),
			// MEMBARRIER_CMD_REGISTER_PRIVATE_EXPEDITED = 1<<4 (16).
			if !funcHasConstInt(fn, 8) || !funcHasConstInt(fn, 16) {
				t.Errorf("linux/%s: runtime.osAsymBarrier missing membarrier cmd constants (8 and 16)", tc.goarch)
			}

			if tc.goarch == "amd64" || tc.goarch == "arm64" {
				for _, caller := range []string{"runtime.rtInitMainThread", "runtime.gcStopTheWorld", "runtime.rtSysmonRetakeOne"} {
					cf := cgu.Func(caller)
					if cf == nil {
						t.Errorf("linux/%s: missing %s", tc.goarch, caller)
						continue
					}
					// osAsymBarrier is small enough that midend opt may inline it directly.
					if !funcCallsSym(cf, "runtime.osAsymBarrier") && !funcHasConstInt(cf, tc.sysNr) {
						t.Errorf("linux/%s: %s must call or inline runtime.osAsymBarrier (sysNr=%d)", tc.goarch, caller, tc.sysNr)
					}
				}
				irArt := getSharedRuntimeIR(t, spec, freestandingClosedO2Config(), backend.OptO2)
				wantNr := fmt.Sprintf("i64 %d", tc.sysNr)
				if !strings.Contains(irArt.ir, wantNr) {
					t.Errorf("linux/%s: runtime IR missing syscall number literal %q", tc.goarch, wantNr)
				}
			}
		})
	}

	t.Run("windows_amd64", func(t *testing.T) {
		t.Parallel()
		spec := resolveSpec(t, "windows", "amd64")
		cgu := compileRuntimeOverlayCGU(t, spec)

		fn := cgu.Func("runtime.osAsymBarrier")
		if fn == nil {
			t.Fatal("windows/amd64: missing runtime.osAsymBarrier")
		}
		if !funcCallsSym(fn, "GetModuleHandleA") {
			t.Error("windows/amd64: runtime.osAsymBarrier must resolve kernel32.dll via GetModuleHandleA")
		}
		if !funcCallsSym(fn, "GetProcAddress") {
			t.Error("windows/amd64: runtime.osAsymBarrier must resolve FlushProcessWriteBuffers via GetProcAddress")
		}
		if funcCallsSym(fn, "runtime.rtCallWinVoid0") {
			t.Error("windows/amd64: runtime.osAsymBarrier must lower rtCallWinVoid0 inline to direct OpCallIndirect")
		}
		if !funcHasStdcallIndirect(fn) {
			t.Error("windows/amd64: runtime.osAsymBarrier missing direct CCStdcall FlagNoUnwind OpCallIndirect for FlushProcessWriteBuffers")
		}
		for bi := range fn.NumBlocks() {
			blk := fn.Block(ssa.BlockID(bi))
			for vi := range blk.NumValues() {
				v := blk.Value(vi)
				if v.Op == lir.OpCall && (v.AuxSym == "runtime.gcWriteBarrier" || v.AuxSym == "runtime.gcAlloc") {
					t.Errorf("windows/amd64: runtime.osAsymBarrier emitted forbidden call to %s", v.AuxSym)
				}
			}
		}

		irArt := getSharedRuntimeIR(t, spec, freestandingClosedO2Config(), backend.OptO2)
		if !strings.Contains(irArt.ir, "FlushProcessWriteBuffers") {
			t.Error("windows/amd64: runtime IR missing FlushProcessWriteBuffers symbol string")
		}
		if !strings.Contains(irArt.ir, "kernel32.dll") {
			t.Error("windows/amd64: runtime IR missing kernel32.dll symbol string")
		}

		initFn := cgu.Func("runtime.rtInitMainThread")
		if initFn == nil || (!funcCallsSym(initFn, "runtime.osAsymBarrier") && !funcCallsSym(initFn, "GetProcAddress")) {
			t.Error("windows/amd64: runtime.rtInitMainThread must call or inline runtime.osAsymBarrier")
		}
		for _, caller := range []string{"runtime.gcStopTheWorld", "runtime.rtSysmonRetakeOne"} {
			cf := cgu.Func(caller)
			if cf == nil || (!funcCallsSym(cf, "runtime.osAsymBarrier") && !funcHasStdcallIndirect(cf)) {
				t.Errorf("windows/amd64: %s must call or inline runtime.osAsymBarrier", caller)
			}
		}
	})
}
