package main

import (
	"crypto/rand"
	_ "unsafe"

	_ "github.com/xgo-dev/llgo/pkg/esp/internal/radio"
)

//go:linkname sarBegin C.espradio_entropy_sar_begin
func sarBegin() int32

//go:linkname sarEnd C.espradio_entropy_sar_end
func sarEnd()

func fnv(b []byte) uint32 {
	h := uint32(2166136261)
	for _, v := range b {
		h ^= uint32(v)
		h *= 16777619
	}
	return h
}

func main() {
	println("rand: start")
	if sarBegin() != 0 {
		println("rand: sar begin failed")
		return
	}
	var b [32]byte
	n, err := rand.Read(b[:])
	sarEnd()
	if err != nil {
		println("rand: read failed:", err.Error())
		return
	}
	if n != len(b) {
		println("rand: short read", n)
		return
	}
	println("rand: OK bytes", n, "fnv", fnv(b[:]))
}
