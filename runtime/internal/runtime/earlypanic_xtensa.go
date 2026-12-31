//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && xtensa && esp32s3

package runtime

import "unsafe"

// earlyPanicLLGoFiles links the Xtensa early-console writer and the
// exception-vector fault entry into every S3 binary (via the runtime core's
// LLGoFiles chain), mirroring fiberLLGoFiles.
const earlyPanicLLGoFiles = "; _wrap/earlypanic_xtensa.c"

// earlyFlush is a no-op on Xtensa: the polled console writer (esp_usb_push
// in targets/device/esp/esp32s3.c) ends every call with a wr_done packet
// flush, so nothing is left sitting in the USB-Serial/JTAG FIFO between
// report fragments.
func earlyFlush() {}

// Text bounds for the ESP32-S3: code lives either in the Xtensa IRAM window
// (call_start_cpu0, the exception vectors, .iram helpers such as the idle
// handler) or in the flash XIP window .text. Return addresses in both
// windows carry the call-window size in their top two bits, so the scan
// masks them off and restores the S3 code-space top bits (bit 30).
//
//go:linkname earlyIramLo C.IRAM_START
var earlyIramLo [0]byte

//go:linkname earlyIramHi C._iram_end
var earlyIramHi [0]byte

//go:linkname earlyIromLo C._irom_start
var earlyIromLo [0]byte

//go:linkname earlyIromHi C._irom_end
var earlyIromHi [0]byte

// earlyNormalizePC reconstructs the return PC from a stack word. The Xtensa
// windowed ABI stores a0 with the two most-significant bits replaced by the
// call-window increment (call0/4/8/12 -> 0..3), which overlaps the S3 code
// address top bits (IRAM 0x4037xxxx and IROM 0x42xxxxxx are both 0x40000000
// based). Masking the window bits and restoring bit 30 recovers the PC for
// every call width; a plain address already in 0x40000000..0x7fffffff
// round-trips unchanged.
func earlyNormalizePC(w uintptr) uintptr { return (w & 0x3fffffff) | 0x40000000 }

func earlyInText(pc uintptr) bool {
	iramLo := uintptr(unsafe.Pointer(&earlyIramLo))
	iramHi := uintptr(unsafe.Pointer(&earlyIramHi))
	if pc >= iramLo+3 && pc < iramHi {
		return true
	}
	iromLo := uintptr(unsafe.Pointer(&earlyIromLo))
	iromHi := uintptr(unsafe.Pointer(&earlyIromHi))
	// Leave room for the three bytes read below (pc-3..pc-1).
	return pc >= iromLo+3 && pc < iromHi
}

// earlyIsCallSite reports whether pc sits right after an Xtensa call:
//
//   - CALL0/4/8/12 are 3-byte instructions encoded 0bAA_nn_0101, where nn
//     selects call0/4/8/12 and the remaining bits hold the call offset.
//   - CALLX0/4/8/12 are 3-byte instructions encoded [0b11_nn_00, 0x0r, 0],
//     where nn selects call0/4/8/12 and r is the target register. Go's
//     indirect calls are l32r + callx8, so the callx pattern catches them
//     directly.
//
// The S3 flash XIP window accepts only 32-bit aligned data loads (a byte
// load from IROM raises LoadStoreError), so the three bytes are extracted
// from aligned 32-bit words covering pc-3..pc-1.
//
// raw is the stack word the PC came from: its top two bits hold the call
// width (call0/4/8/12 -> 0..3). Requiring them to match the callinc field
// of the instruction rejects plain code pointers that happen to sit on the
// stack at a function entry whose preceding literal bytes look like a call.
func earlyIsCallSite(pc, raw uintptr) bool {
	addr := pc - 3
	base := addr &^ 3
	w0 := *(*uint32)(unsafe.Pointer(base))
	word := func(i uintptr) byte {
		a := addr + i
		if a < base+4 {
			return byte(w0 >> (8 * (a - base)))
		}
		w1 := *(*uint32)(unsafe.Pointer(base + 4))
		return byte(w1 >> (8 * (a - base - 4)))
	}
	callinc := raw >> 30
	b0 := word(0)
	if b0&0x0f == 0x05 { // CALL0/4/8/12: 0bAA_nn_0101
		return uintptr((b0>>4)&3) == callinc
	}
	if b0&0xcf == 0xc0 { // CALLX0/4/8/12: 0b11_nn_0000, 0x0r, 0
		if word(1)&0xf0 == 0 && word(2) == 0 {
			return uintptr((b0>>4)&3) == callinc
		}
	}
	return false
}

// captureRecord mirrors struct llgo_early_xtensa_capture in
// _wrap/earlypanic_xtensa.c; the exception-entry assembly fills it.
type captureRecord struct {
	exccause uint32
	excvaddr uint32
	epc1     uint32
	ps       uint32
	sp       uint32
}

//export llgoEarlyFaultReport
func llgoEarlyFaultReport(cap unsafe.Pointer) unsafe.Pointer {
	rec := (*captureRecord)(cap)
	if rec != nil && !earlyReporting {
		earlyReporting = true
		earlyPuts("llgo fault: exccause=")
		earlyPutHex(uintptr(rec.exccause))
		earlyPuts(" excvaddr=")
		earlyPutHex(uintptr(rec.excvaddr))
		earlyPuts(" epc1=")
		earlyPutHex(uintptr(rec.epc1))
		earlyPuts(" ps=")
		earlyPutHex(uintptr(rec.ps))
		earlyPuts(" sp=")
		earlyPutHex(uintptr(rec.sp))
		earlyPuts("\n")
		earlyReportChain(uintptr(rec.sp))
		earlyReporting = false
	}
	return nil
}
