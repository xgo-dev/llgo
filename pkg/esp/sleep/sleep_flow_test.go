//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package sleep

import (
	"strings"
	"testing"
)

// fakeChip implements sleepChip over fakeRegs. It records every hardware
// call in order so tests can pin the sequence, and drives the PMU answer
// from reject/wake.
type fakeChip struct {
	regs   *fakeRegs
	tree   clockTree
	log    []string
	reject bool
	wake   bool

	lastReqDeep     bool
	lastWakeMask    uint32
	lastTicks       uint64
	lastGPIOMask    uint32
	lastGPIOLevel   uint32
	lastDeep        bool
	lastLP          bool
	lastSleepKind   bool
	lastTouchChan   uint32
	lastTouchThresh uint32
	lastUARTNum     int
	lastUARTThresh  uint32
	lastSlowHz      uint32
	lastFastHz      uint32
}

func newFakeChip() *fakeChip {
	r := newFakeRegs(regUpdate)
	load320MHz(r)
	return &fakeChip{regs: r, tree: testClockTree(regUpdate)}
}

func (c *fakeChip) record(name string) { c.log = append(c.log, name) }

func (c *fakeChip) read(addr uintptr) uint32     { return c.regs.read(addr) }
func (c *fakeChip) write(addr uintptr, v uint32) { c.regs.write(addr, v) }

func (c *fakeChip) selectFastClockRC() { c.record("selectFastClockRC") }
func (c *fakeChip) slowClockHz() uint32 {
	c.lastSlowHz = 136000
	return c.lastSlowHz
}
func (c *fakeChip) fastClockHz() uint32 {
	c.lastFastHz = 17500000
	return c.lastFastHz
}

func (c *fakeChip) parkCpuClock() (uint32, [4]uint32) {
	c.record("parkCpuClock")
	return c.tree.saveAndPark(c)
}

func (c *fakeChip) restoreCpuClock(sel uint32, div [4]uint32) {
	c.record("restoreCpuClock")
	c.tree.restore(c, sel, div)
}

func (c *fakeChip) releaseDomainForces() { c.record("releaseDomainForces") }
func (c *fakeChip) assertActiveState()   { c.record("assertActiveState") }

func (c *fakeChip) armTimer(ticks uint64) {
	c.record("armTimer")
	c.lastTicks = ticks
}
func (c *fakeChip) disarmTimer() { c.record("disarmTimer") }

func (c *fakeChip) armEXT1(mask, level uint32, deep bool) {
	c.record("armEXT1")
	c.lastGPIOMask, c.lastGPIOLevel, c.lastDeep = mask, level, deep
}
func (c *fakeChip) disarmEXT1(mask uint32) {
	c.record("disarmEXT1")
	c.lastGPIOMask = mask
}

func (c *fakeChip) armTouch(ch, thresh uint32) {
	c.record("armTouch")
	c.lastTouchChan, c.lastTouchThresh = ch, thresh
}
func (c *fakeChip) armUART(num int, threshold uint32) {
	c.record("armUART")
	c.lastUARTNum, c.lastUARTThresh = num, threshold
}

func (c *fakeChip) programSleepState(deep, lpCore bool) {
	c.record("programSleepState")
	c.lastDeep, c.lastLP = deep, lpCore
}
func (c *fakeChip) programSleepParams(deep bool, hz, fastHz uint32) {
	c.record("programSleepParams")
	c.lastSlowHz, c.lastFastHz = hz, fastHz
}

func (c *fakeChip) setSleepKind(deep bool) {
	c.record("setSleepKind")
	c.lastSleepKind = deep
}
func (c *fakeChip) requestSleep(deep bool, wakeMask uint32) {
	c.record("requestSleep")
	c.lastReqDeep, c.lastWakeMask = deep, wakeMask
}
func (c *fakeChip) pmuRejected() bool { return c.reject }
func (c *fakeChip) pmuWoke() bool     { return c.wake }

func (c *fakeChip) ackReject() {
	c.record("ackReject")
	c.reject = false
}
func (c *fakeChip) ackWake() {
	c.record("ackWake")
	c.wake = false
}

func (c *fakeChip) has(name string) bool {
	for _, l := range c.log {
		if l == name {
			return true
		}
	}
	return false
}

func (c *fakeChip) indexOf(name string) int {
	for i, l := range c.log {
		if l == name {
			return i
		}
	}
	return -1
}

func lightReq() sleepReq {
	return sleepReq{
		deep:       false,
		wakeMask:   uint32(CauseTimer | CauseGPIO),
		timerTicks: 5000,
		gpioMask:   1 << 2,
		gpioLevel:  1 << 2,
	}
}

func TestEnterSleepLightWake(t *testing.T) {
	c := newFakeChip()
	c.wake = true
	code := enterSleep(c, lightReq())
	if code != 0 {
		t.Fatalf("enterSleep(light wake) = %#x, want 0", code)
	}
	// Order: the clock tree is parked before the request and restored after
	// the PMU answered; the wake hardware is armed before the request.
	pi, ri, rq := c.indexOf("parkCpuClock"), c.indexOf("restoreCpuClock"), c.indexOf("requestSleep")
	if pi < 0 || rq < 0 || ri < 0 || !(pi < rq && rq < ri) {
		t.Fatalf("light wake order log=%v, want park < request < restore", c.log)
	}
	if !c.has("armTimer") || c.lastTicks != 5000 {
		t.Fatalf("armTimer ticks=%d (log=%v)", c.lastTicks, c.log)
	}
	if !c.has("armEXT1") || c.lastGPIOMask != 1<<2 || c.lastGPIOLevel != 1<<2 {
		t.Fatalf("armEXT1 mask=%#x level=%#x", c.lastGPIOMask, c.lastGPIOLevel)
	}
	if c.lastWakeMask != uint32(CauseTimer|CauseGPIO) || c.lastSleepKind {
		t.Fatalf("request wakeMask=%#x sleepKind=%v", c.lastWakeMask, c.lastSleepKind)
	}
	// The clock tree must be back on the saved 320 MHz configuration.
	if c.regs.words[regSel] != 1 || c.regs.words[regMemDiv] != 1 ||
		c.regs.words[regSysDiv] != 2 || c.regs.words[regAPBDiv] != 1 {
		t.Fatalf("clock tree not restored: sel=%d divs=%d/%d/%d/%d",
			c.regs.words[regSel], c.regs.words[regCPUDiv], c.regs.words[regMemDiv],
			c.regs.words[regSysDiv], c.regs.words[regAPBDiv])
	}
	if !c.has("disarmTimer") || !c.has("disarmEXT1") {
		t.Fatalf("light wake did not clean up the wake hardware: %v", c.log)
	}
}

// TestEnterSleepRejectRestoresClock pins the reject path: a rejected light
// sleep must still restore the parked clock tree and disarm the wake
// hardware, exactly like a completed sleep.
func TestEnterSleepRejectRestoresClock(t *testing.T) {
	c := newFakeChip()
	c.reject = true
	code := enterSleep(c, lightReq())
	if code != errSleepRejected {
		t.Fatalf("enterSleep(light reject) = %#x, want errSleepRejected", code)
	}
	if !c.has("restoreCpuClock") || !c.has("disarmTimer") || !c.has("disarmEXT1") {
		t.Fatalf("reject path skipped cleanup: %v", c.log)
	}
	if c.regs.words[regSel] != 1 || c.regs.words[regMemDiv] != 1 ||
		c.regs.words[regSysDiv] != 2 || c.regs.words[regAPBDiv] != 1 {
		t.Fatalf("reject left the clock tree parked: sel=%d divs=%d/%d/%d/%d",
			c.regs.words[regSel], c.regs.words[regCPUDiv], c.regs.words[regMemDiv],
			c.regs.words[regSysDiv], c.regs.words[regAPBDiv])
	}
	if !c.has("ackReject") || c.has("ackWake") {
		t.Fatalf("reject ack wrong: %v", c.log)
	}
}

func TestEnterSleepKeepWakeKeepsPads(t *testing.T) {
	c := newFakeChip()
	c.reject = true
	req := lightReq()
	req.keepWake = true
	if code := enterSleep(c, req); code != errSleepRejected {
		t.Fatalf("enterSleep = %#x, want errSleepRejected", code)
	}
	if c.has("disarmEXT1") {
		t.Fatalf("idle sleep disarmed the caller's pads: %v", c.log)
	}
	if !c.has("restoreCpuClock") {
		t.Fatalf("idle reject skipped the clock restore: %v", c.log)
	}
	if !c.has("disarmTimer") {
		t.Fatalf("idle reject skipped the timer disarm: %v", c.log)
	}
}

func TestEnterSleepDeep(t *testing.T) {
	// A deep-sleep request that returns through a wake is a hardware refusal.
	c := newFakeChip()
	c.wake = true
	req := lightReq()
	req.deep = true
	if code := enterSleep(c, req); code != errSleepRejected {
		t.Fatalf("enterSleep(deep return) = %#x, want errSleepRejected", code)
	}
	if c.has("parkCpuClock") || c.has("restoreCpuClock") {
		t.Fatalf("deep sleep touched the CPU clock tree: %v", c.log)
	}
	if !c.lastSleepKind {
		t.Fatal("deep sleep did not set the sleep kind marker")
	}

	// A comment-only wake return (never happens on hardware) is a refusal too.
	c = newFakeChip()
	c.wake = true
	if code := enterSleep(c, req); code != errSleepRejected {
		t.Fatalf("enterSleep(deep wake) = %#x, want errSleepRejected", code)
	}
}

func TestEnterSleepDeepRefusesLightOnly(t *testing.T) {
	c := newFakeChip()
	req := lightReq()
	req.deep = true
	req.wakeMask |= uint32(CauseUART0)
	if code := enterSleep(c, req); code != errUnsupported {
		t.Fatalf("enterSleep(deep+uart) = %#x, want errUnsupported", code)
	}
	if len(c.log) != 0 {
		t.Fatalf("refused deep request touched hardware: %v", c.log)
	}
}

func TestEnterSleepArmsOptionalSources(t *testing.T) {
	c := newFakeChip()
	c.wake = true
	req := sleepReq{
		wakeMask:    uint32(CauseTimer | CauseGPIO | CauseTouch | CauseUART1 | CauseUART3 | CauseLPCore),
		timerTicks:  123,
		gpioMask:    1 << 5,
		gpioLevel:   1 << 5,
		touchChan:   4,
		touchThresh: 1500,
		uartMask:    1<<1 | 1<<3,
	}
	req.uartThresh[1] = 9
	req.uartThresh[3] = 11
	if code := enterSleep(c, req); code != 0 {
		t.Fatalf("enterSleep = %#x, want 0", code)
	}
	if !c.has("armTouch") || c.lastTouchChan != 4 || c.lastTouchThresh != 1500 {
		t.Fatalf("touch cfg chan=%d thresh=%d", c.lastTouchChan, c.lastTouchThresh)
	}
	if !c.has("armUART") || c.lastUARTNum != 3 || c.lastUARTThresh != 11 {
		t.Fatalf("uart cfg num=%d thresh=%d", c.lastUARTNum, c.lastUARTThresh)
	}
	if !c.lastLP {
		t.Fatal("lpCore wake did not request the LP-core shape")
	}
}

func TestEnterSleepNoTimerDisarmsAtStart(t *testing.T) {
	c := newFakeChip()
	c.wake = true
	req := sleepReq{wakeMask: uint32(CauseGPIO), gpioMask: 1}
	if code := enterSleep(c, req); code != 0 {
		t.Fatalf("enterSleep = %#x", code)
	}
	if c.indexOf("disarmTimer") < 0 || c.indexOf("disarmTimer") > c.indexOf("armEXT1") {
		t.Fatalf("timer not disarmed before programming the wake sources: %v", c.log)
	}
	if c.has("armTimer") {
		t.Fatal("unarmed timer was armed")
	}
	if n := strings.Count(strings.Join(c.log, ","), "disarmTimer"); n != 2 {
		t.Fatalf("disarmTimer count = %d, want 2 (start + exit): %v", n, c.log)
	}
}
