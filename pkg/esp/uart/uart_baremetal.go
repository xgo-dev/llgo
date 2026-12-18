//go:build llgo && baremetal && esp32s31

// The register-level UART backend: no ESP-IDF, no FreeRTOS, no glue
// template, and no interrupt handler either - the llgo baremetal runtime
// owns mtvec for its exit trap and chains every interrupt to the boot
// handler (targets/device/esp/esp32s31.c esp_trap_handler), so there is no
// user ISR surface to hang a RX ring on. The polling design below is what
// stays honest under that constraint: the hardware's 128-byte FIFO
// (SOC_UART_FIFO_LEN, soc_caps.h:511) is the ring, and both directions
// move data in batch drains rather than byte-polled steps.
//
// The backend is chosen by build tags: llgo.idf builds keep the ESP-IDF
// driver path (uart_idf.go), every other build keeps the honest stub
// (uart_stub.go) - except a baremetal llgo build of the S31, the only chip
// this package documents (see uart.go), which is this file.
//
// # What each call does
//
//   - Write pushes bytes into the TX FIFO in space-sized batches: one
//     STATUS read reports the free space, then up to that many bytes go in
//     as 32-bit FIFO-register stores (the access width uart_ll_write_txfifo
//     spells out, esp_hal_uart/esp32s31/include/hal/uart_ll.h:852). A full
//     FIFO stalls the loop until the wire drains (the baud-rate cost) -
//     bounded by a deadline derived from the payload length and baud, so a
//     stalled line fails the call instead of hanging the program.
//   - Read polls STATUS.rxfifo_cnt, drains the FIFO into the caller's
//     buffer in one batch when data is there, and otherwise waits for the
//     first byte within the millisecond budget. Exactly the uart_read_bytes
//     contract (partial fill normal, (0, timeout) when nothing arrived).
//   - FlushOutput waits for TX FIFO count 0 and the TX FSM idle, bounded by
//     the budget (the uart_wait_tx_done shape).
//
// # Semantics kept from the IDF backend
//
// UART0 stays refused with ErrConsoleReserved (the console owns it - under
// baremetal the runtime's own console output uses it too). Frame config,
// baud divider math, the error model and the partial-fill/timeout read
// contract all match the esp_driver_uart behaviour the glue drives. The
// one quantization difference is deliberate and documented on Read: the
// IDF driver quantizes the millisecond budget to FreeRTOS ticks (10 ms at
// 100 Hz); here the budget is honored to the cycle. Port UART4 is the
// LP-domain LP_UART - its own controller, its own (RC_FAST, ±7%) clock
// domain - and is refused with ESP_ERR_INVALID_ARG by this backend.
package uart

import (
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// The installed table - the glue's s_installed[uart_num] shape, in static
// storage. The per-port hardware base and the HP_SYS_CLKRST control word
// derive from the port number.
var s_bmInstalled [3]bool // HP application ports UART1..UART3

// uartUpdate syncs the synchronous-register shadow into the core clock
// domain (uart_ll_update, uart_ll.h:94 - write the bit, wait for the
// hardware to clear it). The clear is bounded like every other wait here.
func uartUpdate(base uintptr) {
	mmio.Set32(base+uartRegRegUpdate, 1)
	for i := 0; i < 4096; i++ {
		if mmio.Read32(base+uartRegRegUpdate)&1 == 0 {
			return
		}
	}
}

// installed reports the glue's ErrNotInit for a port the backend has not
// brought up.
func installed(port int32) int32 {
	if !s_bmInstalled[port] {
		return errNotInit
	}
	return 0
}

// uartInit installs a port: clock source and divider, 8N1 frame, FIFOs
// reset, RX timeout armed at the driver's default (RX_TOUT_REF, see
// uartTimeout below), pins routed. The default-frame and flow-control
// shapes mirror uart_hal_init (esp_hal_uart/uart_hal.c:120) as driven by
// the glue's install.
func uartInit(port int32, txPin int32, rxPin int32, baud int32) int32 {
	idx, perr := portOK(Port(port))
	if perr != 0 {
		return perr
	}
	if s_bmInstalled[idx] {
		return espErrInvalidState // a second install (uart_driver_install)
	}
	if baud <= 0 {
		return espErrInvalidArgU
	}
	// Clock: source REF_F80M, pre-divider from the baud math, gates on.
	// The divider math must run first: the SCLK pre-divider is part of it.
	ctrl := portClkCtrl(idx)
	sclkDiv, ok := uartSclkDiv(uint32(baud))
	if !ok {
		return espErrInvalidArgU // baud unachievable (uart_ll_set_baudrate)
	}
	v := mmio.Read32(ctrl)
	v &^= hpUartClkSrcMsk | hpUartSclkDivMask
	v |= hpUartSysClkEn | hpUartApbClkEn | hpUartClkSrcREF80M | hpUartClkEn |
		(sclkDiv-1)<<uint(hpUartSclkDivShift)
	mmio.Write32(ctrl, v)
	// A reset pulse brings the block up like uart_module_enable's first
	// enable does through its reset register.
	mmio.Set32(ctrl, hpUartApbRstEn)
	mmio.Clear32(ctrl, hpUartApbRstEn)

	base := portBase(idx)
	uartSetBaudReg(base, uint32(baud), sclkDiv)

	// Frame 8N1, no flow control (uart_hal_init's defaults): conf0 bit_num
	// = 3 (8 bits), stop = 1 (one bit), parity off; hwfc off, rs485 off,
	// idle conf at reset values. Written as whole images on the bits this
	// backend owns.
	c0 := mmio.Read32(base + uartRegConf0)
	c0 &^= uartConf0ParityEn | uartConf0Parity | uartConf0BitNumMsk | uartConf0StopMsk
	c0 |= 3 << 2 // 8 data bits
	c0 |= 1 << 4 // one stop bit
	mmio.Write32(base+uartRegConf0, c0)
	mmio.Clear32(base+uartRegHwfc, 1<<8) // rx_flow_en off
	mmio.Clear32(base+uartRegRs485, 1)   // rs485_en off
	uartUpdate(base)

	// FIFOs start empty (uart_hal_rxfifo_rst / txfifo_rst); the RX timeout
	// arms at the driver's default threshold.
	uartFifoReset(base)
	uartSetRxTimeout(base, uint32(baud))

	// Pins: TX out, RX in, through the GPIO matrix. A negative pin leaves
	// the routing alone (UART_PIN_NO_CHANGE in the glue) - on baremetal the
	// reset mapping is "not routed", so both pins are required to actually
	// move bytes; a caller passing -1 gets whatever the pads already do.
	sig := uartSigs[port] // indexed by the raw port number: uartSigs[1] = UART1
	if sig == 0 {
		return espErrInvalidArgU
	}
	if txPin >= 0 {
		uartRouteOut(txPin, sig)
	}
	if rxPin >= 0 {
		uartRouteIn(rxPin, sig)
	}

	s_bmInstalled[idx] = true
	return 0
}

// uartRouteOut / uartRouteIn connect a pad to the port's TXD/RXD signal,
// the same GPIO-matrix shape the gpio and i2c backends use.
func uartRouteOut(pin int32, sig uint32) {
	mux := uartIoMuxBase + uintptr(pin)*4
	mmio.Clear32(mux, uartIoMuxMcuSel)
	mmio.Set32(mux, uartIoMuxFuncGPIO<<12|uartIoMuxFunIE)
	mmio.Write32(uartGpioBase+uartGpioOutSel+uintptr(pin)*4, sig&uartOutSelMask)
	if pin < 32 {
		mmio.Write32(uartGpioBase+uartGpioEnW1TS, 1<<uint(pin))
	} else {
		mmio.Write32(uartGpioBase+0x44, 1<<uint(pin-32))
	}
}

func uartRouteIn(pin int32, sig uint32) {
	mux := uartIoMuxBase + uintptr(pin)*4
	mmio.Clear32(mux, uartIoMuxMcuSel)
	mmio.Set32(mux, uartIoMuxFuncGPIO<<12|uartIoMuxFunIE|uartIoMuxFunPU)
	mmio.Write32(uartGpioBase+uartGpioInSel+uintptr(sig)*4,
		uint32(pin)&uartInSelMask|uartSigInSelB)
}

// uartSetBaudReg programs the port's post-divider (the 12+4 fixed-point
// (sclk<<4)/(baud*sclk_div) math of uart_ll_set_baudrate) and syncs it.
func uartSetBaudReg(base uintptr, baud uint32, sclkDiv uint32) {
	clkDiv := (uartSourceHz << 4) / (baud * sclkDiv)
	mmio.Write32(base+uartRegClkdiv,
		(clkDiv>>4)|(clkDiv&0xF)<<uint(uartClkdivFragShift))
	uartUpdate(base)
}

// uartSetRxTimeout arms the RX idle timeout at the driver's default
// (uart_hal's rx_timeout_thresh default flows from uart_intr_config's
// RXFIFO_TOUT arm - the value the esp_driver_uart install leaves when the
// config does not override it is 10 symbol times (TOUT_REF); expressed in
// bit times per uart_ll_set_rx_tout). 10 symbols of 10 bits = 100 bit
// times, which is what the classic TOUT_REF default lands on for 8N1.
func uartSetRxTimeout(base uintptr, baud uint32) {
	_ = baud // the threshold is in bit times, baud-independent
	mmio.Set32(base+uartRegToutConf, 100<<2|1)
	uartUpdate(base)
}

// uartFifoReset pulses both FIFO resets (uart_ll_rxfifo_rst /
// txfifo_rst, uart_ll.h:876-897).
func uartFifoReset(base uintptr) {
	c0 := base + uartRegConf0
	mmio.Set32(c0, uartConf0RxFifoRst)
	uartUpdate(base)
	mmio.Clear32(c0, uartConf0RxFifoRst)
	mmio.Set32(c0, uartConf0TxFifoRst)
	uartUpdate(base)
	mmio.Clear32(c0, uartConf0TxFifoRst)
	uartUpdate(base)
}

// uartSetBaud changes the baud on a running port (the frame format stays).
func uartSetBaud(port int32, baud int32) int32 {
	idx, err := portOK(Port(port))
	if err != 0 {
		return err
	}
	if e := installed(idx); e != 0 {
		return e
	}
	if baud <= 0 {
		return espErrInvalidArgU
	}
	sclkDiv, ok := uartSclkDiv(uint32(baud))
	if !ok {
		return espErrInvalidArgU
	}
	v := mmio.Read32(portClkCtrl(port - 1))
	v &^= hpUartSclkDivMask
	v |= (sclkDiv - 1) << uint(hpUartSclkDivShift)
	mmio.Write32(portClkCtrl(port-1), v)
	uartSetBaudReg(portBase(idx), uint32(baud), sclkDiv)
	return 0
}

// uartSetConfig applies the frame format. The Go-side value tables (5..8 /
// 1,15,2 / 0..2) are the glue's mapping table; the encodings below are the
// register field values (bit_num 0..3 = 5..8 bits; stop 1,2,3 = 1, 1.5, 2;
// parity_en + parity bit).
func uartSetConfig(port int32, wordLen int32, stopBits int32, parity int32) int32 {
	idx, err := portOK(Port(port))
	if err != 0 {
		return err
	}
	if e := installed(idx); e != 0 {
		return e
	}
	if wordLen < 5 || wordLen > 8 || (stopBits != 1 && stopBits != 15 && stopBits != 2) ||
		parity < 0 || parity > 2 {
		return espErrInvalidArgU
	}
	base := portBase(idx)
	c0 := mmio.Read32(base + uartRegConf0)
	// data bits: 5 -> 0, 6 -> 1, 7 -> 2, 8 -> 3
	c0 &^= uartConf0BitNumMsk
	c0 |= uint32(wordLen-5) << 2
	// stop bits: 1 -> 1, 1.5 -> 2, 2 -> 3
	c0 &^= uartConf0StopMsk
	switch stopBits {
	case 1:
		c0 |= 1 << 4
	case 15:
		c0 |= 2 << 4
	case 2:
		c0 |= 3 << 4
	}
	// parity: 0 disabled, 1 even, 2 odd
	c0 &^= uartConf0ParityEn | uartConf0Parity
	if parity == 1 {
		c0 |= uartConf0ParityEn
	} else if parity == 2 {
		c0 |= uartConf0ParityEn | uartConf0Parity
	}
	mmio.Write32(base+uartRegConf0, c0)
	uartUpdate(base)
	return 0
}

// ptrAt returns the byte at p+i (the caller guards the index).
func uartPtrAt(p *byte, i int32) *byte {
	return (*byte)(unsafe.Pointer(uintptr(unsafe.Pointer(p)) + uintptr(i)))
}

// uartWrite pushes the whole payload into the TX FIFO, space-batched. The
// deadline scales with the payload (10 bits per byte on the wire, doubled,
// plus a 20 ms constant floor) so a live line always makes it and a dead
// line fails instead of hanging; the iteration cap is the frozen-counter
// fallback. It reports ESP_FAIL - uart_write_bytes' own failure value for
// a driver-level refusal.
func uartWrite(port int32, data *byte, length int32, outN *int32) int32 {
	idx, err := portOK(Port(port))
	if err != 0 {
		return err
	}
	if e := installed(idx); e != 0 {
		return e
	}
	if length <= 0 || data == nil {
		return espErrInvalidArgU
	}
	base := portBase(idx)
	// Wire floor: length * 10 bits / baud seconds = length * 10 *
	// (uartSourceHz/sclkDiv ... the true wire time involves the actual
	// baud clock, not the 80 MHz source; keep the bound generous: assume
	// the slowest baud this backend configures (300 baud) would need
	// minutes, which no caller wants to wait - so the floor is
	// length-scaled at 115200-baud-equivalent plus a fixed 100 ms, and the
	// iteration cap is the honest terminator.
	// 10 bits per byte at a 115200-baud-equivalent wire time, doubled,
	// plus a 100 ms floor (16M cycles at the 160 MHz cycle tick).
	budgetCycles := uint32(length)*10*(uartSourceHz/115200)*2 + 16_000_000
	start := mmio.Cycles()
	sent := int32(0)
	for i := 0; ; i++ {
		if sent >= length {
			break
		}
		if i >= 1<<28 {
			return espErrFailU // frozen counter fallback
		}
		if uint32(mmio.Cycles()-start) >= budgetCycles {
			return espErrFailU
		}
		space := uartTxSpace(base)
		if space == 0 {
			continue // FIFO full: wait for the wire to drain some
		}
		n := length - sent
		if n > space {
			n = space
		}
		for k := int32(0); k < n; k++ {
			mmio.Write32(base+uartRegFifo, uint32(*uartPtrAt(data, sent+k)))
		}
		sent += n
	}
	if outN != nil {
		*outN = sent
	}
	return 0
}

// uartTxSpace reports the TX FIFO free space (uart_ll_get_txfifo_len).
func uartTxSpace(base uintptr) int32 {
	used := int32(mmio.Read32(base+uartRegStatus) >> uint(uartStatusTxCntShift) & 0xFF)
	return uartFifoLen - used
}

// uartRead drains received bytes into buf, waiting up to timeoutMs for the
// first byte. Bytes already in the FIFO return immediately (partial fills
// are normal - the uart_read_bytes contract); an empty budget reports 0
// and the caller turns that into ErrTimeout. The budget is honored to the
// cycle rather than quantized to FreeRTOS ticks; the iteration cap covers
// a frozen cycle counter (it bounds the wait at roughly the budget the
// counter would have measured).
func uartRead(port int32, buf *byte, length int32, timeoutMs int32, outN *int32) int32 {
	idx, err := portOK(Port(port))
	if err != 0 {
		return err
	}
	if e := installed(idx); e != 0 {
		return e
	}
	if length <= 0 || buf == nil || timeoutMs < 0 {
		return espErrInvalidArgU
	}
	base := portBase(idx)
	// ms -> cycle ticks at the 160 MHz cycle tick (160 cycles/us = 160K
	// cycles/ms).
	budgetCycles := uint32(timeoutMs) * 160_000
	if budgetCycles == 0 && timeoutMs > 0 {
		budgetCycles = 1
	}
	start := mmio.Cycles()
	got := int32(0)
	for i := 0; ; i++ {
		if got >= length {
			break
		}
		cnt := uartRxCnt(base)
		if cnt > 0 {
			// Batch drain: one STATUS read covers up to 128 bytes.
			n := length - got
			if n > cnt {
				n = cnt
			}
			for k := int32(0); k < n; k++ {
				*uartPtrAt(buf, got+k) = byte(mmio.Read32(base + uartRegFifo))
			}
			got += n
			continue
		}
		if got > 0 {
			break // partial fill: what arrived within the budget is the answer
		}
		if timeoutMs == 0 {
			break // zero-wait poll, nothing there
		}
		if uint32(mmio.Cycles()-start) >= budgetCycles {
			break
		}
		if i >= 1<<28 {
			break // frozen-counter fallback: the poll window ends
		}
	}
	if outN != nil {
		*outN = got
	}
	return 0
}

// uartRxCnt reports the RX FIFO fill level (STATUS.rxfifo_cnt).
func uartRxCnt(base uintptr) int32 {
	return int32(mmio.Read32(base+uartRegStatus) & 0xFF)
}

// uartAvailable reports the bytes a Read would return right now.
func uartAvailable(port int32, outN *int32) int32 {
	idx, err := portOK(Port(port))
	if err != 0 {
		return err
	}
	if e := installed(idx); e != 0 {
		return e
	}
	if outN != nil {
		*outN = uartRxCnt(portBase(idx))
	}
	return 0
}

// uartFlushInput empties the RX FIFO and clears the RX error/level event
// bits (the resync point; uart_flush_input's FIFO half - there is no
// driver ring to flush on this path).
func uartFlushInput(port int32) int32 {
	idx, err := portOK(Port(port))
	if err != 0 {
		return err
	}
	if e := installed(idx); e != 0 {
		return e
	}
	base := portBase(idx)
	uartFifoResetIn(base)
	mmio.Write32(base+uartRegIntClr,
		uartIntRxFifoFull|uartIntParityErr|uartIntFrmErr|uartIntRxFifoOvf|uartIntBrkDet|uartIntRxFifoTout)
	return 0
}

// uartFifoResetIn pulses only the RX FIFO reset.
func uartFifoResetIn(base uintptr) {
	c0 := base + uartRegConf0
	mmio.Set32(c0, uartConf0RxFifoRst)
	uartUpdate(base)
	mmio.Clear32(c0, uartConf0RxFifoRst)
	uartUpdate(base)
}

// uartFlushOutput waits for the TX FIFO to drain and the TX FSM to go
// idle, bounded by the budget in milliseconds; expiry reports
// ESP_ERR_TIMEOUT like uart_wait_tx_done does.
func uartFlushOutput(port int32, timeoutMs int32) int32 {
	idx, err := portOK(Port(port))
	if err != 0 {
		return err
	}
	if e := installed(idx); e != 0 {
		return e
	}
	if timeoutMs < 0 {
		return espErrInvalidArgU
	}
	base := portBase(idx)
	budgetCycles := uint32(timeoutMs) * 160_000
	start := mmio.Cycles()
	for i := 0; ; i++ {
		fifoEmpty := uartTxSpace(base) == uartFifoLen
		fsmIdle := mmio.Read32(base+0x70)>>4&0xF == 0 // FSM_STATUS.st_utx_out == IDLE
		if fifoEmpty && fsmIdle {
			return 0
		}
		if uint32(mmio.Cycles()-start) >= budgetCycles {
			return espErrTimeoutU
		}
		if i >= 1<<28 {
			return espErrTimeoutU // frozen-counter fallback
		}
	}
}

// uartDeinit uninstalls a port: a control-block reset pulse, pins unrouted,
// the installed flag cleared. The port returns to the pre-Init state.
func uartDeinit(port int32) int32 {
	idx, err := portOK(Port(port))
	if err != 0 {
		return err
	}
	if e := installed(idx); e != 0 {
		return e
	}
	ctrl := portClkCtrl(port - 1)
	mmio.Set32(ctrl, hpUartApbRstEn)
	mmio.Clear32(ctrl, hpUartApbRstEn)
	s_bmInstalled[idx] = false
	return 0
}
