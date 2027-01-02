//go:build esp32c3 || esp32s3

package twai

import (
	"bytes"
	"testing"
)

type classicFake struct {
	words map[uintptr]uint32
	cyc   uint32

	cmds          []uint32
	writes        []uintptr
	txResult      int // 0 ok, 1 fail, 2 timeout, 3 bus-off
	rxQueue       [][twaiBufWords]byte
	holdRM        bool
	forceRM       bool
	clearBSOnExit bool
	recoverAt     uint32
	readHook      func(addr uintptr, v uint32) uint32
}

func newClassicFake() *classicFake {
	f := &classicFake{
		words:         make(map[uintptr]uint32),
		clearBSOnExit: true,
	}
	f.words[twaiBase+twaiRegStatus] = twaiStatusTBS | twaiStatusTCS
	return f
}

func (f *classicFake) read(addr uintptr) uint32 {
	f.tickRecover()
	v := f.words[addr]
	if addr == twaiBase+twaiRegMode {
		if f.holdRM {
			v &^= twaiModeRM
		}
		if f.forceRM {
			v |= twaiModeRM
		}
	}
	if f.readHook != nil {
		v = f.readHook(addr, v)
	}
	return v
}

func (f *classicFake) tickRecover() {
	if f.recoverAt == 0 {
		return
	}
	if f.cyc >= f.recoverAt {
		f.recoverAt = 0
		f.words[twaiBase+twaiRegStatus] &^= twaiStatusBS
	}
}

func (f *classicFake) write(addr uintptr, v uint32) {
	f.writes = append(f.writes, addr)
	old := f.words[addr]
	f.words[addr] = v
	if addr == twaiBase+twaiRegMode && old&twaiModeRM != 0 && v&twaiModeRM == 0 {
		if f.clearBSOnExit {
			f.words[twaiBase+twaiRegStatus] &^= twaiStatusBS
		}
	}
	if addr == twaiBase+twaiRegCmd {
		f.cmds = append(f.cmds, v)
		f.words[addr] = 0
		f.execCmd(v)
	}
}

func (f *classicFake) set(addr uintptr, mask uint32) {
	f.write(addr, f.read(addr)|mask)
}

func (f *classicFake) clear(addr uintptr, mask uint32) {
	f.write(addr, f.read(addr)&^mask)
}

func (f *classicFake) cycles() uint32      { return f.cyc }
func (f *classicFake) cyclesPerUS() uint32 { return twaiCyclesPerUS }

func (f *classicFake) delayUS(us uint32) {
	f.cyc += us * twaiCyclesPerUS
	f.tickRecover()
}

func (f *classicFake) status() uint32 { return f.words[twaiBase+twaiRegStatus] }

func (f *classicFake) setStatus(mask uint32) { f.words[twaiBase+twaiRegStatus] |= mask }

func (f *classicFake) clearStatus(mask uint32) { f.words[twaiBase+twaiRegStatus] &^= mask }

func (f *classicFake) execCmd(v uint32) {
	st := f.words[twaiBase+twaiRegStatus]
	switch {
	case v&(twaiCmdTR|twaiCmdSRR) != 0:
		switch f.txResult {
		case 0:
			st = (st &^ (twaiStatusBS | twaiStatusTCS)) | twaiStatusTBS | twaiStatusTCS
		case 1:
			st = (st &^ (twaiStatusBS | twaiStatusTCS)) | twaiStatusTBS
		case 2:
			st = st &^ (twaiStatusBS | twaiStatusTBS | twaiStatusTCS)
		case 3:
			st = (st &^ twaiStatusTCS) | twaiStatusBS
		}
		f.words[twaiBase+twaiRegStatus] = st
	case v&twaiCmdAT != 0:
		f.words[twaiBase+twaiRegStatus] = st | twaiStatusTBS | twaiStatusTCS
	case v&twaiCmdRRB != 0:
		if st&twaiStatusMS != 0 {
			st &^= twaiStatusMS
		} else if len(f.rxQueue) > 0 {
			f.rxQueue = f.rxQueue[1:]
			if len(f.rxQueue) > 0 {
				f.loadRx(f.rxQueue[0])
			}
		}
		if len(f.rxQueue) > 0 {
			st |= twaiStatusRBS
		} else {
			st &^= twaiStatusRBS
		}
		f.words[twaiBase+twaiRegStatus] = st
	case v&twaiCmdCDO != 0:
		f.words[twaiBase+twaiRegStatus] = st &^ twaiStatusDOS
	}
}

func (f *classicFake) loadRx(raw [twaiBufWords]byte) {
	for i := 0; i < twaiBufWords; i++ {
		f.words[twaiBase+twaiRegBuf+uintptr(i)*4] = uint32(raw[i])
	}
}

func (f *classicFake) queueRaw(raw [twaiBufWords]byte) {
	f.rxQueue = append(f.rxQueue, raw)
	if len(f.rxQueue) == 1 {
		f.loadRx(raw)
	}
	f.setStatus(twaiStatusRBS)
}

func encodeClassicFrame(fr Frame) [twaiBufWords]byte {
	var b [twaiBufWords]byte
	dlc := len(fr.Data)
	info := byte(dlc & 0x0f)
	if fr.RTR {
		info |= 1 << 6
	}
	if fr.Extended {
		info |= 1 << 7
	}
	b[0] = info
	if fr.Extended {
		id := (fr.ID & 0x1fffffff) << 3
		b[1], b[2], b[3], b[4] = byte(id>>24), byte(id>>16), byte(id>>8), byte(id)
		copy(b[5:], fr.Data)
	} else {
		id := (fr.ID & 0x7ff) << 5
		b[1], b[2] = byte(id>>8), byte(id)
		copy(b[3:], fr.Data)
	}
	return b
}

func (f *classicFake) queueFrame(fr Frame) { f.queueRaw(encodeClassicFrame(fr)) }

func TestClassicHelpers(t *testing.T) {
	if classicBswap32(0x11223344) != 0x44332211 || classicBswap32(0) != 0 {
		t.Fatal("classicBswap32 mismatch")
	}
	f := newClassicFake()
	// Pin routing.
	if code := classicRoutePins(f, 4, 5, ModeNormal); code != 0 {
		t.Fatalf("route pins = %#x", code)
	}
	if got := f.words[twaiGpioBase+twaiGpioOutSel+4*4]; got != twaiOutSig&twaiOutMask {
		t.Fatalf("outSel = %#x", got)
	}
	if got := f.words[twaiGpioBase+twaiGpioInSel+uintptr(twaiInSig)*4]; got != (5&twaiInMask)|twaiInMatrix {
		t.Fatalf("inSel = %#x", got)
	}
	// RX -1 routes constant high.
	if code := classicRoutePins(f, 4, -1, ModeNormal); code != 0 {
		t.Fatalf("route rx -1 = %#x", code)
	}
	if got := f.words[twaiGpioBase+twaiGpioInSel+uintptr(twaiInSig)*4]; got != twaiConstHigh|twaiInMatrix {
		t.Fatalf("inSel const = %#x", got)
	}
	// TX -1 is allowed only in listen-only.
	if code := classicRoutePins(f, -1, 5, ModeNormal); code != errBadPin {
		t.Fatalf("tx -1 normal = %#x", code)
	}
	if code := classicRoutePins(f, -1, 5, ModeListenOnly); code != 0 {
		t.Fatalf("tx -1 listen-only = %#x", code)
	}
	if code := classicRoutePins(f, 5, -1, ModeListenOnly); code != 0 {
		t.Fatalf("listen-only rx -1 = %#x", code)
	}
	if code := classicRoutePins(f, int32(twaiPinCount), 5, ModeNormal); code != errBadPin {
		t.Fatalf("tx out of range = %#x", code)
	}
	if code := classicRoutePins(f, 4, int32(twaiPinCount), ModeNormal); code != errBadPin {
		t.Fatalf("rx out of range = %#x", code)
	}
	if twaiPinGapMask != 0 {
		for p := int32(0); p < int32(twaiPinCount); p++ {
			if twaiPinGapMask&(1<<uint(p)) != 0 {
				if code := classicRoutePins(f, p, 5, ModeNormal); code != errBadPin {
					t.Fatalf("gap tx pin %d = %#x", p, code)
				}
				if code := classicRoutePins(f, 4, p, ModeNormal); code != errBadPin {
					t.Fatalf("gap rx pin %d = %#x", p, code)
				}
				break
			}
		}
	}
	// Timing register encoding.
	classicWriteTiming(f, resolvedTiming{brp: 4, tseg1: 15, tseg2: 4, sjw: 2, tripleSample: true})
	if got := f.words[twaiBase+twaiRegBTR0]; got != 0x4001 {
		t.Fatalf("BTR0 = %#x", got)
	}
	if got := f.words[twaiBase+twaiRegBTR1]; got != 0xBE {
		t.Fatalf("BTR1 = %#x", got)
	}
	classicWriteTiming(f, resolvedTiming{brp: 2, tseg1: 1, tseg2: 1, sjw: 1})
	if got := f.words[twaiBase+twaiRegBTR0]; got != 0 {
		t.Fatalf("BTR0 min = %#x", got)
	}
	if got := f.words[twaiBase+twaiRegBTR1]; got != 0 {
		t.Fatalf("BTR1 min = %#x", got)
	}
}

func checkFilterRegs(t *testing.T, f *classicFake, code, amr uint32) {
	t.Helper()
	for i := uintptr(0); i < 4; i++ {
		wantACR := (code >> (8 * (3 - i))) & 0xff
		wantAMR := (amr >> (8 * (3 - i))) & 0xff
		if got := f.words[twaiBase+twaiRegACR+i*4] & 0xff; got != wantACR {
			t.Fatalf("ACR[%d] = %#x, want %#x", i, got, wantACR)
		}
		if got := f.words[twaiBase+twaiRegAMR+i*4] & 0xff; got != wantAMR {
			t.Fatalf("AMR[%d] = %#x, want %#x", i, got, wantAMR)
		}
	}
}

func TestClassicWriteFilter(t *testing.T) {
	f := newClassicFake()
	classicWriteFilter(f, Filter{})
	if f.words[twaiBase+twaiRegMode]&twaiModeAFM == 0 {
		t.Fatal("AFM not set")
	}
	checkFilterRegs(t, f, 0, 0xFFFFFFFF)

	classicWriteFilter(f, Filter{ID: 0x123, Mask: 0x7ff})
	checkFilterRegs(t, f, 0x123<<21, ^(uint32(0x7ff) << 21))

	classicWriteFilter(f, Filter{Extended: true, ID: 0x1234567, Mask: 0x1fffffff})
	checkFilterRegs(t, f, 0x1234567<<3, ^(uint32(0x1fffffff) << 3))
}

func TestClassicInit(t *testing.T) {
	if code := classicInit(newClassicFake(), &hwConfig{controller: 1, bitrate: 500000}); code != errBadController {
		t.Fatalf("bad controller = %#x", code)
	}
	if code := classicInit(newClassicFake(), &hwConfig{bitrate: 500000, timing: &Timing{BRP: 3, TSEG1: 15, TSEG2: 4, SJW: 2}}); code != errBadTiming {
		t.Fatalf("bad timing = %#x", code)
	}
	if code := classicInit(newClassicFake(), &hwConfig{bitrate: 0}); code != errBadBitrate {
		t.Fatalf("bad bitrate = %#x", code)
	}
	if code := classicInit(newClassicFake(), &hwConfig{bitrate: 500000, txPin: -1, rxPin: 5}); code != errBadPin {
		t.Fatalf("bad tx pin = %#x", code)
	}
	if code := classicInit(newClassicFake(), &hwConfig{bitrate: 500000, txPin: 4, rxPin: -1, mode: ModeSelfTest}); code != 0 {
		t.Fatalf("self-test with rx -1 = %#x", code)
	}

	f := newClassicFake()
	cfg := &hwConfig{bitrate: 500000, txPin: 4, rxPin: 5, mode: ModeNormal, filter: Filter{ID: 0x123, Mask: 0x7ff}}
	if code := classicInit(f, cfg); code != 0 {
		t.Fatalf("classicInit = %#x", code)
	}
	if f.words[twaiSystemBase+twaiSysClkEnOff]&twaiSysBit == 0 {
		t.Fatal("clock gate not enabled")
	}
	if f.words[twaiSystemBase+twaiSysRstOff]&twaiSysBit != 0 {
		t.Fatal("reset not released")
	}
	mode := f.words[twaiBase+twaiRegMode]
	if mode&twaiModeRM != 0 || mode&twaiModeAFM == 0 || mode&(twaiModeLOM|twaiModeSTM) != 0 {
		t.Fatalf("normal mode = %#x", mode)
	}
	btr0 := f.words[twaiBase+twaiRegBTR0]
	btr1 := f.words[twaiBase+twaiRegBTR1]
	brp := ((btr0 & 0x1fff) + 1) * 2
	t1 := (btr1 & 0xf) + 1
	t2 := ((btr1 >> 4) & 7) + 1
	if uint64(twaiClockHz)/(uint64(brp)*uint64(1+t1+t2)) != 500000 {
		t.Fatalf("BTR bitrate mismatch: brp=%d t1=%d t2=%d", brp, t1, t2)
	}
	if btr1&0x80 != 0 {
		t.Fatal("triple sample unexpectedly set")
	}
	if f.words[twaiBase+twaiRegEWL] != 96 || f.words[twaiBase+twaiRegTEC] != 0 || f.words[twaiBase+twaiRegREC] != 0 {
		t.Fatalf("EWL/TEC/REC = %#x/%#x/%#x", f.words[twaiBase+twaiRegEWL], f.words[twaiBase+twaiRegTEC], f.words[twaiBase+twaiRegREC])
	}
	if f.words[twaiBase+twaiRegIntEn] != 0 {
		t.Fatal("interrupts enabled")
	}
	checkFilterRegs(t, f, 0x123<<21, ^(uint32(0x7ff) << 21))

	// Listen-only mode sets LOM and freezes REC at 128.
	f = newClassicFake()
	if code := classicInit(f, &hwConfig{bitrate: 125000, txPin: -1, rxPin: -1, mode: ModeListenOnly}); code != 0 {
		t.Fatalf("listen-only init = %#x", code)
	}
	mode = f.words[twaiBase+twaiRegMode]
	if mode&twaiModeLOM == 0 || mode&twaiModeSTM != 0 || mode&twaiModeRM != 0 {
		t.Fatalf("listen-only mode = %#x", mode)
	}
	if f.words[twaiBase+twaiRegREC] != 128 {
		t.Fatalf("listen-only REC = %d", f.words[twaiBase+twaiRegREC])
	}
	if got := f.words[twaiGpioBase+twaiGpioInSel+uintptr(twaiInSig)*4]; got != twaiConstHigh|twaiInMatrix {
		t.Fatalf("listen-only rx const = %#x", got)
	}

	// Self-test mode sets STM and supports explicit triple sampling.
	f = newClassicFake()
	if code := classicInit(f, &hwConfig{bitrate: 1000000, txPin: 4, rxPin: 5, mode: ModeSelfTest,
		timing: &Timing{BRP: 4, TSEG1: 15, TSEG2: 4, SJW: 2, TripleSample: true}}); code != 0 {
		t.Fatalf("self-test init = %#x", code)
	}
	mode = f.words[twaiBase+twaiRegMode]
	if mode&twaiModeSTM == 0 || mode&twaiModeLOM != 0 {
		t.Fatalf("self-test mode = %#x", mode)
	}
	if f.words[twaiBase+twaiRegBTR1]&0x80 == 0 {
		t.Fatal("triple sample not set")
	}

	// Reset-entry and reset-exit failures.
	f = newClassicFake()
	f.holdRM = true
	if code := classicInit(f, &hwConfig{bitrate: 125000, txPin: 4, rxPin: 5}); code != errTxFailed {
		t.Fatalf("enter reset timeout = %#x", code)
	}
	f = newClassicFake()
	f.forceRM = true
	if code := classicInit(f, &hwConfig{bitrate: 125000, txPin: 4, rxPin: 5}); code != errTxFailed {
		t.Fatalf("exit reset timeout = %#x", code)
	}
}

func TestClassicSend(t *testing.T) {
	// Standard data frame.
	f := newClassicFake()
	fr := Frame{ID: 0x123, Data: []byte{1, 2, 3}}
	if code := classicSend(f, &fr, false, 1000); code != 0 {
		t.Fatalf("send std = %#x", code)
	}
	if len(f.cmds) != 1 || f.cmds[0] != twaiCmdTR {
		t.Fatalf("cmds = %#v", f.cmds)
	}
	buf := func(i int) byte { return byte(f.words[twaiBase+twaiRegBuf+uintptr(i)*4]) }
	if buf(0) != 3 || buf(1) != 0x24 || buf(2) != 0x60 || buf(3) != 1 || buf(4) != 2 || buf(5) != 3 || buf(6) != 0 {
		t.Fatalf("std buffer = % x", []byte{buf(0), buf(1), buf(2), buf(3), buf(4), buf(5), buf(6)})
	}

	// Self-test uses SRR and sets the self-reception flag.
	f = newClassicFake()
	fr = Frame{ID: 0x7ff, Data: []byte{0xAA}}
	if code := classicSend(f, &fr, true, 1000); code != 0 {
		t.Fatalf("send self = %#x", code)
	}
	if len(f.cmds) != 1 || f.cmds[0] != twaiCmdSRR {
		t.Fatalf("self cmds = %#v", f.cmds)
	}
	if buf(0) != 1|1<<4 {
		t.Fatalf("self info = %#x", buf(0))
	}

	// Extended frame.
	f = newClassicFake()
	fr = Frame{ID: 0x1ABCDE, Extended: true, Data: []byte{4, 5}}
	if code := classicSend(f, &fr, false, 1000); code != 0 {
		t.Fatalf("send ext = %#x", code)
	}
	id := uint32(0x1ABCDE) << 3
	want := []byte{2 | 0x80, byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id), 4, 5}
	got := make([]byte, len(want))
	for i := range got {
		got[i] = buf(i)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ext buffer = % x, want % x", got, want)
	}

	// RTR standard and extended frames carry no data.
	for _, ext := range []bool{false, true} {
		f = newClassicFake()
		fr = Frame{ID: 0x55, Extended: ext, RTR: true}
		if code := classicSend(f, &fr, false, 1000); code != 0 {
			t.Fatalf("send rtr ext=%v = %#x", ext, code)
		}
		wantInfo := byte(1 << 6)
		if ext {
			wantInfo |= 1 << 7
		}
		if buf(0) != wantInfo {
			t.Fatalf("rtr ext=%v info = %#x", ext, buf(0))
		}
	}

	// Sending an oversized payload directly (public API rejects >8) clamps DLC.
	f = newClassicFake()
	fr = Frame{ID: 1, Data: make([]byte, 12)}
	if code := classicSend(f, &fr, false, 1000); code != 0 {
		t.Fatalf("send oversized = %#x", code)
	}
	if buf(0) != 8 {
		t.Fatalf("oversized dlc info = %#x", buf(0))
	}

	// TX failed (TBS released, TCS clear).
	f = newClassicFake()
	f.txResult = 1
	if code := classicSend(f, &fr, false, 1000); code != errTxFailed {
		t.Fatalf("send failed = %#x", code)
	}

	// TX timeout writes the abort command.
	f = newClassicFake()
	f.txResult = 2
	if code := classicSend(f, &fr, false, 1); code != errTimeout {
		t.Fatalf("send timeout = %#x", code)
	}
	foundAT := false
	for _, c := range f.cmds {
		if c&twaiCmdAT != 0 {
			foundAT = true
		}
	}
	if !foundAT {
		t.Fatalf("no abort command in %#v", f.cmds)
	}

	// Bus-off during transmission.
	f = newClassicFake()
	f.txResult = 3
	if code := classicSend(f, &fr, false, 10); code != errBusOff {
		t.Fatalf("send bus-off = %#x", code)
	}
	// Bus-off detected before touching the buffer.
	f = newClassicFake()
	f.setStatus(twaiStatusBS)
	if code := classicSend(f, &fr, false, 10); code != errBusOff {
		t.Fatalf("send initial bus-off = %#x", code)
	}

	// Initial wait for TBS times out without issuing a command.
	f = newClassicFake()
	f.clearStatus(twaiStatusTBS)
	if code := classicSend(f, &fr, false, 1); code != errTimeout {
		t.Fatalf("send busy timeout = %#x", code)
	}
	if len(f.cmds) != 0 {
		t.Fatalf("unexpected commands %#v", f.cmds)
	}

	// TBS becomes free after a couple of polls.
	f = newClassicFake()
	f.clearStatus(twaiStatusTBS)
	polls := 0
	f.readHook = func(addr uintptr, v uint32) uint32 {
		if addr == twaiBase+twaiRegStatus {
			polls++
			if polls >= 3 && v&twaiStatusTCS != 0 {
				return v | twaiStatusTBS
			}
		}
		return v
	}
	if code := classicSend(f, &fr, false, 1000); code != 0 {
		t.Fatalf("send after wait = %#x", code)
	}
}

func TestClassicRecv(t *testing.T) {
	f := newClassicFake()
	f.clearStatus(twaiStatusRBS)
	var fr Frame
	if code := classicRecv(f, &fr, 0, Filter{}); code != errNoMessage {
		t.Fatalf("empty recv = %#x", code)
	}

	// Standard frame receive with accept-all filter.
	f = newClassicFake()
	sent := Frame{ID: 0x321, Data: []byte{7, 8, 9}}
	f.queueFrame(sent)
	if code := classicRecv(f, &fr, 0, Filter{}); code != 0 {
		t.Fatalf("recv std = %#x", code)
	}
	if fr.ID != 0x321 || fr.Extended || fr.RTR || !bytes.Equal(fr.Data, sent.Data) {
		t.Fatalf("recv std frame = %+v", fr)
	}
	if f.status()&twaiStatusRBS != 0 {
		t.Fatal("RBS not cleared by release")
	}
	if len(f.cmds) == 0 || f.cmds[len(f.cmds)-1] != twaiCmdRRB {
		t.Fatalf("no RRB command: %#v", f.cmds)
	}

	// Extended frame + extended filter.
	f = newClassicFake()
	sent = Frame{ID: 0x1ABCDE, Extended: true, Data: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
	f.queueFrame(sent)
	if code := classicRecv(f, &fr, 0, Filter{Extended: true, ID: 0x1ABCDE, Mask: 0x1fffffff}); code != 0 {
		t.Fatalf("recv ext = %#x", code)
	}
	if fr.ID != sent.ID || !fr.Extended || !bytes.Equal(fr.Data, sent.Data) {
		t.Fatalf("recv ext frame = %+v", fr)
	}

	// RTR frame.
	f = newClassicFake()
	f.queueFrame(Frame{ID: 0x12, RTR: true})
	if code := classicRecv(f, &fr, 0, Filter{}); code != 0 || !fr.RTR || fr.ID != 0x12 || fr.Data != nil {
		t.Fatalf("recv rtr = %+v, %#x", fr, code)
	}

	// DLC larger than 8 is clamped.
	f = newClassicFake()
	raw := encodeClassicFrame(Frame{ID: 0x7, Data: []byte{1, 2, 3, 4, 5, 6, 7, 8}})
	raw[0] = (raw[0] &^ 0x0f) | 0x0f
	f.queueRaw(raw)
	if code := classicRecv(f, &fr, 0, Filter{}); code != 0 || len(fr.Data) != 8 {
		t.Fatalf("recv oversized dlc = %+v, %#x", fr, code)
	}

	// Filter mismatch consumes the frame and returns no message non-blocking.
	f = newClassicFake()
	f.queueFrame(Frame{ID: 0x123, Data: []byte{1}})
	if code := classicRecv(f, &fr, 0, Filter{ID: 0x456, Mask: 0x7ff}); code != errNoMessage {
		t.Fatalf("recv filtered = %#x", code)
	}
	if f.status()&twaiStatusRBS != 0 {
		t.Fatal("filtered frame not released")
	}

	// Filter mismatch followed by an accepted frame within the timeout.
	f = newClassicFake()
	f.queueFrame(Frame{ID: 0x123, Data: []byte{1}})
	f.queueFrame(Frame{ID: 0x456, Data: []byte{2}})
	if code := classicRecv(f, &fr, 100, Filter{ID: 0x456, Mask: 0x7ff}); code != 0 || fr.ID != 0x456 {
		t.Fatalf("recv second = %+v, %#x", fr, code)
	}

	// Timeout waiting for a frame.
	f = newClassicFake()
	f.clearStatus(twaiStatusRBS)
	if code := classicRecv(f, &fr, 2, Filter{}); code != errTimeout {
		t.Fatalf("recv timeout = %#x", code)
	}

	// Data overrun is cleared with CDO and the frame is still read.
	f = newClassicFake()
	f.queueFrame(Frame{ID: 0x10, Data: []byte{1}})
	f.setStatus(twaiStatusDOS)
	if code := classicRecv(f, &fr, 0, Filter{}); code != 0 || fr.ID != 0x10 {
		t.Fatalf("recv overrun = %+v, %#x", fr, code)
	}
	if f.status()&twaiStatusDOS != 0 {
		t.Fatal("DOS not cleared")
	}
	foundCDO := false
	for _, c := range f.cmds {
		if c == twaiCmdCDO {
			foundCDO = true
		}
	}
	if !foundCDO {
		t.Fatalf("no CDO command: %#v", f.cmds)
	}

	// Missed-frame status releases the buffer; non-blocking returns no message.
	f = newClassicFake()
	f.setStatus(twaiStatusMS | twaiStatusRBS)
	if code := classicRecv(f, &fr, 0, Filter{}); code != errNoMessage {
		t.Fatalf("recv missed = %#x", code)
	}
	if f.status()&twaiStatusMS != 0 {
		t.Fatal("MS not cleared")
	}

	// Missed frame followed by a queued frame within timeout.
	f = newClassicFake()
	f.setStatus(twaiStatusMS)
	f.queueFrame(Frame{ID: 0x77, Data: []byte{9}})
	if code := classicRecv(f, &fr, 100, Filter{}); code != 0 || fr.ID != 0x77 {
		t.Fatalf("recv after missed = %+v, %#x", fr, code)
	}

	// Bus-off during receive.
	f = newClassicFake()
	f.setStatus(twaiStatusBS)
	if code := classicRecv(f, &fr, 0, Filter{}); code != errBusOff {
		t.Fatalf("recv bus-off = %#x", code)
	}
}

func TestClassicStatusAndFilter(t *testing.T) {
	f := newClassicFake()
	var st Status
	// Active, no warning.
	f.words[twaiBase+twaiRegTEC] = 95
	f.words[twaiBase+twaiRegREC] = 50
	if code := classicStatus(f, &st); code != 0 {
		t.Fatalf("status = %#x", code)
	}
	if st.State != StateErrorActive || st.ErrorPassive || st.ErrorWarning || st.BusOff || st.TEC != 95 || st.REC != 50 {
		t.Fatalf("active status = %+v", st)
	}
	// Warning.
	f.words[twaiBase+twaiRegTEC] = 96
	classicStatus(f, &st)
	if !st.ErrorWarning || st.State != StateErrorActive {
		t.Fatalf("warning status = %+v", st)
	}
	// Passive via TEC.
	f.words[twaiBase+twaiRegTEC] = 128
	classicStatus(f, &st)
	if !st.ErrorPassive || st.State != StateErrorPassive || !st.ErrorWarning {
		t.Fatalf("passive TEC status = %+v", st)
	}
	// Passive via REC.
	f.words[twaiBase+twaiRegTEC] = 0
	f.words[twaiBase+twaiRegREC] = 128
	classicStatus(f, &st)
	if !st.ErrorPassive || st.State != StateErrorPassive {
		t.Fatalf("passive REC status = %+v", st)
	}
	// Bus-off dominates; overrun/missed/rx count bits.
	f.words[twaiBase+twaiRegTEC] = 255
	f.words[twaiBase+twaiRegREC] = 0x1ff // masked to 0xff
	f.setStatus(twaiStatusBS | twaiStatusDOS | twaiStatusMS)
	f.words[twaiBase+twaiRegRMC] = 0x85 // masked to 5
	classicStatus(f, &st)
	if st.State != StateBusOff || !st.BusOff || st.ErrorPassive || !st.RXOverrun || !st.RXMissed || st.RXCount != 5 || st.TEC != 255 || st.REC != 255 {
		t.Fatalf("bus-off status = %+v", st)
	}

	// SetFilter success.
	f = newClassicFake()
	if code := classicSetFilter(f, Filter{ID: 0x321, Mask: 0x7ff}); code != 0 {
		t.Fatalf("set filter = %#x", code)
	}
	if f.words[twaiBase+twaiRegMode]&twaiModeRM != 0 || f.words[twaiBase+twaiRegMode]&twaiModeAFM == 0 {
		t.Fatalf("mode after set filter = %#x", f.words[twaiBase+twaiRegMode])
	}
	checkFilterRegs(t, f, 0x321<<21, ^(uint32(0x7ff) << 21))
	// SetFilter failures.
	f = newClassicFake()
	f.holdRM = true
	if code := classicSetFilter(f, Filter{}); code != errTxFailed {
		t.Fatalf("set filter enter reset = %#x", code)
	}
	f = newClassicFake()
	f.forceRM = true
	if code := classicSetFilter(f, Filter{}); code != errTxFailed {
		t.Fatalf("set filter exit reset = %#x", code)
	}
}

func TestClassicRecoverAndClose(t *testing.T) {
	f := newClassicFake()
	if code := classicRecover(f, 10); code != errNotBusOff {
		t.Fatalf("recover not bus-off = %#x", code)
	}

	f = newClassicFake()
	f.setStatus(twaiStatusBS)
	f.words[twaiBase+twaiRegTEC] = 0x80
	f.words[twaiBase+twaiRegREC] = 0x80
	if code := classicRecover(f, 100); code != 0 {
		t.Fatalf("recover = %#x", code)
	}
	if f.status()&twaiStatusBS != 0 {
		t.Fatal("BS still set after recover")
	}
	if f.words[twaiBase+twaiRegTEC] != 0 || f.words[twaiBase+twaiRegREC] != 0 {
		t.Fatal("error counters not reset")
	}
	if f.words[twaiBase+twaiRegMode]&twaiModeRM != 0 {
		t.Fatal("recovery left controller in reset")
	}

	// Recovery times out when BS never clears.
	f = newClassicFake()
	f.setStatus(twaiStatusBS)
	f.clearBSOnExit = false
	if code := classicRecover(f, 2); code != errTimeout {
		t.Fatalf("recover timeout = %#x", code)
	}

	// Recovery clears after a bounded delay.
	f = newClassicFake()
	f.setStatus(twaiStatusBS)
	f.clearBSOnExit = false
	f.recoverAt = 0
	f.readHook = func(addr uintptr, v uint32) uint32 {
		if addr == twaiBase+twaiRegStatus && f.cyc >= 2*twaiCyclesPerUS {
			return v &^ twaiStatusBS
		}
		return v
	}
	if code := classicRecover(f, 100); code != 0 {
		t.Fatalf("recover delayed = %#x", code)
	}

	// Reset failures during recovery.
	f = newClassicFake()
	f.setStatus(twaiStatusBS)
	f.holdRM = true
	if code := classicRecover(f, 100); code != errTxFailed {
		t.Fatalf("recover enter reset = %#x", code)
	}
	f = newClassicFake()
	f.setStatus(twaiStatusBS)
	f.forceRM = true
	if code := classicRecover(f, 100); code != errTxFailed {
		t.Fatalf("recover exit reset = %#x", code)
	}

	// Close enters reset, disables interrupts, clears timing and gates the clock.
	f = newClassicFake()
	f.words[twaiSystemBase+twaiSysClkEnOff] = twaiSysBit
	f.words[twaiBase+twaiRegBTR0] = 0x4001
	f.words[twaiBase+twaiRegIntEn] = 0xFF
	if code := classicClose(f); code != 0 {
		t.Fatalf("close = %#x", code)
	}
	if f.words[twaiBase+twaiRegMode]&twaiModeRM == 0 {
		t.Fatal("close did not enter reset")
	}
	if f.words[twaiBase+twaiRegIntEn] != 0 {
		t.Fatal("close did not disable interrupts")
	}
	if f.words[twaiBase+twaiRegBTR0] != 0 {
		t.Fatal("close did not clear BTR0")
	}
	if f.words[twaiSystemBase+twaiSysClkEnOff]&twaiSysBit != 0 {
		t.Fatal("close did not gate TWAI clock")
	}
}

func TestPollBudget(t *testing.T) {
	f := newClassicFake()
	// Non-blocking budget allows exactly minIter polls.
	p := newPollBudget(f, 0, 2, twaiCyclesPerUS)
	if !p.more() || !p.more() || p.more() {
		t.Fatal("non-blocking poll budget iteration count wrong")
	}
	// Time-based budget expires as the fake clock advances.
	p = newPollBudget(f, 2, 100, twaiCyclesPerUS)
	if !p.more() {
		t.Fatal("budget expired immediately")
	}
	f.delayUS(2)
	if p.more() {
		t.Fatal("budget did not expire after delay")
	}
}
