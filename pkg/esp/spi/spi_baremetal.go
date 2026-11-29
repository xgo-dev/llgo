//go:build llgo && baremetal && !llgo.idf && esp32s31

// The register-level SPI master backend: no ESP-IDF, no FreeRTOS, no glue
// template. It keeps the package's public API byte for byte (spi.go) and
// implements it by driving the GPSPI2 (SPI2_HOST) registers directly, so a
// plain `llgo build -target esp32s31` program can clock a bus.
//
// The backend is chosen by build tags, not by a runtime switch: llgo.idf
// builds keep the ESP-IDF driver path (spi_idf.go) and every other build
// keeps the honest stub (spi_stub.go) - except a baremetal llgo build of the
// S31, which is the only chip this package documents (see spi.go) and the
// only one with a register table (spi_regs_esp32s31.go) behind it.
//
// # Transaction shape
//
// One transaction is one USER-phase transaction of the hardware: TX bytes
// go into the W0..W15 CPU buffer (16 words = the whole 64-byte FIFO, one
// volatile store per word), the per-transaction USER bits enable MOSI/MISO
// exactly like the IDF driver leaves them (spi_hal_setup_trans +
// spi_hal_enable_data_line, esp_hal_gpspi/spi_hal_iram.c:147,210 and
// esp_driver_spi/src/gpspi/spi_master.c:992 - doutdin only when both phases
// run, MOSI idles in a receive-only transaction), and the driver polls
// DMA_INT_RAW.trans_done. Transfers longer than one FIFO are split into
// back-to-back FIFO transactions with MISC.cs_keep_active holding CS low
// across the split (the bit IDF's SPI_TRANS_CS_KEEP_ACTIVE is built on);
// the last chunk releases CS. The wire sees one CS-selected sequence either
// way; what a listener observes between chunks is a few microseconds of
// SCLK gap, not a CS edge.
//
// # DMA
//
// The IDF path initializes the bus with a DMA channel and stages
// transactions through descriptor lists (the AXI-side GDMA). This backend
// runs the CPU-FIFO path only: 64 bytes per hardware transaction, no DMA
// descriptors, no DMA alignment rules - caller slices flow straight into
// the W registers. The DMA enables stay off; the buf/rx AFIFO reset bits
// are the CPU-path FIFO controls (spi_ll.h:428-441). A DMA path would
// reproduce the IDF >64-byte single-transaction shape; it is the recorded
// next step (pkg/esp/README.md).
//
// # Clock
//
// The divider math lives in spi_timing.go: the same two-stage tree the IDF
// driver programs (BBPLL 480 MHz source, HP_SYS_CLKRST pre-divider down to
// the 80 MHz peripheral ceiling, then the CLOCK register's integer
// divider), so Freq10MHz/Freq20MHz/Freq40MHz/Freq80MHz produce the exact
// same register values on both backends.
//
// # Bounded waits
//
// Every wait is bounded twice: by a cycle-count deadline and by an
// iteration cap that guarantees termination on a board whose cycle counter
// freezes - the same double bound the I2C backend uses. No path in this
// file spins forever.
package spi

import (
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/mmio"
)

// esp_err codes this backend returns (the values the IDF glue reports for
// the same conditions, so callers see one behaviour across backends).
const (
	espErrInvalidArgSPI   = 0x102 // ESP_ERR_INVALID_ARG
	espErrInvalidStateSPI = 0x103 // ESP_ERR_INVALID_STATE
	espErrTimeoutSPI      = 0x107 // ESP_ERR_TIMEOUT, a transaction that never completed
)

// The binding's segment values, mirrored from spi.go: the backend reports
// its own refusals through the same codes errOf maps onto the package
// sentinels (ErrNotInit / ErrBadFrequency / ErrBusy).
const (
	bmErrNotInit      = 0x7101
	bmErrBadFrequency = 0x7102
	bmErrBusy         = 0x7103
)

// Wait bounds for one FIFO transaction. The deadline is generous beyond any
// real transaction (64 bytes at 10 MHz completes in ~51 us of wall time =
// 8.2K cycles at the 160 MHz cycle tick); the iteration cap is the
// frozen-counter fallback.
const (
	spiChunkDeadlineCycles = 20_000_000 // 20 ms at 6.25 ns/tick
	spiChunkIterCap        = 1 << 20
)

// The driver state, in static storage (the family rule: no allocation, no
// handles on the Go side). The fields track what the ESP-IDF glue tracks in
// its statics (spi_glue.c): the device's config and the bus-hold state.
var (
	s_bmInit      bool
	s_bmHz        uint32
	s_bmMosi      int32
	s_bmMiso      int32
	s_bmSclk      int32
	s_bmCS        int32 // -1 = no CS line (three-wire mode)
	s_bmHeld      bool
	s_bmHeldTrans bool // a CS-pinned transaction ran while held (CS is low now)
)

// ptrAt returns the byte at p+i. Callers guard the index against the
// chunk length, so no byte outside the caller's buffer is touched.
func ptrAt(p *byte, i int32) *byte {
	return (*byte)(unsafe.Pointer(uintptr(unsafe.Pointer(p)) + uintptr(i)))
}

// init_ brings the bus up: clock tree, master defaults, CS selection, FIFO
// clear, pin routing. It programs what the IDF glue's Init reaches through
// spi_bus_initialize + spi_bus_add_device: mode 0
// (spi_ll_master_set_mode), CS slot 0 when a CS pin is given
// (spi_ll_master_select_cs), CS setup/hold at the driver defaults (0),
// full-duplex master, DMA off.
func init_(mosi, miso, sclk, cs int32, hz uint32) int32 {
	if s_bmInit {
		return espErrInvalidStateSPI
	}
	// Clock tree: source BBPLL (clk_src_sel = 2), pre-divider from the IDF
	// math, gate bits on, reset pulse. The peripheral CLOCK register is
	// written further down, after the reset pulse.
	clk := hpClkrstBase + hpClkrstGpspi2Ctrl0
	pre := spiPreDiv(hz)
	v := mmio.Read32(clk)
	v &^= hpGpspi2HsDivMask | hpGpspi2MstDivMask | 3<<4
	v |= hpGpspi2SysClkEn | hpGpspi2ApbClkEn | hpGpspi2ClkSrcBBPLL |
		hpGpspi2HsClkEn | hpGpspi2MstClkEn |
		((pre-1)&0xFF)<<uint(hpGpspi2HsDivShift) // mst div stays 0
	mmio.Write32(clk, v)
	mmio.Set32(clk, hpGpspi2RstEn)
	mmio.Clear32(clk, hpGpspi2RstEn)
	mmio.Write32(spi2Base+spiRegClock, spiClockReg(spiSourceHz/pre, hz))

	// Master init (spi_ll_master_init, spi_ll.h:262): config registers at
	// zero - user (incl. cs_setup/cs_hold and the highpart bits), USER1,
	// MS_DLEN - and the error-end conditions off. The DMA enables stay
	// clear (CPU-FIFO path).
	mmio.Write32(spi2Base+spiRegUser, 0)
	mmio.Write32(spi2Base+spiRegUser1, 0)
	mmio.Write32(spi2Base+spiRegMsDlen, 0)
	mmio.Clear32(spi2Base+spiRegDmaConf, 1<<21|1<<28|1<<29)

	// Mode 0: CPOL 0 (ck_idle_edge 0) - the reset value, set explicitly.
	// One CS line: select slot 0 (cs0_dis=0, the other five dis=1), or
	// park all six for three-wire mode (spi_ll_master_select_cs,
	// spi_ll.h:788).
	mmio.Clear32(spi2Base+spiRegMisc, spiMiscCkIdleEdge)
	if cs >= 0 {
		mmio.Clear32(spi2Base+spiRegMisc, 1)
		mmio.Set32(spi2Base+spiRegMisc, spiMiscCsAllDis&^1)
	} else {
		mmio.Set32(spi2Base+spiRegMisc, spiMiscCsAllDis)
	}

	// CPU-FIFO mode: both buffer FIFOs start cleared.
	spiFifoReset()

	// Pins: MOSI/SCLK/CS out, MISO in, all through the GPIO matrix.
	spiRouteOut(mosi, spiSigD)
	spiRouteOut(sclk, spiSigCK)
	if cs >= 0 {
		spiRouteOut(cs, spiSigCS)
	}
	spiRouteIn(miso, spiSigQ)

	s_bmHz = hz
	s_bmMosi, s_bmMiso, s_bmSclk, s_bmCS = mosi, miso, sclk, cs
	s_bmHeld = false
	s_bmHeldTrans = false
	s_bmInit = true
	return 0
}

// spiRouteOut connects one pad to one SPI output signal: pad function GPIO,
// input buffer on, pad output enabled, matrix OUT selector on the signal.
// The input buffer stays on so a later input path sees the driven level -
// the shape the gpio backend's Output direction leaves behind.
func spiRouteOut(pin int32, sig uint32) {
	mux := spiIoMuxBase + uintptr(pin)*4
	mmio.Clear32(mux, spiIoMuxMcuSel)
	mmio.Set32(mux, spiIoMuxFuncGPIO<<12|spiIoMuxFunIE)
	mmio.Write32(spiGpioBase+spiGpioOutSel+uintptr(pin)*4, sig&spiOutSelMask)
	mmio.Write32(spiGpioBase+spiGpioEnW1TS, 1<<uint(pin))
}

// spiRouteIn connects one pad to one SPI input signal: pad function GPIO,
// input buffer on, no output enable, matrix IN selector on the pad.
func spiRouteIn(pin int32, sig uint32) {
	mux := spiIoMuxBase + uintptr(pin)*4
	mmio.Clear32(mux, spiIoMuxMcuSel)
	mmio.Set32(mux, spiIoMuxFuncGPIO<<12|spiIoMuxFunIE)
	mmio.Write32(spiGpioBase+spiGpioInSel+uintptr(sig)*4,
		uint32(pin)&spiInSelMask|spiSigInSelB)
}

// spiUnroute disconnects one pad again: output enable off, the matrix OUT
// selector back to its reset value (256 = the pad's own GPIO output,
// gpio_reg.h:15804 default), the signal's IN selector back to its
// unconnected reset value (128, gpio_reg.h:6327 default). Best-effort: the
// pad function and input buffer keep their GPIO shape, exactly like the
// gpio backend leaves a pin it last made an output.
func spiUnroute(pin int32, sig uint32, in bool) {
	mmio.Write32(spiGpioBase+spiGpioEnW1TC, 1<<uint(pin))
	mmio.Write32(spiGpioBase+spiGpioOutSel+uintptr(pin)*4, 0x100)
	if in {
		mmio.Write32(spiGpioBase+spiGpioInSel+uintptr(sig)*4, 0x80)
	}
}

// spiFifoReset pulses both CPU-side FIFO resets (spi_ll_cpu_tx_fifo_reset /
// spi_ll_cpu_rx_fifo_reset, spi_ll.h:428-441).
func spiFifoReset() {
	c := spi2Base + spiRegDmaConf
	mmio.Set32(c, spiDmaConfBufAfiforst)
	mmio.Clear32(c, spiDmaConfBufAfiforst)
	mmio.Set32(c, spiDmaConfRxAfiforst)
	mmio.Clear32(c, spiDmaConfRxAfiforst)
}

// setFrequency reprograms the clock tree in place. The IDF path removes and
// re-adds the device because its clock lives in the driver's device object;
// the hardware's clock lives in CLOCK + GPSPI2_CTRL0, so the same effect is
// two register writes. The frequency and ErrBusy guards ran in spi.go.
func setFrequency(hz uint32) int32 {
	if !s_bmInit {
		return bmErrNotInit
	}
	clk := hpClkrstBase + hpClkrstGpspi2Ctrl0
	pre := spiPreDiv(hz)
	v := mmio.Read32(clk)
	v &^= hpGpspi2HsDivMask
	v |= ((pre - 1) & 0xFF) << uint(hpGpspi2HsDivShift)
	mmio.Write32(clk, v)
	mmio.Write32(spi2Base+spiRegClock, spiClockReg(spiSourceHz/pre, hz))
	s_bmHz = hz
	return 0
}

// transfer runs one full-duplex transaction of n = max(txLen, rxLen) bytes
// (or one direction alone when the other length is zero), splitting at the
// 64-byte FIFO and holding CS across the split. This is the raw boundary
// the shared Transfer wrapper calls; the zero-pad of a short tx and the rx
// word-rounding staging already happened there.
func transfer(tx *byte, txLen int32, rx *byte, rxLen int32) int32 {
	if !s_bmInit {
		return bmErrNotInit
	}
	return spiSequence(tx, txLen, rx, rxLen)
}

// write is one MOSI-only transaction (MISO phase disabled).
func write(tx *byte, txLen int32) int32 {
	if !s_bmInit {
		return bmErrNotInit
	}
	return spiSequence(tx, txLen, nil, 0)
}

// writeRead is the register-read sequence: the tx bytes clocked out, then
// the rx bytes received with the MOSI phase idle - two transactions, CS
// deasserting between them unless the bus is held (the shape spi_glue.c's
// llgo_spi_write_read and the IDF path run).
func writeRead(tx *byte, txLen int32, rx *byte, rxLen int32) int32 {
	if !s_bmInit {
		return bmErrNotInit
	}
	if txLen > 0 {
		if e := spiSequence(tx, txLen, nil, 0); e != 0 {
			return e
		}
	}
	if rxLen > 0 {
		if e := spiSequence(nil, 0, rx, rxLen); e != 0 {
			return e
		}
	}
	return 0
}

// actualFreq echoes the configured rate's real divider output in kHz (the
// four accepted rates are exact; see spi_timing.go).
func actualFreq(outKHz *int32) int32 {
	if !s_bmInit {
		return bmErrNotInit
	}
	if outKHz == nil {
		return espErrInvalidArgSPI
	}
	*outKHz = spiActualFreqKHz(s_bmHz)
	return 0
}

// acquireBus takes the bus-hold state. Under llgo's single-task cooperative
// scheduler the lock is uncontended (the IDF glue's portMAX_DELAY wait
// returns immediately for the same reason), so this records the hold
// without any wait at all.
func acquireBus() int32 {
	if !s_bmInit {
		return bmErrNotInit
	}
	if s_bmHeld {
		return bmErrBusy
	}
	s_bmHeld = true
	s_bmHeldTrans = false
	return 0
}

// releaseBus ends the hold: if any CS-pinned transaction ran, one
// zero-phase transaction drops CS (the "no data phases, CS deasserts at the
// end" shape spi_glue.c uses), then the hold clears.
func releaseBus() int32 {
	if !s_bmInit {
		return bmErrNotInit
	}
	if !s_bmHeld {
		return bmErrBusy
	}
	if s_bmHeldTrans {
		if e := spiSequence(nil, 0, nil, 0); e != 0 {
			return e
		}
	}
	s_bmHeld = false
	s_bmHeldTrans = false
	return 0
}

// deinit tears the bus down: a peripheral reset pulse puts every GPSPI2
// register back at its reset value, the four pins lose their matrix
// connections and pad output enables, and the package is back at the
// pre-Init state. Deinit while held was refused in spi.go.
func deinit() int32 {
	if !s_bmInit {
		return bmErrNotInit
	}
	clk := hpClkrstBase + hpClkrstGpspi2Ctrl0
	mmio.Set32(clk, hpGpspi2RstEn)
	mmio.Clear32(clk, hpGpspi2RstEn)
	spiUnroute(s_bmMosi, spiSigD, false)
	spiUnroute(s_bmSclk, spiSigCK, false)
	spiUnroute(s_bmMiso, spiSigQ, true)
	if s_bmCS >= 0 {
		spiUnroute(s_bmCS, spiSigCS, false)
	}
	s_bmInit = false
	s_bmHz = 0
	s_bmMosi, s_bmMiso, s_bmSclk, s_bmCS = 0, 0, 0, -1
	s_bmHeld = false
	s_bmHeldTrans = false
	return 0
}

// spiSequence runs the transaction program for one logical transaction,
// split at the FIFO into CS-holding chunks. A zero-length transaction (the
// ReleaseBus drop-CS shape) runs exactly one zero-phase chunk.
func spiSequence(tx *byte, txLen int32, rx *byte, rxLen int32) int32 {
	s_bmHeldTrans = s_bmHeldTrans || s_bmHeld
	tpos, rpos := int32(0), int32(0)
	for {
		tchunk := txLen - tpos
		if tchunk > spiFifoBytes {
			tchunk = spiFifoBytes
		}
		rchunk := rxLen - rpos
		if rchunk > spiFifoBytes {
			rchunk = spiFifoBytes
		}
		more := tpos+tchunk < txLen || rpos+rchunk < rxLen
		// CS stays low from the first chunk on while the bus is held, or
		// while another chunk follows; the final chunk releases it.
		keep := s_bmHeld || more
		var txp, rxp *byte
		if tchunk > 0 && tx != nil {
			txp = ptrAt(tx, tpos)
		}
		if rchunk > 0 && rx != nil {
			rxp = ptrAt(rx, rpos)
		}
		if e := spiChunk(txp, tchunk, rxp, rchunk, keep); e != 0 {
			return e
		}
		tpos += tchunk
		rpos += rchunk
		if !more {
			return 0
		}
	}
}

// spiChunk programs and runs one hardware transaction of up to 64 bytes.
// keepCS drives MISC.cs_keep_active: set while the sequence must hold CS
// low into the next chunk, clear on the last one so CS deasserts.
func spiChunk(tx *byte, txLen int32, rx *byte, rxLen int32, keepCS bool) int32 {
	// Per-transaction USER bits, written as one image (the backend owns
	// every bit of the register): doutdin only when both phases run,
	// MOSI/MISO enables per phase - the field values spi_hal_setup_trans
	// and spi_hal_enable_data_line leave behind (spi_hal_iram.c:210-213,
	// spi_master.c:992). Mode 0 keeps ck_out_edge at 0.
	var user uint32
	if txLen > 0 && rxLen > 0 {
		user |= spiUserDoutdin
	}
	if txLen > 0 {
		user |= spiUserMosi
	}
	if rxLen > 0 {
		user |= spiUserMiso
	}
	mmio.Write32(spi2Base+spiRegUser, user)
	// cs_setup / cs_hold stay at the master-init defaults (0).
	mmio.Write32(spi2Base+spiRegUser1, 0)
	// MS_DLEN: a full-duplex device clocks tx_bitlen on both lines (the
	// miso length follows tx - spi_hal_iram.c:216-220); a one-direction
	// transaction gets its own length; a zero-phase transaction leaves
	// MS_DLEN alone with both phase enables clear (nothing is clocked).
	switch {
	case txLen > 0:
		mmio.Write32(spi2Base+spiRegMsDlen, uint32(txLen*8-1))
	case rxLen > 0:
		mmio.Write32(spi2Base+spiRegMsDlen, uint32(rxLen*8-1))
	}
	// CS hold across the sequence.
	if keepCS {
		mmio.Set32(spi2Base+spiRegMisc, spiMiscCsKeepActive)
	} else {
		mmio.Clear32(spi2Base+spiRegMisc, spiMiscCsKeepActive)
	}

	// Load the TX FIFO: one volatile store per word, zeros past the
	// payload (spi_ll_write_buffer's word loop with the zero-fill made
	// explicit, so no byte outside the caller's buffer is read).
	if txLen > 0 {
		words := (txLen + 3) / 4
		for w := int32(0); w < words; w++ {
			var word uint32
			for i := int32(0); i < 4; i++ {
				if off := w*4 + i; off < txLen {
					word |= uint32(*ptrAt(tx, off)) << uint(8*i)
				}
			}
			mmio.Write32(spi2Base+spiRegW0+uintptr(w)*4, word)
		}
	}

	// Clear the completion flag, apply the config, start (spi_hal_user_start,
	// spi_hal_iram.c:249: apply_config then user_start). The update bit is
	// self-clearing hardware handshake; the poll is bounded so a stuck
	// model cannot hang the driver - the trans_done wait below is the real
	// gate.
	mmio.Write32(spi2Base+spiRegIntClr, spiIntTransDone)
	mmio.Set32(spi2Base+spiRegCmd, spiCmdUpdate)
	for i := 0; i < 1024; i++ {
		if mmio.Read32(spi2Base+spiRegCmd)&spiCmdUpdate == 0 {
			break
		}
	}
	mmio.Set32(spi2Base+spiRegCmd, spiCmdUsr)

	// Wait for trans_done, bounded twice: the cycle deadline trips on a
	// working counter, the iteration cap on a frozen one.
	start := mmio.Cycles()
	for i := 0; i < spiChunkIterCap; i++ {
		if mmio.Read32(spi2Base+spiRegIntRaw)&spiIntTransDone != 0 {
			goto done
		}
		if uint32(mmio.Cycles()-start) >= spiChunkDeadlineCycles {
			return espErrTimeoutSPI
		}
	}
	return espErrTimeoutSPI

done:
	// Drain the RX FIFO: one volatile load per word, bytes stored only
	// inside the caller's buffer (the hardware writes the whole dlen into
	// W0..; anything past rxLen belongs to the buffer registers, never to
	// a caller byte).
	if rxLen > 0 {
		words := (rxLen + 3) / 4
		for w := int32(0); w < words; w++ {
			word := mmio.Read32(spi2Base + spiRegW0 + uintptr(w)*4)
			for i := int32(0); i < 4; i++ {
				if off := w*4 + i; off < rxLen {
					*ptrAt(rx, off) = byte(word >> uint(8*i))
				}
			}
		}
	}
	return 0
}
