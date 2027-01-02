//go:build esp32c3

package pm

import "testing"

type fakeC3Regs struct {
	words  map[uintptr]uint32
	writes []uintptr
}

func newFakeC3Regs() *fakeC3Regs                { return &fakeC3Regs{words: map[uintptr]uint32{}} }
func (r *fakeC3Regs) read(a uintptr) uint32     { return r.words[a] }
func (r *fakeC3Regs) write(a uintptr, v uint32) { r.writes = append(r.writes, a); r.words[a] = v }

func TestC3DividerTable(t *testing.T) {
	for _, tc := range []struct {
		mhz  int
		want uint32
		apb  int
	}{
		{Freq80MHz, 0, 800}, {Freq160MHz, 1, 800},
	} {
		d, ok := dividerFor(tc.mhz)
		if !ok || d.cpuPeriodSel != tc.want || apbFreqTenths(tc.mhz) != tc.apb {
			t.Fatalf("C3 row %d = %+v apb=%d", tc.mhz, d, apbFreqTenths(tc.mhz))
		}
	}
	for _, mhz := range []int{0, 20, 40, 100, 240, 320} {
		if _, ok := dividerFor(mhz); ok || apbFreqTenths(mhz) != 0 {
			t.Fatalf("C3 accepted unsupported %d", mhz)
		}
	}
	if apbMaxFreq(Freq80MHz, Freq160MHz) != Freq80MHz || selectFreq(Config{MinFreqMHz: 80, MaxFreqMHz: 160}, false, true) != 80 {
		t.Fatal("C3 APB max selection")
	}
	if selectFreq(Config{MinFreqMHz: 80, MaxFreqMHz: 160}, true, false) != 160 {
		t.Fatal("C3 CPU max selection")
	}
}

func TestC3ProgramCPUFreq(t *testing.T) {
	for _, tc := range []struct {
		mhz int
		sel uint32
	}{{80, 0}, {160, 1}} {
		r := newFakeC3Regs()
		r.words[regC3CpuPerConf] = c3PllFreqSel480 | 0x30
		r.words[regC3SysClkConf] = 0x55<<24 | 0x3ff | 2<<c3SysClkSelSh
		var got uint32
		if rc := programCPUFreq(r, tc.mhz, func(m uint32) { got = m }); rc != 0 {
			t.Fatalf("programCPUFreq(%d) = %#x", tc.mhz, rc)
		}
		if r.words[regC3CpuPerConf]&c3CpuPeriodSelMsk != tc.sel || r.words[regC3CpuPerConf]&c3PllFreqSelMsk == 0 {
			t.Fatalf("CPU_PER_CONF = %#x", r.words[regC3CpuPerConf])
		}
		if r.words[regC3SysClkConf]&c3SysClkSelMsk != c3SysClkPLL<<c3SysClkSelSh || r.words[regC3SysClkConf]&c3PreDivCntMsk != 0 {
			t.Fatalf("SYSCLK_CONF = %#x", r.words[regC3SysClkConf])
		}
		if r.words[regC3SysClkConf]&(0x55<<24) != 0x55<<24 || got != uint32(tc.mhz) {
			t.Fatalf("reserved=%#x ticks=%d", r.words[regC3SysClkConf], got)
		}
	}
	r := newFakeC3Regs()
	if rc := programCPUFreq(r, 160, nil); rc != errPLLNot480 {
		t.Fatalf("missing 480 PLL accepted: %#x", rc)
	}
	if rc := programCPUFreq(r, 100, nil); rc != errInvalidFreq {
		t.Fatalf("bad freq accepted: %#x", rc)
	}
}
