//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

// The register-level AHB-GDMA driver backing pkg/esp's baremetal I2S. It
// follows the setup order of the ESP-IDF DMA layer (esp_private/gdma.c +
// esp_hal_dma/gdma_hal_ahb.c): gate the bus clock, force the register
// clock on, pulse the controller reset (per-chip hook), then hand
// descriptor chains to per-channel engines. Completion is polled through
// INT_ST (the ena register acts as the poll mask), the same flags the IDF's
// GDMA ISR consumes.
//
// Both supported chips boot with no CPU cache over internal SRAM in the
// llgo baremetal layout, so descriptors and buffers in .bss are naturally
// coherent with the engine; external-memory caching, which would need
// explicit sync, is not used.
package gdma

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// hwRegs binds the register window to the volatile mmio accessors: the
// chip helpers in gdma_regs_esp32s3.go / gdma_regs_esp32s31.go take the
// window as an argument so host tests can drive them with a word map.
type hwRegs struct{}

var hwReg hwRegs

func (hwRegs) read(addr uintptr) uint32        { return mmio.Read32(addr) }
func (hwRegs) write(addr uintptr, v uint32)    { mmio.Write32(addr, v) }
func (hwRegs) set(addr uintptr, mask uint32)   { mmio.Set32(addr, mask) }
func (hwRegs) clear(addr uintptr, mask uint32) { mmio.Clear32(addr, mask) }

// Init brings the AHB-GDMA controller up once: bus clock on, register
// clock forced on, AHB master reset pulsed, and the interrupt-memory
// window preset to the whole address space (the sequence
// gdma_hal_ahb_init runs, ahb_dma_ll.h:66-141). Safe to call again.
func Init() {
	if initDone {
		return
	}
	gdmaChipInit(hwReg)
	initDone = true
}

// ConnectRX clears the channel FIFOs, binds the peripheral trigger and
// enables the descriptor-walk interrupts the polled RX path watches
// (suc_eof plus the error flags), mirroring gdma_connect + gdma_start
// setup. gdmaBase-relative register math comes from inBlk/outBlk.
func ConnectRX(ch int, peri uint32) {
	in := inBlk(ch, gdmaRegInConf0)
	mmio.Set32(in, gdmaInRst)
	mmio.Clear32(in, gdmaInRst)
	mmio.Write32(inBlk(ch, gdmaRegInPeriSel), peri&gdmaPeriSelMask)
	mmio.Write32(inIntBlk(ch, gdmaRegInIntClr), gdmaIntRxSucEOF|gdmaIntRxErrEOF|gdmaIntRxDescErr|gdmaIntRxDescEmpty|gdmaIntRxOvf|gdmaIntRxUdf)
	mmio.Write32(inIntBlk(ch, gdmaRegInIntEna), gdmaIntRxSucEOF|gdmaIntRxErrEOF|gdmaIntRxDescErr|gdmaIntRxDescEmpty|gdmaIntRxOvf|gdmaIntRxUdf)
}

// ConnectTX is ConnectRX for the OUT direction (total-eof plus error
// flags).
func ConnectTX(ch int, peri uint32) {
	out := outBlk(ch, gdmaRegOutConf0)
	mmio.Set32(out, gdmaOutRst)
	mmio.Clear32(out, gdmaOutRst)
	mmio.Set32(out, gdmaOutAutoWrback)
	mmio.Write32(outBlk(ch, gdmaRegOutPeriSel), peri&gdmaPeriSelMask)
	mmio.Write32(outIntBlk(ch, gdmaRegOutIntClr), gdmaIntTxEOF|gdmaIntTxDescErr|gdmaIntTxTotalEOF|gdmaIntTxOvf|gdmaIntTxUdf)
	mmio.Write32(outIntBlk(ch, gdmaRegOutIntEna), gdmaIntTxEOF|gdmaIntTxDescErr|gdmaIntTxTotalEOF|gdmaIntTxOvf|gdmaIntTxUdf)
}

// StartRX hands the head descriptor address to the RX engine and starts
// the descriptor FSM (per-chip: the link address register layout differs).
func StartRX(ch int, head *Desc) {
	gdmaChipStartRX(hwReg, ch, head)
}

// StartTX is StartRX for the OUT direction.
func StartTX(ch int, head *Desc) {
	gdmaChipStartTX(hwReg, ch, head)
}

// StopRX halts the RX descriptor FSM (write-to-transmit stop pulse).
func StopRX(ch int) {
	mmio.Write32(inBlk(ch, gdmaRegInLink), gdmaInLinkStop)
}

// StopTX halts the TX descriptor FSM.
func StopTX(ch int) {
	mmio.Write32(outBlk(ch, gdmaRegOutLink), gdmaOutLinkStop)
}

// ResetRX pulses the RX FIFO/FSM reset (the gdma_reset dance drivers run
// before every (re)start: conf0 rst 1 then 0) and acknowledges the RX
// interrupt block.
func ResetRX(ch int) {
	in := inBlk(ch, gdmaRegInConf0)
	mmio.Set32(in, gdmaInRst)
	mmio.Clear32(in, gdmaInRst)
	mmio.Write32(inIntBlk(ch, gdmaRegInIntClr), 0x7F)
}

// ResetTX pulses the TX FIFO/FSM reset.
func ResetTX(ch int) {
	out := outBlk(ch, gdmaRegOutConf0)
	mmio.Set32(out, gdmaOutRst)
	mmio.Clear32(out, gdmaOutRst)
	mmio.Write32(outIntBlk(ch, gdmaRegOutIntClr), 0x3F)
}

// RxSucEOF reports a completed RX buffer (suc_eof in INT_ST).
func RxSucEOF(ch int) bool {
	return mmio.Read32(inIntBlk(ch, gdmaRegInIntSt))&gdmaIntRxSucEOF != 0
}

// RxError reports any RX error interrupt bit currently latched in INT_ST:
// short EOF, descriptor error, empty descriptor, FIFO overflow or underflow.
func RxError(ch int) uint32 {
	const mask = gdmaIntRxErrEOF | gdmaIntRxDescErr | gdmaIntRxDescEmpty |
		gdmaIntRxOvf | gdmaIntRxUdf
	return mmio.Read32(inIntBlk(ch, gdmaRegInIntSt)) & mask
}

// TxTotalEOF reports the TX chain drained (total_eof in INT_ST).
func TxTotalEOF(ch int) bool {
	return mmio.Read32(outIntBlk(ch, gdmaRegOutIntSt))&gdmaIntTxTotalEOF != 0
}

// TxIdle reports the TX descriptor FSM parked (out_link park).
func TxIdle(ch int) bool {
	return mmio.Read32(outBlk(ch, gdmaRegOutLink))&gdmaOutLinkPark != 0
}

// RxIdle reports the RX descriptor FSM parked (in_link park).
func RxIdle(ch int) bool {
	return mmio.Read32(inBlk(ch, gdmaRegInLink))&gdmaInLinkPark != 0
}

// ClearTX acknowledges TX interrupt raw bits.
func ClearTX(ch int, mask uint32) {
	mmio.Write32(outIntBlk(ch, gdmaRegOutIntClr), mask)
}

// ClearRX acknowledges RX interrupt raw bits.
func ClearRX(ch int, mask uint32) {
	mmio.Write32(inIntBlk(ch, gdmaRegInIntClr), mask)
}
