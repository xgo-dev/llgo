// PSRAM probe v3: G2 formal evidence - one 8 MiB allocation (far beyond the
// ~110 KiB SRAM GC window), written and verified with periodic progress lines
// that keep the USB CDC link active (macOS suspends idle serial links, which
// stalled earlier long-silence runs).
package main

import (
	"unsafe"
)

//go:linkname psramHeapStart C.llgo_psram_heap_start
func psramHeapStart() uintptr

//go:linkname psramHeapEnd C.llgo_psram_heap_end
func psramHeapEnd() uintptr

func fail(msg string) {
	println("FAIL " + msg)
	panic("psram probe failed")
}

func hex(v uintptr) string {
	const digits = "0123456789abcdef"
	buf := make([]byte, 8)
	for i := 0; i < 8; i++ {
		buf[7-i] = digits[(v>>(uint(i)*4))&0xf]
	}
	return string(buf)
}

func main() {
	println("=== psram probe v3: 8MiB heap growth ===")
	start := psramHeapStart()
	end := psramHeapEnd()
	if start == 0 || end <= start {
		fail("empty psram range")
	}
	println("psram heap 0x", hex(start), "..0x", hex(end))

	// One 8 MiB allocation: impossible inside the SRAM window, must come from
	// the PSRAM heap segment.
	buf := make([]byte, 8<<20)
	addr := uintptr(unsafe.Pointer(&buf[0]))
	println("buf addr=0x", hex(addr))
	if addr < 0x50000000 {
		fail("8MiB block did not land in PSRAM")
	}

	for mib := 0; mib < 8; mib++ {
		off := mib << 20
		for i := 0; i < 1<<20; i += 4096 {
			buf[off+i] = byte(mib + i)
		}
		// touch a byte at the far end of the MiB so the write pass spans it
		buf[off+(1<<20)-1] = byte(mib * 3)
		println("wrote MiB", mib)
	}
	for mib := 0; mib < 8; mib++ {
		off := mib << 20
		for i := 0; i < 1<<20; i += 4096 {
			if buf[off+i] != byte(mib+i) {
				fail("verify mismatch")
			}
		}
		if buf[off+(1<<20)-1] != byte(mib*3) {
			fail("tail byte mismatch")
		}
		println("verified MiB", mib)
	}
	println("=== G2 PASS: 8MiB live in PSRAM, no OOM ===")
}
