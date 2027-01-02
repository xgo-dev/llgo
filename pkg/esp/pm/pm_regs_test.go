//go:build esp32s31

// Host tests for the S31 CPU frequency sequences and the idle light-sleep
// hook logic (pm_regs_esp32s31.go): the register window is a plain word map,
// so the divider programming, the soc_clk_update poll and the hook's
// decisions run on a host build with -tags esp32s31.
package pm

import (
	"errors"
	"testing"
	"time"
)

// fakePMRegs is a word map with a scripted soc_clk_update handshake: the
// update bit reads back 1 for updateReads reads before it clears, or forever
// when updateStuck is set.
type fakePMRegs struct {
	words       map[uintptr]uint32
	updateReads int
	updateStuck bool
	writes      []uintptr
}

func newFakePMRegs() *fakePMRegs {
	return &fakePMRegs{words: map[uintptr]uint32{}}
}

func (r *fakePMRegs) read(addr uintptr) uint32 {
	if addr == regRootClkCtrl0 && r.words[addr]&1 != 0 {
		if r.updateStuck || r.updateReads > 0 {
			if r.updateReads > 0 {
				r.updateReads--
			}
			return 1
		}
		r.words[addr] &^= 1
	}
	return r.words[addr]
}

func (r *fakePMRegs) write(addr uintptr, v uint32) {
	r.writes = append(r.writes, addr)
	r.words[addr] = v
}

// Read32/Write32/SetPsramBusClock implement the exported pmReg window the
// MSPI speed-mode sync drives (the same interface as sleep.MspiReg).
func (r *fakePMRegs) Read32(addr uintptr) uint32     { return r.read(addr) }
func (r *fakePMRegs) Write32(addr uintptr, v uint32) { r.write(addr, v) }

// SetPsramBusClock records the paired PSRAM controller bus clock write in
// the write order, the way the bare-metal binding does it in one cache-safe
// step.
func (r *fakePMRegs) SetPsramBusClock(mspi0, mspi1 uint32) {
	r.writes = append(r.writes, psramMspi0ClkAddr, psramMspi1ClkAddr)
	r.words[psramMspi0ClkAddr] = mspi0
	r.words[psramMspi1ClkAddr] = mspi1
}

func (r *fakePMRegs) wrote(addr uintptr) bool {
	for _, a := range r.writes {
		if a == addr {
			return true
		}
	}
	return false
}

// loadCPLL puts the fake window into the state the bare-metal boot leaves:
// the CPU runs from the 320 MHz CPLL (fb 8, ref 1).
func loadCPLL(r *fakePMRegs) {
	r.words[regSocClkSel] = socClkSelCPLL
	r.words[regCPLLDiv] = 8<<cpllFbDivShift | 1<<cpllRefDivShift
}

func TestCpllMHz(t *testing.T) {
	r := newFakePMRegs()
	checks := []struct {
		name string
		reg  uint32
		want int
	}{
		{"320", 8<<cpllFbDivShift | 1<<cpllRefDivShift, 320},
		{"160", 4<<cpllFbDivShift | 1<<cpllRefDivShift, 160},
		{"divide-by-2", 6<<cpllFbDivShift | 2<<cpllRefDivShift, 120},
		{"ref-zero", 8 << cpllFbDivShift, 0},
	}
	for _, c := range checks {
		r.words[regCPLLDiv] = c.reg
		if got := cpllMHz(r); got != c.want {
			t.Errorf("%s: cpllMHz = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestProgramCPUFreqTable(t *testing.T) {
	for _, tc := range []struct {
		mhz                int
		cpu, mem, sys, apb uint32
	}{
		{Freq320MHz, 0, 1, 2, 1},
		{Freq160MHz, 1, 0, 1, 1},
		{Freq80MHz, 3, 0, 0, 1},
		{Freq53MHz, 5, 0, 0, 0},
	} {
		r := newFakePMRegs()
		loadCPLL(r)
		// Preload the fractional fields; the integer divider write must
		// zero them (freqCtrlDivMask covers them) while keeping the bits
		// above the mask.
		r.words[regCPUFreqCtrl0] = 0xdead0000 | 0x3fff
		r.words[regMemFreqCtrl0] = 0xdead0000
		r.words[regSysFreqCtrl0] = 0x3fff
		r.words[regAPBFreqCtrl0] = 0x3fff
		var updated []uint32
		rc := programCPUFreq(r, tc.mhz, func(v uint32) { updated = append(updated, v) })
		if rc != 0 {
			t.Fatalf("%d MHz: rc = %#x, want 0", tc.mhz, rc)
		}
		checks := []struct {
			name string
			addr uintptr
			want uint32
		}{
			{"cpu", regCPUFreqCtrl0, 0xdead0000 | tc.cpu},
			{"mem", regMemFreqCtrl0, 0xdead0000 | tc.mem},
			{"sys", regSysFreqCtrl0, tc.sys},
			{"apb", regAPBFreqCtrl0, tc.apb},
			{"update", regRootClkCtrl0, 0},
		}
		for _, c := range checks {
			if got := r.words[c.addr]; got != c.want {
				t.Errorf("%d MHz: %s divider = %#x, want %#x", tc.mhz, c.name, got, c.want)
			}
		}
		if len(updated) != 1 || updated[0] != uint32(tc.mhz) {
			t.Errorf("%d MHz: rom update calls = %v, want [%d]", tc.mhz, updated, tc.mhz)
		}
	}
}

func TestProgramCPUFreqRejects(t *testing.T) {
	// Unknown frequency: refused before any register access.
	r := newFakePMRegs()
	loadCPLL(r)
	var updated []uint32
	rc := programCPUFreq(r, 100, func(v uint32) { updated = append(updated, v) })
	if rc != errInvalidFreq {
		t.Fatalf("unknown freq: rc = %#x, want errInvalidFreq", rc)
	}
	if len(r.writes) != 0 {
		t.Fatalf("unknown freq wrote registers: %#x", r.writes)
	}

	// The root clock is not the CPLL.
	r = newFakePMRegs()
	loadCPLL(r)
	r.words[regSocClkSel] = 0 // XTAL
	if rc := programCPUFreq(r, Freq160MHz, nil); rc != errNotCPLL {
		t.Fatalf("XTAL root: rc = %#x, want errNotCPLL", rc)
	}
	if len(r.writes) != 0 {
		t.Fatalf("non-CPLL switch wrote registers: %#x", r.writes)
	}

	// The CPLL is not configured at 320 MHz.
	r = newFakePMRegs()
	loadCPLL(r)
	r.words[regCPLLDiv] = 4<<cpllFbDivShift | 1<<cpllRefDivShift // 160 MHz
	if rc := programCPUFreq(r, Freq160MHz, nil); rc != errCPLLNot320 {
		t.Fatalf("160 MHz CPLL: rc = %#x, want errCPLLNot320", rc)
	}
}

func TestProgramCPUFreqUpdateHandshake(t *testing.T) {
	// The update bit stays set for two reads before the tree latches:
	// the sequence polls until it clears, then reports the ROM update.
	r := newFakePMRegs()
	loadCPLL(r)
	r.updateReads = 2
	var updated []uint32
	rc := programCPUFreq(r, Freq160MHz, func(v uint32) { updated = append(updated, v) })
	if rc != 0 {
		t.Fatalf("rc = %#x, want 0 after a delayed update latch", rc)
	}
	if len(updated) != 1 || updated[0] != Freq160MHz {
		t.Fatalf("rom update calls = %v, want [%d]", updated, Freq160MHz)
	}

	// A stuck update bit times out and does not touch the ROM variable.
	r = newFakePMRegs()
	loadCPLL(r)
	r.updateStuck = true
	updated = nil
	rc = programCPUFreq(r, Freq160MHz, func(v uint32) { updated = append(updated, v) })
	if rc != errBusUpdateTimeout {
		t.Fatalf("stuck update: rc = %#x, want errBusUpdateTimeout", rc)
	}
	if len(updated) != 0 {
		t.Fatalf("timed out update still called the ROM hook: %v", updated)
	}
}

func TestProgramCPUFreqNilRomHook(t *testing.T) {
	r := newFakePMRegs()
	loadCPLL(r)
	if rc := programCPUFreq(r, Freq80MHz, nil); rc != 0 {
		t.Fatalf("rc = %#x, want 0 with a nil ROM hook", rc)
	}
}

func TestSetS31IdleHook(t *testing.T) {
	var log []string
	slow := func() uint32 {
		log = append(log, "slow")
		return 136000
	}
	set := func(v int32) {
		log = append(log, "set")
		if v == 1 {
			log = append(log, "set-1")
		} else {
			log = append(log, "set-0")
		}
	}

	setS31IdleHook(true, slow, set)
	if len(log) != 3 || log[0] != "slow" || log[1] != "set" || log[2] != "set-1" {
		t.Fatalf("enable order = %v, want slow clock calibrated before the hook is installed", log)
	}

	log = log[:0]
	setS31IdleHook(false, slow, set)
	if len(log) != 2 || log[0] != "set" || log[1] != "set-0" {
		t.Fatalf("disable order = %v, want only the hook cleared", log)
	}
}

func TestS31IdleLightSleep(t *testing.T) {
	t.Run("not-ready", func(t *testing.T) {
		called := false
		rc := s31IdleLightSleep(1000, idleHookDeps{
			ready:       func() bool { return false },
			slowClockHz: func() uint32 { called = true; return 136000 },
			park:        func(time.Duration) (uint64, error) { called = true; return 0, nil },
		})
		if rc != 0 || called {
			t.Fatalf("rc = %d called=%v, want 0 with nothing else touched", rc, called)
		}
	})

	t.Run("no-slow-clock", func(t *testing.T) {
		parked := false
		rc := s31IdleLightSleep(1000, idleHookDeps{
			ready:       func() bool { return true },
			slowClockHz: func() uint32 { return 0 },
			park: func(time.Duration) (uint64, error) {
				parked = true
				return 0, nil
			},
		})
		if rc != 0 || parked {
			t.Fatalf("rc = %d parked=%v, want 0 without parking", rc, parked)
		}
	})

	t.Run("park-error", func(t *testing.T) {
		added, accounted := false, false
		rc := s31IdleLightSleep(1000, idleHookDeps{
			ready:       func() bool { return true },
			slowClockHz: func() uint32 { return 136000 },
			park: func(time.Duration) (uint64, error) {
				return 0, errors.New("pmu reject")
			},
			addClock: func(uint32) { added = true },
			account:  func(uint64, uint32) { accounted = true },
		})
		if rc != 0 || added || accounted {
			t.Fatalf("rc = %d added=%v accounted=%v, want 0 and no accounting on a failed park",
				rc, added, accounted)
		}
	})

	t.Run("happy", func(t *testing.T) {
		var gotDur time.Duration
		var added uint32
		var accTicks uint64
		var accHz uint32
		rc := s31IdleLightSleep(20000, idleHookDeps{
			ready:       func() bool { return true },
			slowClockHz: func() uint32 { return 136000 },
			park: func(d time.Duration) (uint64, error) {
				gotDur = d
				return 2720, nil // 20 ms of LP ticks
			},
			addClock:   func(v uint32) { added = v },
			ticksPerUs: func() uint32 { return 16 },
			account: func(ticks uint64, hz uint32) {
				accTicks, accHz = ticks, hz
			},
		})
		if rc != 1 {
			t.Fatalf("rc = %d, want 1", rc)
		}
		if gotDur != 20*time.Millisecond {
			t.Errorf("park duration = %v, want 20ms", gotDur)
		}
		want := sleepTicksToClockTicks(2720, 136000, 16) // 320000 runtime ticks
		if added != want || added != 320000 {
			t.Errorf("clock delta = %d, want %d (320000)", added, want)
		}
		if accTicks != 2720 || accHz != 136000 {
			t.Errorf("accounted %d ticks at %d Hz, want 2720 at 136000", accTicks, accHz)
		}
	})
}

func TestS31AccountIdleSleep(t *testing.T) {
	resetPM()
	t.Cleanup(resetPM)
	s31AccountIdleSleep(136000, 136000) // one second
	s31AccountIdleSleep(680, 136000)    // 5 ms
	stats := GetStats()
	if stats.LightSleeps != 2 {
		t.Errorf("light sleeps = %d, want 2", stats.LightSleeps)
	}
	if stats.LightSleepMs != 1005 {
		t.Errorf("light sleep ms = %d, want 1005", stats.LightSleepMs)
	}
}

// The S31 PSRAM clock registers the MSPI speed-mode sync reads and writes
// (pkg/esp/sleep/sleep_mspi_esp32s31.go): PSRAM_CTRL0 in HP_SYS_CLKRST, the
// two PSRAM controller bus clock words, and the MPLL divider register.
const (
	psramCtrl0Addr    = uintptr(0x20587000 + 0x68)
	psramMspi0ClkAddr = uintptr(0x20502050)
	psramMspi1ClkAddr = uintptr(0x20503014)
	mpllDivAddr       = uintptr(0x20701054)
)

// loadPsram200 puts the fake window into the 200 MHz PSRAM clock state the
// S31 bring-up leaves: MPLL 400 MHz (fb 19), core divider 1, bus divider 2,
// core clock enabled, both controller words at the divider-2 encoding.
func loadPsram200(r *fakePMRegs) {
	r.words[psramCtrl0Addr] = 1<<5 | 1<<8 // sel = MPLL, core clock on, core div 1
	r.words[mpllDivAddr] = 19 << 3        // MPLL = 40*(19+1)/2 = 400 MHz
	bits := uint32(1)<<16 | 1             // divider 2: n=1, h=0
	r.words[psramMspi0ClkAddr] = bits
	r.words[psramMspi1ClkAddr] = bits
}

// writeIndex returns the position of the first write to addr in the recorded
// write order, or -1.
func (r *fakePMRegs) writeIndex(addr uintptr) int {
	for i, a := range r.writes {
		if a == addr {
			return i
		}
	}
	return -1
}

// TestProgramCPUFreqMspiSync pins the PSRAM speed-mode sync around the CPU
// frequency switch: the bus clock is lowered to 20 MHz before a switch to a
// frequency below the AXI constraint threshold and restored to 200 MHz after
// a switch that supports it, in the same order as IDF's do_switch.
func TestProgramCPUFreqMspiSync(t *testing.T) {
	r := newFakePMRegs()
	loadCPLL(r)
	loadPsram200(r)

	if rc := programCPUFreq(r, Freq80MHz, nil); rc != 0 {
		t.Fatalf("programCPUFreq(80) = %#x", rc)
	}
	low := uint32(19)<<16 | uint32(9)<<8 | 19 // divider 20 -> 20 MHz
	if r.words[psramMspi0ClkAddr] != low || r.words[psramMspi1ClkAddr] != low {
		t.Fatalf("80 MHz: PSRAM bus clock = %#x/%#x, want %#x",
			r.words[psramMspi0ClkAddr], r.words[psramMspi1ClkAddr], low)
	}
	// The slow-down runs before the CPU dividers are written, and the
	// restore does not run for a target that stays below the threshold.
	if i, j := r.writeIndex(psramMspi0ClkAddr), r.writeIndex(regCPUFreqCtrl0); i < 0 || j < 0 || i > j {
		t.Fatalf("PSRAM slow-down at write %d, CPU divider at %d: want the sync before the switch", i, j)
	}
	if n := len(r.writes); r.writes[n-1] != regRootClkCtrl0 {
		t.Fatalf("80 MHz: last write = %#x, want the update register", r.writes[n-1])
	}

	// Switching up: the CPU dividers are committed first, then the PSRAM
	// bus clock goes back to the configured 200 MHz divider.
	r = newFakePMRegs()
	loadCPLL(r)
	loadPsram200(r)
	r.words[psramCtrl0Addr] = 0 // skip the sync on the way down
	if rc := programCPUFreq(r, Freq80MHz, nil); rc != 0 {
		t.Fatalf("programCPUFreq(80) = %#x", rc)
	}
	r.words[psramCtrl0Addr] = 1<<5 | 1<<8
	r.words[psramMspi0ClkAddr] = low
	r.words[psramMspi1ClkAddr] = low
	r.writes = nil
	if rc := programCPUFreq(r, Freq320MHz, nil); rc != 0 {
		t.Fatalf("programCPUFreq(320) = %#x", rc)
	}
	high := uint32(1)<<16 | 1 // divider 2 -> 200 MHz
	if r.words[psramMspi0ClkAddr] != high || r.words[psramMspi1ClkAddr] != high {
		t.Fatalf("320 MHz: PSRAM bus clock = %#x/%#x, want %#x",
			r.words[psramMspi0ClkAddr], r.words[psramMspi1ClkAddr], high)
	}
	if i, j := r.writeIndex(psramMspi0ClkAddr), r.writeIndex(regRootClkCtrl0); i < 0 || j < 0 || i < j {
		t.Fatalf("PSRAM restore at write %d, update at %d: want the restore after the switch", i, j)
	}
}

// TestProgramCPUFreqMspiSyncBoundary pins the frequencies that keep the
// 200 MHz PSRAM bus: 160 MHz (160*4 >= 200*3) and 320 MHz write no bus
// clock word, and a 53 MHz target lowers it like 80 MHz does.
func TestProgramCPUFreqMspiSyncBoundary(t *testing.T) {
	for _, tc := range []struct {
		mhz int
		low bool
	}{
		{Freq160MHz, false},
		{Freq320MHz, false},
		{Freq53MHz, true},
	} {
		r := newFakePMRegs()
		loadCPLL(r)
		loadPsram200(r)
		if rc := programCPUFreq(r, tc.mhz, nil); rc != 0 {
			t.Fatalf("programCPUFreq(%d) = %#x", tc.mhz, rc)
		}
		wrote := r.writeIndex(psramMspi0ClkAddr) >= 0
		if wrote != tc.low {
			t.Errorf("%d MHz: PSRAM bus clock write = %v, want %v", tc.mhz, wrote, tc.low)
		}
	}
}

// TestProgramCPUFreqMspiSyncRefused pins that a switch refused before any
// register write (non-CPLL root) leaves the PSRAM bus clock alone.
func TestProgramCPUFreqMspiSyncRefused(t *testing.T) {
	r := newFakePMRegs()
	loadCPLL(r)
	loadPsram200(r)
	r.words[regSocClkSel] = 0 // XTAL root: errNotCPLL
	high := uint32(1)<<16 | 1
	if rc := programCPUFreq(r, Freq80MHz, nil); rc != errNotCPLL {
		t.Fatalf("rc = %#x, want errNotCPLL", rc)
	}
	if r.words[psramMspi0ClkAddr] != high || r.writeIndex(psramMspi0ClkAddr) >= 0 {
		t.Fatalf("refused switch touched the PSRAM bus clock: %#x writes=%v",
			r.words[psramMspi0ClkAddr], r.writes)
	}
}

// TestProgramCPUFreqMspiSyncTimeout pins the timeout path: the PSRAM bus
// clock stays at the safe low speed the sync chose for the target, since the
// CPU stayed at the old frequency, and the ROM update is not called.
func TestProgramCPUFreqMspiSyncTimeout(t *testing.T) {
	r := newFakePMRegs()
	loadCPLL(r)
	loadPsram200(r)
	r.updateStuck = true
	var updated []uint32
	if rc := programCPUFreq(r, Freq80MHz, func(v uint32) { updated = append(updated, v) }); rc != errBusUpdateTimeout {
		t.Fatalf("rc = %#x, want errBusUpdateTimeout", rc)
	}
	low := uint32(19)<<16 | uint32(9)<<8 | 19
	if r.words[psramMspi0ClkAddr] != low {
		t.Fatalf("timeout: PSRAM bus clock = %#x, want the low-speed %#x", r.words[psramMspi0ClkAddr], low)
	}
	if len(updated) != 0 {
		t.Fatalf("timed out switch called the ROM hook: %v", updated)
	}
}
