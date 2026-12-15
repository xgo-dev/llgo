// DCACHE-over-PSRAM semantics lab: which cache operation sequence preserves
// dirty PSRAM data on the S31. Results drive the flash driver's cache
// discipline.
//
// Build:
//
//	llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
package main

import "unsafe"

//go:linkname labSet C.llgo_cache_lab_set
func labSet(buf uintptr, words uint32)

//go:linkname labCase C.llgo_cache_lab_case
func labCase(c int32, salt uint32) int32

const blockBytes = 512 * 1024 // exceeds the SRAM window: forces the PSRAM segment

func main() {
	println("=== cache semantics lab ===")
	buf := make([]byte, blockBytes)
	addr := uintptr(unsafe.Pointer(&buf[0]))
	println("block at 0x", hex(addr), " words=", blockBytes/4)
	if addr < 0x50000000 {
		println("LAB-FAIL: block not in PSRAM")
		return
	}
	labSet(addr, blockBytes/4)

	names := [7]string{
		"control",
		"wb(DC)+suspend",
		"wb(DC+IC0)+suspend",
		"suspend only",
		"inv-all",
		"wb(DC)+inv-all",
		"wb-inv-all(DC)",
	}
	for c := int32(0); c < 7; c++ {
		r := labCase(c, uint32(c)*7+1)
		if r == -1 {
			println("case", c, names[c], ": PRESERVED")
		} else if r >= 0x10000 {
			println("case", c, names[c], ": ROM rc!=0 rc=0x", hex(uintptr(uint32(r))))
		} else {
			println("case", c, names[c], ": LOST at word", int(r-1))
		}
	}
	println("=== lab done ===")
}

func hex(v uintptr) string {
	const digits = "0123456789abcdef"
	buf := make([]byte, 8)
	for i := 0; i < 8; i++ {
		buf[7-i] = digits[(v>>(uint(i)*4))&0xf]
	}
	return string(buf)
}
