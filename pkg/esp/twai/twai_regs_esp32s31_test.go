//go:build esp32s31

package twai

import (
	"bytes"
	"testing"
)

type s31Fake struct {
	words map[uintptr]uint32
	cyc   uint32

	cmds       []uint32
	txcmds     []uint32
	modeWrites []uint32

	txResult      int // 0 ok, 1 fail, 2 timeout, 3 busoff-fail, 4 busoff-while-busy
	ignoreTXCE    bool
	holdCmd       bool
	holdRST       bool
	recoverClears bool

	rxQueue  [][]uint32
	rxWords  []uint32
	rxPos    int
	readHook func(addr uintptr, v uint32) uint32
}

func newS31Fake() *s31Fake {
	f := &s31Fake{
		words:         make(map[uintptr]uint32),
		recoverClears: true,
	}
	f.words[twaiS31Base0+twaiS31RegEwl] = 1 << 16 // error active
	f.words[twaiS31Base0+twaiS31RegTxStatus] = twaiS31TxStateEmpty
	f.words[twaiS31Base1+twaiS31RegEwl] = 1 << 16
	f.words[twaiS31Base1+twaiS31RegTxStatus] = twaiS31TxStateEmpty
	return f
}

func (f *s31Fake) base(ctrl int) uintptr { return twaiS31Base(ctrl) }

func (f *s31Fake) read(addr uintptr) uint32 {
	v := f.words[addr]
	if f.holdRST && (addr == twaiS31Base0+twaiS31RegMode || addr == twaiS31Base1+twaiS31RegMode) {
		v |= twaiS31ModeRST
	}
	if f.readHook != nil {
		v = f.readHook(addr, v)
	}
	if addr == twaiS31Base0+twaiS31RegRxData {
		v = f.readRxData(0)
	} else if addr == twaiS31Base1+twaiS31RegRxData {
		v = f.readRxData(1)
	}
	return v
}

func (f *s31Fake) readRxData(ctrl int) uint32 {
	if len(f.rxWords) == 0 {
		return 0
	}
	if f.rxPos >= len(f.rxWords) {
		f.rxPos = len(f.rxWords) - 1
	}
	v := f.rxWords[f.rxPos]
	f.rxPos++
	if f.rxPos >= len(f.rxWords) {
		// Frame fully consumed: advance the queue.
		f.rxQueue = f.rxQueue[1:]
		f.rxPos = 0
		f.rxWords = nil
		if len(f.rxQueue) > 0 {
			f.rxWords = f.rxQueue[0]
		}
		base := f.base(ctrl)
		if len(f.rxQueue) > 0 {
			f.words[base+twaiS31RegStatus] |= twaiS31StatusRXNE
		} else {
			f.words[base+twaiS31RegStatus] &^= twaiS31StatusRXNE
		}
		f.updateRxCount(ctrl)
	}
	return v
}

func (f *s31Fake) updateRxCount(ctrl int) {
	base := f.base(ctrl)
	rs := f.words[base+twaiS31RegRxStatus]
	rs &^= 0x7ff << 4
	rs |= uint32(len(f.rxQueue)) << 4
	f.words[base+twaiS31RegRxStatus] = rs
}

func (f *s31Fake) write(addr uintptr, v uint32) {
	old := f.words[addr]
	f.words[addr] = v
	for _, base := range []uintptr{twaiS31Base0, twaiS31Base1} {
		switch addr {
		case base + twaiS31RegMode:
			f.modeWrites = append(f.modeWrites, v)
			if v&twaiS31ModeRST != 0 {
				// Soft reset: RST is self-clearing and resets the block.
				f.words[base+twaiS31RegMode] = 0
				f.words[base+twaiS31RegStatus] = 0
				f.words[base+twaiS31RegTxStatus] = twaiS31TxStateEmpty
				f.words[base+twaiS31RegEwl] = 1 << 16
				f.words[base+twaiS31RegRecTec] = 0
				f.words[base+twaiS31RegRxStatus] = 0
				f.words[base+twaiS31RegTxCmd] = 0
				f.words[base+twaiS31RegCommand] = 0
				f.rxQueue = nil
				f.rxWords = nil
				f.rxPos = 0
			}
		case base + twaiS31RegCommand:
			f.cmds = append(f.cmds, v)
			if !f.holdCmd {
				f.words[addr] = 0
			}
			if v&twaiS31CmdCDO != 0 {
				f.words[base+twaiS31RegStatus] &^= twaiS31StatusDOR
			}
			if v&twaiS31CmdERCRST != 0 && f.recoverClears {
				f.words[base+twaiS31RegEwl] &^= 1 << 18
			}
		case base + twaiS31RegTxCmd:
			f.txcmds = append(f.txcmds, v)
			f.words[addr] = 0 // write-only, self-clearing
			if v&twaiS31TxB0 != 0 {
				state := f.words[base+twaiS31RegTxStatus] & 0x0f
				switch {
				case v&twaiS31TxCE != 0:
					if !f.ignoreTXCE {
						state = twaiS31TxStateEmpty
					}
				case v&twaiS31TxCA != 0:
					state = twaiS31TxStateAbort
				case v&twaiS31TxCR != 0:
					switch f.txResult {
					case 0:
						state = twaiS31TxStateOK
					case 1:
						state = twaiS31TxStateFailed
					case 2:
						state = 1 // stays busy
					case 3:
						state = twaiS31TxStateFailed
						f.words[base+twaiS31RegEwl] |= 1 << 18
					case 4:
						state = 1
						f.words[base+twaiS31RegEwl] |= 1 << 18
					}
				}
				f.words[base+twaiS31RegTxStatus] = (f.words[base+twaiS31RegTxStatus] &^ 0x0f) | state
			}
		}
	}
	_ = old
}

func (f *s31Fake) set(addr uintptr, mask uint32) { f.write(addr, f.read(addr)|mask) }
func (f *s31Fake) clear(addr uintptr, mask uint32) {
	f.write(addr, f.read(addr)&^mask)
}
func (f *s31Fake) cycles() uint32      { return f.cyc }
func (f *s31Fake) cyclesPerUS() uint32 { return twaiCyclesPerUS }
func (f *s31Fake) delayUS(us uint32) {
	f.cyc += us * twaiCyclesPerUS
}

func (f *s31Fake) addRx(ctrl int, words []uint32) {
	base := f.base(ctrl)
	f.rxQueue = append(f.rxQueue, words)
	if len(f.rxQueue) == 1 {
		f.rxWords = words
		f.rxPos = 0
	}
	f.words[base+twaiS31RegStatus] |= twaiS31StatusRXNE
	f.updateRxCount(ctrl)
}

func encodeS31Frame(fr Frame) []uint32 {
	dlc := len(fr.Data)
	if dlc > 8 {
		dlc = 8
	}
	w0 := uint32(dlc & 0x0f)
	if fr.RTR {
		w0 |= 1 << 5
	}
	if fr.Extended {
		w0 |= 1 << 6
	}
	dataWords := (dlc + 3) / 4
	w0 |= uint32(3+dataWords) << 11 // rwcnt
	words := make([]uint32, 4+dataWords)
	words[0] = w0
	if fr.Extended {
		words[1] = fr.ID & 0x1fffffff
	} else {
		words[1] = (fr.ID & 0x7ff) << 18
	}
	for i := 0; i < dlc; i++ {
		words[4+i/4] |= uint32(fr.Data[i]) << uint(8*(i%4))
	}
	return words
}

func TestS31HelpersAndPins(t *testing.T) {
	if twaiS31Base(0) != 0x20394000 || twaiS31Base(1) != 0x20395000 {
		t.Fatal("TWAIFD base mismatch")
	}
	if twaiS31ClkrstOff(0) != 0x10c || twaiS31ClkrstOff(1) != 0x110 {
		t.Fatal("clock control offset mismatch")
	}
	if twaiS31MemLpOff(0) != 0x228 || twaiS31MemLpOff(1) != 0x2a4 {
		t.Fatal("memory low-power offset mismatch")
	}
	if rx, tx := twaiS31Pins(0); rx != 80 || tx != 80 {
		t.Fatalf("ctrl0 pins = %d/%d", rx, tx)
	}
	if rx, tx := twaiS31Pins(1); rx != 81 || tx != 83 {
		t.Fatalf("ctrl1 pins = %d/%d", rx, tx)
	}
	if !twaiS31PinValid(0) || !twaiS31PinValid(61) {
		t.Fatal("valid S31 pins rejected")
	}
	for _, pin := range []int32{-1, 62, 29, 41} {
		if twaiS31PinValid(pin) {
			t.Fatalf("invalid pin %d accepted", pin)
		}
	}

	f := newS31Fake()
	if code := twaiS31RoutePins(f, 0, 4, 5, ModeNormal); code != 0 {
		t.Fatalf("route = %#x", code)
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioOutSel+4*4]; got != 80 {
		t.Fatalf("ctrl0 outSel = %#x", got)
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioInSel+80*4]; got != (5&twaiS31InMask)|twaiS31InMatrix {
		t.Fatalf("ctrl0 inSel = %#x", got)
	}
	if code := twaiS31RoutePins(f, 1, 6, 7, ModeNormal); code != 0 {
		t.Fatalf("route ctrl1 = %#x", code)
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioOutSel+4*6]; got != 83 {
		t.Fatalf("ctrl1 outSel = %#x", got)
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioInSel+81*4]; got != (7&twaiS31InMask)|twaiS31InMatrix {
		t.Fatalf("ctrl1 inSel = %#x", got)
	}
	if code := twaiS31RoutePins(f, 0, 4, -1, ModeNormal); code != 0 {
		t.Fatalf("rx -1 = %#x", code)
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioInSel+80*4]; got != twaiS31ConstHigh|twaiS31InMatrix {
		t.Fatalf("rx const = %#x", got)
	}
	if code := twaiS31RoutePins(f, 0, -1, 5, ModeNormal); code != errBadPin {
		t.Fatalf("tx -1 normal = %#x", code)
	}
	if code := twaiS31RoutePins(f, 0, -1, 5, ModeListenOnly); code != 0 {
		t.Fatalf("tx -1 listen = %#x", code)
	}
	if code := twaiS31RoutePins(f, 0, 62, 5, ModeNormal); code != errBadPin {
		t.Fatalf("tx out of range = %#x", code)
	}
	if code := twaiS31RoutePins(f, 0, 4, 29, ModeNormal); code != errBadPin {
		t.Fatalf("rx hole = %#x", code)
	}

	// Self-test without a transceiver routes TX and RX to the same pad.
	f = newS31Fake()
	if code := twaiS31RoutePins(f, 0, 4, 4, ModeSelfTest); code != 0 {
		t.Fatalf("route shared pad = %#x", code)
	}
	mux := f.words[twaiS31IomuxBase+4*4]
	if mux&(twaiS31IomuxMcuSel|twaiS31IomuxFunIE|twaiS31IomuxFunPU) != twaiS31IomuxFuncGPIO<<12|twaiS31IomuxFunIE|twaiS31IomuxFunPU {
		t.Fatalf("shared pad mux = %#x", mux)
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioOutSel+4*4]; got != 80 {
		t.Fatalf("shared pad outSel = %#x", got)
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioInSel+80*4]; got != 4|twaiS31InMatrix {
		t.Fatalf("shared pad inSel = %#x", got)
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioEnW1TS]; got != 1<<4 {
		t.Fatalf("shared pad output enable = %#x", got)
	}
}

func TestS31WriteFilter(t *testing.T) {
	f := newS31Fake()
	base := twaiS31Base0
	twaiS31WriteFilter(f, base, Filter{})
	if f.words[base+twaiS31RegFiltMaskA] != 0 || f.words[base+twaiS31RegFiltValA] != 0 || f.words[base+twaiS31RegFiltCtrl] != 3 {
		t.Fatalf("accept-all filter regs = %#x/%#x/%#x", f.words[base+twaiS31RegFiltMaskA], f.words[base+twaiS31RegFiltValA], f.words[base+twaiS31RegFiltCtrl])
	}
	twaiS31WriteFilter(f, base, Filter{ID: 0x123, Mask: 0x7ff})
	if f.words[base+twaiS31RegFiltMaskA] != 0x7ff<<18 || f.words[base+twaiS31RegFiltValA] != 0x123<<18 || f.words[base+twaiS31RegFiltCtrl] != 1 {
		t.Fatalf("std filter regs = %#x/%#x/%#x", f.words[base+twaiS31RegFiltMaskA], f.words[base+twaiS31RegFiltValA], f.words[base+twaiS31RegFiltCtrl])
	}
	twaiS31WriteFilter(f, base, Filter{Extended: true, ID: 0x1abcdef, Mask: 0x1fffffff})
	if f.words[base+twaiS31RegFiltMaskA] != 0x1fffffff || f.words[base+twaiS31RegFiltValA] != 0x1abcdef || f.words[base+twaiS31RegFiltCtrl] != 2 {
		t.Fatalf("ext filter regs = %#x/%#x/%#x", f.words[base+twaiS31RegFiltMaskA], f.words[base+twaiS31RegFiltValA], f.words[base+twaiS31RegFiltCtrl])
	}
}

func checkS31BTR(t *testing.T, btr uint32, bitrate uint64) {
	t.Helper()
	prop := btr & 0x7f
	t1 := (btr >> 7) & 0x3f
	t2 := (btr >> 13) & 0x3f
	brp := (btr >> 19) & 0xff
	sjw := (btr >> 27) & 0x1f
	if brp == 0 || sjw == 0 || t2 == 0 {
		t.Fatalf("invalid BTR fields prop=%d t1=%d t2=%d brp=%d sjw=%d", prop, t1, t2, brp, sjw)
	}
	actual := uint64(twaiClockHz) / (uint64(brp) * uint64(1+prop+t1+t2))
	if actual != bitrate {
		t.Fatalf("BTR bitrate = %d, want %d (prop=%d t1=%d t2=%d brp=%d)", actual, bitrate, prop, t1, t2, brp)
	}
}

func TestS31Init(t *testing.T) {
	f := newS31Fake()
	if code := twaiS31Init(f, &hwConfig{controller: -1, bitrate: 500000}); code != errBadController {
		t.Fatalf("ctrl -1 = %#x", code)
	}
	if code := twaiS31Init(f, &hwConfig{controller: 2, bitrate: 500000}); code != errBadController {
		t.Fatalf("ctrl 2 = %#x", code)
	}
	if code := twaiS31Init(f, &hwConfig{controller: 0, bitrate: 500000, timing: &Timing{BRP: 256, TSEG1: 1, TSEG2: 1, SJW: 1}}); code != errBadTiming {
		t.Fatalf("bad timing = %#x", code)
	}
	if code := twaiS31Init(f, &hwConfig{controller: 0, bitrate: 0}); code != errBadBitrate {
		t.Fatalf("bad bitrate = %#x", code)
	}
	if code := twaiS31Init(f, &hwConfig{controller: 0, bitrate: 500000, txPin: -1, rxPin: 5}); code != errBadPin {
		t.Fatalf("tx -1 = %#x", code)
	}
	if code := twaiS31Init(f, &hwConfig{controller: 0, bitrate: 500000, txPin: 4, rxPin: 41}); code != errBadPin {
		t.Fatalf("rx hole = %#x", code)
	}
	if code := twaiS31Init(f, &hwConfig{controller: 0, bitrate: 500000, txPin: 29, rxPin: 5}); code != errBadPin {
		t.Fatalf("tx hole = %#x", code)
	}
	if len(f.words) > 4 {
		// Pin/timing validation must not touch clock registers.
		if f.words[twaiS31ClkrstBase+twaiS31ClkrstOff0] != 0 {
			t.Fatal("clock enabled despite validation failure")
		}
	}

	// Normal mode on controller 0.
	f = newS31Fake()
	cfg := &hwConfig{controller: 0, bitrate: 500000, txPin: 4, rxPin: 5, mode: ModeNormal, filter: Filter{ID: 0x123, Mask: 0x7ff}}
	if code := twaiS31Init(f, cfg); code != 0 {
		t.Fatalf("init = %#x", code)
	}
	base := twaiS31Base0
	clk := f.words[twaiS31ClkrstBase+twaiS31ClkrstOff0]
	if clk&(twaiS31ApbClkEn|twaiS31ClkSrc2|twaiS31ClkEn) != twaiS31ApbClkEn|twaiS31ClkSrc2|twaiS31ClkEn || clk&twaiS31RstEn != 0 {
		t.Fatalf("clock ctrl = %#x", clk)
	}
	memlp := f.words[twaiS31HpSysBase+twaiS31MemLpOff0]
	if memlp&0x0f != 0x02 {
		t.Fatalf("mem lp = %#x", memlp)
	}
	mode := f.words[base+twaiS31RegMode]
	wantMode := uint32(twaiS31ModeAFM | twaiS31ModeFDE | twaiS31ModeRXBAM | twaiS31ModeTBFBO | twaiS31ModeENA)
	if mode != wantMode {
		t.Fatalf("mode = %#x, want %#x", mode, wantMode)
	}
	checkS31BTR(t, f.words[base+twaiS31RegBTR], 500000)
	if f.words[base+twaiS31RegFiltMaskA] != 0x7ff<<18 || f.words[base+twaiS31RegFiltValA] != 0x123<<18 || f.words[base+twaiS31RegFiltCtrl] != 1 {
		t.Fatal("filter not programmed")
	}
	if f.words[base+twaiS31RegIntEnaClr] != 0xFFFFFFFF {
		t.Fatalf("int enable clr = %#x", f.words[base+twaiS31RegIntEnaClr])
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioOutSel+4*4]; got != 80 {
		t.Fatalf("tx routing = %#x", got)
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioInSel+80*4]; got != (5&twaiS31InMask)|twaiS31InMatrix {
		t.Fatalf("rx routing = %#x", got)
	}

	// Listen-only on controller 1: BMM+ROM, tx/rx pins may be -1.
	f = newS31Fake()
	if code := twaiS31Init(f, &hwConfig{controller: 1, bitrate: 250000, txPin: -1, rxPin: -1, mode: ModeListenOnly}); code != 0 {
		t.Fatalf("listen-only ctrl1 = %#x", code)
	}
	base = twaiS31Base1
	mode = f.words[base+twaiS31RegMode]
	if mode&(twaiS31ModeBMM|twaiS31ModeROM|twaiS31ModeENA) != twaiS31ModeBMM|twaiS31ModeROM|twaiS31ModeENA || mode&twaiS31ModeSTM != 0 {
		t.Fatalf("listen-only mode = %#x", mode)
	}
	if f.words[twaiS31ClkrstBase+twaiS31ClkrstOff1]&twaiS31ClkEn == 0 {
		t.Fatal("ctrl1 clock not enabled")
	}
	if f.words[twaiS31HpSysBase+twaiS31MemLpOff1]&0x0f != 2 {
		t.Fatal("ctrl1 memory not powered")
	}
	if got := f.words[twaiS31GpioBase+twaiS31GpioInSel+81*4]; got != twaiS31ConstHigh|twaiS31InMatrix {
		t.Fatalf("ctrl1 listen rx const = %#x", got)
	}
	checkS31BTR(t, f.words[base+twaiS31RegBTR], 250000)

	// Self-test sets STM + ILBP.
	f = newS31Fake()
	if code := twaiS31Init(f, &hwConfig{controller: 0, bitrate: 1000000, txPin: 4, rxPin: 5, mode: ModeSelfTest,
		timing: &Timing{BRP: 1, PropSeg: 10, TSEG1: 5, TSEG2: 4, SJW: 3}}); code != 0 {
		t.Fatalf("self-test init = %#x", code)
	}
	mode = f.words[twaiS31Base0+twaiS31RegMode]
	if mode&(twaiS31ModeSTM|twaiS31ModeILBP) != twaiS31ModeSTM|twaiS31ModeILBP {
		t.Fatalf("self-test mode = %#x", mode)
	}
	btr := f.words[twaiS31Base0+twaiS31RegBTR]
	if btr&0x7f != 10 || (btr>>7)&0x3f != 5 || (btr>>13)&0x3f != 4 || (btr>>19)&0xff != 1 || (btr>>27)&0x1f != 3 {
		t.Fatalf("explicit BTR = %#x", btr)
	}

	// Soft-reset never clearing returns a failure.
	f = newS31Fake()
	f.holdRST = true
	if code := twaiS31Init(f, &hwConfig{controller: 0, bitrate: 125000, txPin: 4, rxPin: 5}); code != errTxFailed {
		t.Fatalf("rst timeout = %#x", code)
	}

	// Bus integration: bof starts set and clears after a few polls.
	f = newS31Fake()
	f.words[twaiS31Base0+twaiS31RegEwl] = 1 << 18
	f.readHook = func(addr uintptr, v uint32) uint32 {
		if addr == twaiS31Base0+twaiS31RegEwl && f.cyc >= 3*twaiCyclesPerUS {
			return v &^ (1 << 18)
		}
		return v
	}
	if code := twaiS31Init(f, &hwConfig{controller: 0, bitrate: 125000, txPin: 4, rxPin: 5}); code != 0 {
		t.Fatalf("integrate init = %#x", code)
	}
	if f.cyc < 3*twaiCyclesPerUS {
		t.Fatal("init did not wait for bus integration")
	}
	// Bus integration wait is bounded when bof never clears.
	f = newS31Fake()
	f.words[twaiS31Base0+twaiS31RegEwl] = 1 << 18
	f.readHook = func(addr uintptr, v uint32) uint32 {
		if addr == twaiS31Base0+twaiS31RegEwl {
			return v | 1<<18
		}
		return v
	}
	if code := twaiS31Init(f, &hwConfig{controller: 0, bitrate: 125000, txPin: 4, rxPin: 5}); code != 0 {
		t.Fatalf("integrate timeout init = %#x", code)
	}
}

func TestS31FrameBuildParse(t *testing.T) {
	var w [20]uint32
	fr := Frame{ID: 0x123, Data: []byte{1, 2, 3, 4, 5}}
	twaiS31BuildFrame(&fr, &w)
	if w[0] != 5 || w[1] != 0x123<<18 || w[2] != 0 || w[3] != 0 || w[4] != 0x04030201 || w[5] != 0x05 {
		t.Fatalf("std build words = %#x", w[:6])
	}
	fr = Frame{ID: 0x1abcdef, Extended: true, Data: []byte{0xAA}}
	twaiS31BuildFrame(&fr, &w)
	if w[0] != 1|1<<6 || w[1] != 0x1abcdef || w[4] != 0xAA {
		t.Fatalf("ext build words = %#x", w[:5])
	}
	fr = Frame{ID: 0x55, Extended: true, RTR: true}
	twaiS31BuildFrame(&fr, &w)
	if w[0] != 1<<5|1<<6 || w[1] != 0x55 {
		t.Fatalf("rtr build words = %#x", w[:5])
	}
	fr = Frame{ID: 1, Data: make([]byte, 12)}
	twaiS31BuildFrame(&fr, &w)
	if w[0]&0x0f != 8 {
		t.Fatalf("oversized dlc = %#x", w[0])
	}

	var parseW [20]uint32
	parseW[0] = 3
	parseW[1] = 0x123 << 18
	parseW[4] = 0x04030201
	pf := twaiS31ParseFrame(&parseW)
	if pf.ID != 0x123 || pf.Extended || pf.RTR || !bytes.Equal(pf.Data, []byte{1, 2, 3}) {
		t.Fatalf("std parse = %+v", pf)
	}
	parseW[0] = 2 | 1<<6
	parseW[1] = 0x1abcdef
	parseW[4] = 0xAABBCCDD
	pf = twaiS31ParseFrame(&parseW)
	if pf.ID != 0x1abcdef || !pf.Extended || !bytes.Equal(pf.Data, []byte{0xDD, 0xCC}) {
		t.Fatalf("ext parse = %+v", pf)
	}
	parseW[0] = 1 << 5
	pf = twaiS31ParseFrame(&parseW)
	if !pf.RTR || pf.Data != nil {
		t.Fatalf("rtr parse = %+v", pf)
	}
	parseW[0] = 0x0f
	parseW[1] = 7 << 18
	pf = twaiS31ParseFrame(&parseW)
	if len(pf.Data) != 8 {
		t.Fatalf("oversized parse len = %d", len(pf.Data))
	}
}

func TestS31Send(t *testing.T) {
	f := newS31Fake()
	fr := Frame{ID: 0x123, Data: []byte{1, 2, 3}}
	if code := twaiS31Send(f, 0, &fr, false, 1000); code != 0 {
		t.Fatalf("send = %#x", code)
	}
	base := twaiS31Base0
	if len(f.txcmds) < 2 || f.txcmds[0] != twaiS31TxCR|twaiS31TxB0 || f.txcmds[len(f.txcmds)-1] != twaiS31TxCE|twaiS31TxB0 {
		t.Fatalf("tx commands = %#v", f.txcmds)
	}
	if got := f.words[base+twaiS31RegTxBuf0]; got != 3 {
		t.Fatalf("tx word0 = %#x", got)
	}
	if got := f.words[base+twaiS31RegTxBuf0+4]; got != 0x123<<18 {
		t.Fatalf("tx word1 = %#x", got)
	}
	if got := f.words[base+twaiS31RegTxBuf0+16]; got != 0x030201 {
		t.Fatalf("tx data = %#x", got)
	}
	if f.words[base+twaiS31RegTxStatus]&0x0f != twaiS31TxStateEmpty {
		t.Fatalf("tx state after success = %#x", f.words[base+twaiS31RegTxStatus])
	}

	// Controller 1 uses its own register block.
	f = newS31Fake()
	fr = Frame{ID: 0x1abcdef, Extended: true, Data: []byte{0xAA}}
	if code := twaiS31Send(f, 1, &fr, false, 1000); code != 0 {
		t.Fatalf("send ctrl1 = %#x", code)
	}
	base1 := twaiS31Base1
	if got := f.words[base1+twaiS31RegTxBuf0+4]; got != 0x1abcdef {
		t.Fatalf("ctrl1 tx id = %#x", got)
	}
	if f.words[twaiS31Base0+twaiS31RegTxBuf0+4] == 0x1abcdef {
		t.Fatal("ctrl1 wrote controller 0 buffer")
	}

	// Stale buffer state is cleared before mounting the frame.
	f = newS31Fake()
	f.words[twaiS31Base0+twaiS31RegTxStatus] = twaiS31TxStateOK
	if code := twaiS31Send(f, 0, &Frame{ID: 1}, false, 1000); code != 0 {
		t.Fatalf("send stale = %#x", code)
	}
	if len(f.txcmds) < 3 || f.txcmds[0] != twaiS31TxCE|twaiS31TxB0 {
		t.Fatalf("stale clear commands = %#v", f.txcmds)
	}

	// Stale buffer that never clears times out during cleanup.
	f = newS31Fake()
	f.words[twaiS31Base0+twaiS31RegTxStatus] = twaiS31TxStateAbort
	f.ignoreTXCE = true
	if code := twaiS31Send(f, 0, &Frame{ID: 1}, false, 1); code != errTimeout {
		t.Fatalf("send cleanup timeout = %#x", code)
	}

	// Failure state.
	f = newS31Fake()
	f.txResult = 1
	if code := twaiS31Send(f, 0, &Frame{ID: 1}, false, 1000); code != errTxFailed {
		t.Fatalf("send fail = %#x", code)
	}
	if f.words[twaiS31Base0+twaiS31RegTxStatus]&0x0f != twaiS31TxStateEmpty {
		t.Fatal("failed buffer not cleared")
	}

	// Aborted state (set directly on TXCR via result 2's eventual TXCA).
	f = newS31Fake()
	f.txResult = 2
	if code := twaiS31Send(f, 0, &Frame{ID: 1}, false, 1); code != errTimeout {
		t.Fatalf("send timeout = %#x", code)
	}
	foundCA := false
	for _, c := range f.txcmds {
		if c == twaiS31TxCA|twaiS31TxB0 {
			foundCA = true
		}
	}
	if !foundCA {
		t.Fatalf("no abort command in %#v", f.txcmds)
	}

	// Bus-off reported when TX fails due to bus-off.
	f = newS31Fake()
	f.txResult = 3
	if code := twaiS31Send(f, 0, &Frame{ID: 1}, false, 1000); code != errBusOff {
		t.Fatalf("send busoff fail = %#x", code)
	}
	// Bus-off detected in the wait loop while the buffer is still busy.
	f = newS31Fake()
	f.txResult = 4
	if code := twaiS31Send(f, 0, &Frame{ID: 1}, false, 1000); code != errBusOff {
		t.Fatalf("send busoff busy = %#x", code)
	}
	// Bus-off at entry.
	f = newS31Fake()
	f.words[twaiS31Base0+twaiS31RegEwl] |= 1 << 18
	if code := twaiS31Send(f, 0, &Frame{ID: 1}, false, 1000); code != errBusOff {
		t.Fatalf("send initial busoff = %#x", code)
	}
	// Aborted state observed after READY reports a transmit failure.
	f = newS31Fake()
	f.readHook = func(addr uintptr, v uint32) uint32 {
		if addr == twaiS31Base0+twaiS31RegTxStatus {
			// After the READY command is issued the fake state becomes 4; turn
			// that into the aborted state to cover the abort branch.
			if v&0x0f == twaiS31TxStateOK && len(f.txcmds) > 0 {
				return (v &^ 0x0f) | twaiS31TxStateAbort
			}
		}
		return v
	}
	if code := twaiS31Send(f, 0, &Frame{ID: 1}, false, 1000); code != errTxFailed {
		t.Fatalf("send abort state = %#x", code)
	}
}

func TestS31Recv(t *testing.T) {
	f := newS31Fake()
	var fr Frame
	if code := twaiS31Recv(f, 0, &fr, 0, Filter{}); code != errNoMessage {
		t.Fatalf("empty nonblocking = %#x", code)
	}
	if code := twaiS31Recv(f, 0, &fr, 2, Filter{}); code != errTimeout {
		t.Fatalf("empty timeout = %#x", code)
	}

	// Standard frame receive.
	f = newS31Fake()
	sent := Frame{ID: 0x321, Data: []byte{7, 8, 9}}
	f.addRx(0, encodeS31Frame(sent))
	if code := twaiS31Recv(f, 0, &fr, 0, Filter{}); code != 0 {
		t.Fatalf("recv std = %#x", code)
	}
	if fr.ID != 0x321 || fr.Extended || fr.RTR || !bytes.Equal(fr.Data, sent.Data) {
		t.Fatalf("recv std = %+v", fr)
	}
	if f.words[twaiS31Base0+twaiS31RegStatus]&twaiS31StatusRXNE != 0 {
		t.Fatal("RXNE not cleared after frame read")
	}

	// Extended frame receive on controller 1, with an ext filter.
	f = newS31Fake()
	sent = Frame{ID: 0x1abcdef, Extended: true, Data: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
	f.addRx(1, encodeS31Frame(sent))
	if code := twaiS31Recv(f, 1, &fr, 0, Filter{Extended: true, ID: 0x1abcdef, Mask: 0x1fffffff}); code != 0 {
		t.Fatalf("recv ext = %#x", code)
	}
	if fr.ID != sent.ID || !fr.Extended || !bytes.Equal(fr.Data, sent.Data) {
		t.Fatalf("recv ext = %+v", fr)
	}

	// RTR frame.
	f = newS31Fake()
	f.addRx(0, encodeS31Frame(Frame{ID: 0x12, RTR: true}))
	if code := twaiS31Recv(f, 0, &fr, 0, Filter{}); code != 0 || !fr.RTR || fr.ID != 0x12 || fr.Data != nil {
		t.Fatalf("recv rtr = %+v, %#x", fr, code)
	}

	// Filter reject non-blocking consumes the frame.
	f = newS31Fake()
	f.addRx(0, encodeS31Frame(Frame{ID: 0x123, Data: []byte{1}}))
	if code := twaiS31Recv(f, 0, &fr, 0, Filter{ID: 0x456, Mask: 0x7ff}); code != errNoMessage {
		t.Fatalf("recv filtered = %#x", code)
	}
	if f.words[twaiS31Base0+twaiS31RegStatus]&twaiS31StatusRXNE != 0 {
		t.Fatal("filtered frame not consumed")
	}

	// Filter reject followed by accepted frame within timeout.
	f = newS31Fake()
	f.addRx(0, encodeS31Frame(Frame{ID: 0x123, Data: []byte{1}}))
	f.addRx(0, encodeS31Frame(Frame{ID: 0x456, Data: []byte{2}}))
	if code := twaiS31Recv(f, 0, &fr, 100, Filter{ID: 0x456, Mask: 0x7ff}); code != 0 || fr.ID != 0x456 {
		t.Fatalf("recv second = %+v, %#x", fr, code)
	}

	// Data overrun is cleared with CDO, then the frame is read.
	f = newS31Fake()
	f.words[twaiS31Base0+twaiS31RegStatus] |= twaiS31StatusDOR
	f.addRx(0, encodeS31Frame(Frame{ID: 0x20, Data: []byte{1}}))
	if code := twaiS31Recv(f, 0, &fr, 0, Filter{}); code != 0 || fr.ID != 0x20 {
		t.Fatalf("recv overrun = %+v, %#x", fr, code)
	}
	if f.words[twaiS31Base0+twaiS31RegStatus]&twaiS31StatusDOR != 0 {
		t.Fatal("DOR not cleared")
	}
	foundCDO := false
	for _, c := range f.cmds {
		if c == twaiS31CmdCDO {
			foundCDO = true
		}
	}
	if !foundCDO {
		t.Fatalf("no CDO command: %#v", f.cmds)
	}

	// Bus-off during receive.
	f = newS31Fake()
	f.words[twaiS31Base0+twaiS31RegEwl] |= 1 << 18
	if code := twaiS31Recv(f, 0, &fr, 0, Filter{}); code != errBusOff {
		t.Fatalf("recv busoff = %#x", code)
	}

	// rwcnt clamp protects the local word array.
	f = newS31Fake()
	raw := encodeS31Frame(Frame{ID: 0x5, Data: []byte{1, 2, 3, 4, 5, 6, 7, 8}})
	raw[0] = (raw[0] &^ (0x1f << 11)) | (31 << 11)
	f.addRx(0, raw)
	if code := twaiS31Recv(f, 0, &fr, 0, Filter{}); code != 0 || fr.ID != 0x5 || len(fr.Data) != 8 {
		t.Fatalf("recv clamped = %+v, %#x", fr, code)
	}
}

func TestS31StatusFilterRecoverClose(t *testing.T) {
	f := newS31Fake()
	base := twaiS31Base0
	f.words[base+twaiS31RegRecTec] = 10 | (20 << 16)
	f.words[base+twaiS31RegStatus] = twaiS31StatusDOR | twaiS31StatusEWL
	f.words[base+twaiS31RegRxStatus] = 3 << 4
	var st Status
	if code := twaiS31Status(f, 0, &st); code != 0 {
		t.Fatalf("status = %#x", code)
	}
	if st.REC != 10 || st.TEC != 20 || st.State != StateErrorActive || !st.ErrorWarning || !st.RXOverrun || st.RXMissed || st.RXCount != 3 {
		t.Fatalf("active status = %+v", st)
	}
	// Passive.
	f.words[base+twaiS31RegEwl] = 1 << 17
	f.words[base+twaiS31RegRecTec] = 0x1ff | (0x1ff << 16)
	twaiS31Status(f, 0, &st)
	if !st.ErrorPassive || st.State != StateErrorPassive || st.REC != 0x1ff || st.TEC != 0x1ff {
		t.Fatalf("passive status = %+v", st)
	}
	// Bus-off dominates.
	f.words[base+twaiS31RegEwl] |= 1 << 18
	twaiS31Status(f, 0, &st)
	if !st.BusOff || st.State != StateBusOff || st.ErrorPassive {
		t.Fatalf("bus-off status = %+v", st)
	}
	// Controller 1 status comes from its own block.
	f = newS31Fake()
	f.words[twaiS31Base1+twaiS31RegRecTec] = 33 | (44 << 16)
	twaiS31Status(f, 1, &st)
	if st.REC != 33 || st.TEC != 44 || st.State != StateErrorActive {
		t.Fatalf("ctrl1 status = %+v", st)
	}

	// SetFilter toggles ENA around the register writes.
	f = newS31Fake()
	f.words[base+twaiS31RegMode] = twaiS31ModeENA | twaiS31ModeFDE
	if code := twaiS31SetFilter(f, 0, Filter{ID: 0x55, Mask: 0x7ff}); code != 0 {
		t.Fatalf("set filter = %#x", code)
	}
	if f.words[base+twaiS31RegMode]&twaiS31ModeENA == 0 || f.words[base+twaiS31RegMode]&twaiS31ModeFDE == 0 {
		t.Fatalf("mode after set filter = %#x", f.words[base+twaiS31RegMode])
	}
	if f.words[base+twaiS31RegFiltValA] != 0x55<<18 || f.words[base+twaiS31RegFiltCtrl] != 1 {
		t.Fatal("filter registers not updated")
	}
	sawDisabled := false
	for _, m := range f.modeWrites {
		if m&twaiS31ModeENA == 0 {
			sawDisabled = true
		}
	}
	if !sawDisabled {
		t.Fatal("controller not disabled while changing filter")
	}

	// SetFilter re-enables ENA and waits for bus integration again.
	f = newS31Fake()
	f.words[base+twaiS31RegMode] = twaiS31ModeENA
	f.words[base+twaiS31RegEwl] = 1 << 18
	f.readHook = func(addr uintptr, v uint32) uint32 {
		if addr == base+twaiS31RegEwl && f.cyc >= 3*twaiCyclesPerUS {
			return v &^ (1 << 18)
		}
		return v
	}
	if code := twaiS31SetFilter(f, 0, Filter{}); code != 0 {
		t.Fatalf("set filter integrate = %#x", code)
	}
	if f.cyc < 3*twaiCyclesPerUS {
		t.Fatal("set filter did not wait for bus integration")
	}

	// Recover: not bus-off.
	f = newS31Fake()
	if code := twaiS31Recover(f, 0, 10); code != errNotBusOff {
		t.Fatalf("recover not busoff = %#x", code)
	}
	// Recover success.
	f = newS31Fake()
	f.words[base+twaiS31RegEwl] = 1 << 18
	if code := twaiS31Recover(f, 0, 100); code != 0 {
		t.Fatalf("recover = %#x", code)
	}
	if f.words[base+twaiS31RegEwl]&(1<<18) != 0 {
		t.Fatal("busoff bit not cleared")
	}
	if len(f.cmds) == 0 || f.cmds[0] != twaiS31CmdERCRST {
		t.Fatalf("recover commands = %#v", f.cmds)
	}
	// Recover timeout when bus-off persists.
	f = newS31Fake()
	f.words[base+twaiS31RegEwl] = 1 << 18
	f.recoverClears = false
	if code := twaiS31Recover(f, 0, 2); code != errTimeout {
		t.Fatalf("recover timeout = %#x", code)
	}
	// Recover command that never self-clears fails.
	f = newS31Fake()
	f.words[base+twaiS31RegEwl] = 1 << 18
	f.holdCmd = true
	if code := twaiS31Recover(f, 0, 100); code != errTxFailed {
		t.Fatalf("recover stuck cmd = %#x", code)
	}
	// Recover delayed clear.
	f = newS31Fake()
	f.words[base+twaiS31RegEwl] = 1 << 18
	f.recoverClears = false
	f.readHook = func(addr uintptr, v uint32) uint32 {
		if addr == base+twaiS31RegEwl && f.cyc >= 2*twaiCyclesPerUS {
			return v &^ (1 << 18)
		}
		return v
	}
	if code := twaiS31Recover(f, 0, 100); code != 0 {
		t.Fatalf("recover delayed = %#x", code)
	}

	// Close.
	f = newS31Fake()
	f.words[base+twaiS31RegMode] = twaiS31ModeENA
	f.words[twaiS31ClkrstBase+twaiS31ClkrstOff0] = twaiS31ApbClkEn | twaiS31ClkEn
	f.words[twaiS31HpSysBase+twaiS31MemLpOff0] = 0x02
	if code := twaiS31Close(f, 0); code != 0 {
		t.Fatalf("close = %#x", code)
	}
	if f.words[base+twaiS31RegMode]&twaiS31ModeENA != 0 {
		t.Fatal("close left controller enabled")
	}
	if f.words[base+twaiS31RegIntEnaClr] != 0xFFFFFFFF {
		t.Fatal("close did not disable interrupts")
	}
	clk := f.words[twaiS31ClkrstBase+twaiS31ClkrstOff0]
	if clk&(twaiS31ApbClkEn|twaiS31ClkEn) != 0 || clk&twaiS31RstEn == 0 {
		t.Fatalf("clock after close = %#x", clk)
	}
	if f.words[twaiS31HpSysBase+twaiS31MemLpOff0]&0x0f != 0x06 {
		t.Fatalf("mem lp after close = %#x", f.words[twaiS31HpSysBase+twaiS31MemLpOff0])
	}
}
