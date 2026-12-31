//go:build llgo && baremetal && tinygo.riscv32 && esp && !nogc

package runtime

import "unsafe"

// earlyPanicLLGoFiles links the early-console C helpers into every binary
// (via the runtime core's LLGoFiles chain), mirroring fiberLLGoFiles.
const earlyPanicLLGoFiles = "; _wrap/earlypanic_riscv32.c"

//go:linkname earlyTrapInstall C.llgo_early_trap_install
func earlyTrapInstall()

// Text bounds from the ESP linker scripts (targets/esp32*.app.elf.ld):
// _start anchors the first byte of .text and _etext is its PROVIDE'd end.
// Read-only data lives above _etext, so the range test also rejects rodata
// pointers that happen to sit on the stack.
//
//go:linkname earlyTextLo C._start
var earlyTextLo [0]byte

//go:linkname earlyTextHi C._etext
var earlyTextHi [0]byte

func init() {
	// The device files install their trap in .init_array, which always runs
	// before Go code; installing here chains behind them while still being
	// ahead of every package init and the main fiber.
	earlyTrapInstall()
}

// earlyFlush pushes a USB-Serial/JTAG packet out (EP1_CONF.wr_done) on the
// targets whose console is that FIFO; the C writer decides from the
// linker-provided console layout, so it also works before Go init runs.
//
//go:linkname earlyFlush C.llgo_early_flush
func earlyFlush()

// earlyNormalizePC returns the RISC-V return address unchanged: the call
// instruction stores the exact next PC.
func earlyNormalizePC(w uintptr) uintptr { return w }

func earlyInText(pc uintptr) bool {
	lo := uintptr(unsafe.Pointer(&earlyTextLo))
	hi := uintptr(unsafe.Pointer(&earlyTextHi))
	// Leave room for the two instruction reads below (pc-4 / pc-2).
	return pc >= lo+4 && pc < hi
}

// earlyIsCallSite reports whether pc sits right after a call: the 4-byte
// jal/jalr opcodes at pc-4 or a compressed c.jr/c.jalr halfword at pc-2.
// Text is always mapped, so the instruction reads cannot fault. RISC-V
// stores the bare return PC, so raw is not needed.
//
// The code is rv32imc, so a return address can be only 2-byte aligned and
// pc-4 is then not a 4-byte-aligned address; the 32-bit instruction is read
// as two 16-bit halfwords (pc-4 and pc-2 are always 2-byte aligned) and
// combined, which avoids a misaligned word load on cores that trap on it.
func earlyIsCallSite(pc, _ uintptr) bool {
	lo := uint32(*(*uint16)(unsafe.Pointer(pc - 4)))
	hi := uint32(*(*uint16)(unsafe.Pointer(pc - 2)))
	w := lo | hi<<16
	if w&0x7f == 0x67 || w&0x7f == 0x6f {
		return true
	}
	return uint16(hi)&0xe003 == 0x8002
}

// captureRecord mirrors struct llgo_early_fault_capture in
// _wrap/earlypanic_riscv32.c; the naked trap handler fills it.
type captureRecord struct {
	mepc   uint32
	mcause uint32
	mtval  uint32
	s0     uint32
	sp     uint32
}

//export llgoEarlyFaultReport
func llgoEarlyFaultReport(cap unsafe.Pointer) unsafe.Pointer {
	rec := (*captureRecord)(cap)
	if rec != nil && !earlyReporting {
		earlyReporting = true
		earlyPuts("llgo fault: mcause=")
		earlyPutHex(uintptr(rec.mcause))
		earlyPuts(" mepc=")
		earlyPutHex(uintptr(rec.mepc))
		earlyPuts(" mtval=")
		earlyPutHex(uintptr(rec.mtval))
		earlyPuts(" s0=")
		earlyPutHex(uintptr(rec.s0))
		earlyPuts(" sp=")
		earlyPutHex(uintptr(rec.sp))
		earlyPuts("\n")
		earlyReportChain(uintptr(rec.sp))
		earlyReporting = false
	}
	return nil
}
