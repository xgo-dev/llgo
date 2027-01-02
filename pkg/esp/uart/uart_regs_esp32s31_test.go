//go:build esp32s31 && !(llgo && baremetal)

package uart

import (
	"testing"
)

type s31UARTWrite struct {
	addr uintptr
	val  uint32
}

type s31UARTRegs struct {
	words  map[uintptr]uint32
	writes []s31UARTWrite
	reads  int
	// updateClearAfter is the number of poll reads after which a set
	// REG_UPDATE bit clears itself; 0 means it never clears.
	updateClearAfter int
	updatePolls      int
}

func (r *s31UARTRegs) read(addr uintptr) uint32 {
	r.reads++
	if addr == uartPortBase1+uartRegRegUpdate && r.words[addr]&1 != 0 {
		r.updatePolls++
		if r.updateClearAfter > 0 && r.updatePolls == r.updateClearAfter {
			r.words[addr] &^= 1
		}
	}
	return r.words[addr]
}
func (r *s31UARTRegs) write(addr uintptr, v uint32) {
	r.writes = append(r.writes, s31UARTWrite{addr, v})
	r.words[addr] = v
}
func (r *s31UARTRegs) set(addr uintptr, bits uint32)   { r.write(addr, r.read(addr)|bits) }
func (r *s31UARTRegs) clear(addr uintptr, bits uint32) { r.write(addr, r.read(addr)&^bits) }

func newS31UARTRs(ctrl uintptr) *s31UARTRegs {
	return &s31UARTRegs{words: map[uintptr]uint32{ctrl: 0x8260}, updateClearAfter: 1}
}

func (r *s31UARTRegs) checkWrites(t *testing.T, want ...s31UARTWrite) {
	t.Helper()
	if len(r.writes) != len(want) {
		t.Fatalf("writes = %#x, want %#x", r.writes, want)
	}
	for i := range want {
		if r.writes[i] != want[i] {
			t.Fatalf("write %d = %#x, want %#x (all %#x)", i, r.writes[i], want[i], r.writes)
		}
	}
}

func TestS31UARTClockInit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		idx   int32
		baud  uint32
		ctrl  uintptr
		ctrlV uint32
	}{
		{"UART1 115200", 0, 115200, 0x2058708c, 0x000000c3},
		{"UART2 9600", 1, 9600, 0x20587090, 0x000002c3},
		{"UART3 300", 2, 300, 0x20587094, 0x000041c3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newS31UARTRs(tc.ctrl)
			sclkDiv, ok := uartPortClockInit(r, tc.idx, portBase(tc.idx), tc.baud)
			if !ok {
				t.Fatal("clock init rejected valid baud")
			}
			if wantDiv := (tc.ctrlV >> 8) + 1; sclkDiv != wantDiv {
				t.Fatalf("sclk div = %d, want %d", sclkDiv, wantDiv)
			}
			// Enable all gates, pulse reset, and write the pre-divider.
			r.checkWrites(t,
				s31UARTWrite{tc.ctrl, tc.ctrlV},
				s31UARTWrite{tc.ctrl, tc.ctrlV | hpUartApbRstEn},
				s31UARTWrite{tc.ctrl, tc.ctrlV},
			)
		})
	}
}

func TestS31UARTSetBaudPreservesBits(t *testing.T) {
	ctrl := uintptr(0x2058708c)
	r := newS31UARTRs(ctrl)
	div, ok := uartPortClockSetBaud(r, 0, uartPortBase1, 9600)
	if !ok || div != 3 {
		t.Fatalf("clock set baud = %d, %v", div, ok)
	}
	// Only the pre-divider field changes; the clock source and enables
	// survive, and no reset or register update is issued.
	r.checkWrites(t, s31UARTWrite{ctrl, 0x00000260})
}

func TestS31UARTRXTimeout(t *testing.T) {
	base := uartPortBase1
	r := newS31UARTRs(0x2058708c)
	r.words[base+uartRegToutConf] = 1 // keep an existing enable bit
	uartSetRxTimeoutHw(r, base)
	r.checkWrites(t,
		s31UARTWrite{base + uartRegToutConf, 0x191}, // 100 bit times at 8N1, enable
		s31UARTWrite{base + uartRegRegUpdate, 1},
	)
	if r.words[base+uartRegToutConf] != 0x191 {
		t.Fatalf("tout_conf = %#x", r.words[base+uartRegToutConf])
	}
}

func TestS31UARTUpdatePollBounded(t *testing.T) {
	r := newS31UARTRs(0x2058708c)
	r.updateClearAfter = 0
	uartUpdate(r, uartPortBase1)
	if r.updatePolls != 4096 {
		t.Fatalf("polls = %d, want 4096", r.updatePolls)
	}
	// A responding timer returns after one poll and does not re-write.
	r = newS31UARTRs(0x2058708c)
	r.updateClearAfter = 1
	uartUpdate(r, uartPortBase1)
	if r.updatePolls != 1 {
		t.Fatalf("polls with response = %d, want 1", r.updatePolls)
	}
	r.checkWrites(t, s31UARTWrite{uartPortBase1 + uartRegRegUpdate, 1})
}

func TestS31UARTClockRefusesInvalidBaud(t *testing.T) {
	ctrl := uintptr(0x2058708c)
	for _, baud := range []uint32{0, 1} {
		r := newS31UARTRs(ctrl)
		if d, ok := uartPortClockInit(r, 0, uartPortBase1, baud); ok || d != 0 {
			t.Fatalf("init(%d) = %d,%v", baud, d, ok)
		}
		if d, ok := uartPortClockSetBaud(r, 0, uartPortBase1, baud); ok || d != 0 {
			t.Fatalf("set baud(%d) = %d,%v", baud, d, ok)
		}
		if len(r.writes) != 0 {
			t.Fatalf("invalid baud %d wrote %#x", baud, r.writes)
		}
	}
}

func TestS31UARTDeinitClock(t *testing.T) {
	ctrl := uintptr(0x20587090)
	r := newS31UARTRs(ctrl)
	uartPortClockDeinit(r, 1, uartPortBase2)
	r.checkWrites(t,
		s31UARTWrite{ctrl, 0x8260 | hpUartApbRstEn},
		s31UARTWrite{ctrl, 0x8260},
	)
}

func TestS31UARTRegFields(t *testing.T) {
	// The FIFO and interrupt paths are in the baremetal backend; these
	// pin the register-table facts those paths rely on.
	if uartRegFifo != 0 || uartRegIntRaw != 0x04 || uartRegIntClr != 0x10 ||
		uartRegRxFilt != 0x18 || uartRegStatus != 0x1C || uartRegConf0 != 0x20 ||
		uartRegConf1 != 0x24 || uartRegHwfc != 0x2C || uartRegIdleConf != 0x48 ||
		uartRegRs485 != 0x4C || uartRegToutConf != 0x64 || uartRegFsmStatus != 0x70 ||
		uartRegClkConf != 0x88 || uartRegRegUpdate != 0x98 {
		t.Fatal("S31 UART register offsets drifted")
	}
	if uartIntRxFifoFull != 1 || uartIntTxFifoEmpty != 2 ||
		uartIntParityErr != 4 || uartIntFrmErr != 8 || uartIntRxFifoOvf != 16 ||
		uartIntBrkDet != 128 || uartIntRxFifoTout != 256 || uartIntTxDone != 1<<14 {
		t.Fatal("S31 UART interrupt bits drifted")
	}
	if uartStatusRxCntShift != 0 || uartStatusTxCntShift != 16 ||
		uartFsmUtxOutShift != 4 || uartClkdivFragShift != 20 {
		t.Fatal("S31 UART status layout drifted")
	}
	if uartRegFlow != uartRegHwfc || uartRxFlowEnBit != 256 ||
		uartConf1ClkEn != 1<<21 || uartConf0Loopback != 1<<12 ||
		uartConf0ParityEn != 2 || uartConf0Parity != 1 ||
		uartConf0BitNumMsk != 3<<2 || uartConf0StopMsk != 3<<4 ||
		uartGpioBase != 0x20583000 || uartIoMuxBase != 0x20582000 ||
		uartGpioEnW1TS != 0x38 || uartGpioEnW1TS1 != 0x44 ||
		uartGpioEnW1TC != 0x3c || uartGpioOutSel != 0xaf4 ||
		uartGpioInSel != 0x2f4 || uartOutSelMask != 0x1ff ||
		uartInSelMask != 0xff || uartSigInSelB != 1<<9 ||
		uartIoMuxFunIE != 1<<9 || uartIoMuxFunPU != 1<<8 ||
		uartIoMuxMcuSel != 7<<12 || uartIoMuxFuncGPIO != 1 ||
		uartFifoLen != 128 || uartClkdivMax != 0xfff ||
		uartSourceHz != 80_000_000 || uartCyclesPerMs != 160_000 {
		t.Fatal("S31 UART config/routing constants drifted")
	}
	if uartPortBase1 != 0x2038B000 || uartPortBase2 != 0x2038C000 ||
		uartPortBase3 != 0x2038D000 || uartSigs != [5]uint32{10, 13, 16, 137, 0} {
		t.Fatal("S31 UART port facts drifted")
	}
}

func TestS31UARTPinBounds(t *testing.T) {
	for _, pin := range []int32{-1, 29, 41, 62} {
		if uartPinOK(pin) {
			t.Fatalf("uartPinOK(%d)=true", pin)
		}
	}
	for _, pin := range []int32{0, 28, 30, 40, 42, 61} {
		if !uartPinOK(pin) {
			t.Fatalf("uartPinOK(%d)=false", pin)
		}
	}
}

func TestS31UARTErrorMapping(t *testing.T) {
	initSentinels()
	if got := errOf(0); got != nil {
		t.Fatalf("errOf(0) = %v", got)
	}
	for _, tc := range []struct {
		code int32
		want error
	}{
		{errConsoleReserved, ErrConsoleReserved},
		{errNotInit, ErrNotInit},
		{errBadValue, ErrBadValue},
		{0x107, ErrTimeout},
	} {
		if got := errOf(tc.code); got != tc.want {
			t.Fatalf("errOf(%#x) = %v, want %v", tc.code, got, tc.want)
		}
	}
	if got := errOf(0x102); got == nil {
		t.Fatal("errOf(0x102) = nil")
	}
}
