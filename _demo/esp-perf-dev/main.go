package main

// llgo baremetal performance bench — mirrors artifacts/perf/PROTOCOL.md.
// C side must mirror the exact ops below so checksums cross-verify.
// Output: one "BENCH <name> iters=<n> cycles=<c> checksum=<x>" line per bench.

import (
	"strconv"
	_ "unsafe"
)

//go:linkname rdcycle C.benchCycles
func rdcycle() uint64

const K1 = 0x9e3779b9

func aluBench() (uint64, uint32) {
	const iters = 4096
	x := uint32(K1)
	c0 := rdcycle()
	for i := 0; i < iters; i++ {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		x += K1
	}
	return rdcycle() - c0, x
}

func div64Bench() (uint64, uint64) {
	const iters = 1024
	var acc uint64
	v := int64(123456789)
	c0 := rdcycle()
	for i := 0; i < iters; i++ {
		acc += uint64(v/1000000007) + uint64(v%998244353)
		v = v*31 + 7
	}
	return rdcycle() - c0, acc
}

func floatBench() (uint64, float32) {
	const iters = 4096
	f := float32(1.0)
	c0 := rdcycle()
	for i := 0; i < iters; i++ {
		f = f*1.0000001 + 0.0000001
	}
	return rdcycle() - c0, f
}

func sqrtdBench() (uint64, float64) {
	const iters = 512
	g := 2.0
	c0 := rdcycle()
	for i := 0; i < iters; i++ {
		g += 0.001
		g = g - (g*g-6.0)/(2.0*g) // newton; double is soft on RV32 both sides
	}
	return rdcycle() - c0, g
}

//go:noinline
func digitsum(v uint32) uint32 {
	s := uint32(0)
	for v > 0 {
		s += v % 10
		v /= 10
	}
	return s
}

func strconvBench() (uint64, uint32) {
	const iters = 512
	buf := make([]byte, 0, 32)
	sum := uint32(0)
	v := uint32(123456789)
	c0 := rdcycle()
	for i := 0; i < iters; i++ {
		buf = strconv.AppendUint(buf[:0], uint64(v), 10)
		for _, ch := range buf {
			sum += uint32(ch) - '0'
		}
		v = v*1103515245 + 12345
	}
	return rdcycle() - c0, sum
}

//go:noinline
func copySlice(dst, src []byte) {
	copy(dst, src)
}

func memmoveBench() (uint64, uint32) {
	const iters = 512
	a := make([]byte, 1024)
	b := make([]byte, 1024)
	for i := range a {
		a[i] = byte(i)
	}
	c0 := rdcycle()
	for i := 0; i < iters; i++ {
		copySlice(b, a)
		copySlice(a, b)
	}
	return rdcycle() - c0, uint32(a[7]) + uint32(b[9])
}

type adder interface {
	step(x uint32) uint32
}

type impA struct{}
type impB struct{}

//go:noinline
func (impA) step(x uint32) uint32 { return x*1664525 + 1013904223 }

//go:noinline
func (impB) step(x uint32) uint32 { return x ^ (x >> 5) }

//go:noinline
func makeImpls() []adder {
	return []adder{impA{}, impB{}, impA{}, impB{}}
}

func callindBench() (uint64, uint32) {
	const iters = 4096
	impls := makeImpls()
	x := uint32(7)
	c0 := rdcycle()
	for i := 0; i < iters; i++ {
		x = impls[i&3].step(x)
	}
	return rdcycle() - c0, x
}

func gorchBench() (uint64, uint64) {
	ch := make(chan uint32)
	done := make(chan uint32)
	go func() {
		var s uint32
		for i := 0; i < 64; i++ {
			v := <-ch
			s += v
		}
		done <- s
	}()
	c0 := rdcycle()
	for i := 0; i < 64; i++ {
		ch <- uint32(i)
	}
	s := <-done
	var wgSum uint64
	ch2 := make(chan uint32)
	spawn0 := rdcycle()
	for i := 0; i < 8; i++ {
		go func(v uint32) { ch2 <- v }(uint32(i))
	}
	spawned := rdcycle() - spawn0
	for i := 0; i < 8; i++ {
		wgSum += uint64(<-ch2)
	}
	return rdcycle() - c0 + spawned, uint64(s) + wgSum
}

type node struct {
	v    uint32
	pad  [12]byte
	next *node
}

func allocBench() (uint64, uint32) {
	const iters = 512
	sum := uint32(0)
	c0 := rdcycle()
	for i := 0; i < iters; i++ {
		n := &node{v: uint32(i), pad: [12]byte{}}
		sum += n.v
		n.next = n // self-ref, drop whole chain every 64
		if i%64 == 63 {
			_ = n.next
			n = nil
		}
	}
	return rdcycle() - c0, sum
}

func main() {
	startup := rdcycle()
	println("BENCH startup iters=0 cycles=", int(startup))

	c, x := aluBench()
	println("BENCH alu iters=4096 cycles=", int(c), " checksum=", int(x))

	c, x64 := div64Bench()
	println("BENCH div64 iters=1024 cycles=", int(c), " checksum=", int(x64))

	c, f := floatBench()
	println("BENCH float iters=4096 cycles=", int(c), " checksum=", int(f))

	c, g := sqrtdBench()
	println("BENCH sqrtd iters=512 cycles=", int(c), " checksum=", int(g))

	c, s := strconvBench()
	println("BENCH strconv iters=512 cycles=", int(c), " checksum=", int(s))

	c, m := memmoveBench()
	println("BENCH memmove iters=512 cycles=", int(c), " checksum=", int(m))

	c, ci := callindBench()
	println("BENCH callind iters=4096 cycles=", int(c), " checksum=", int(ci))

	c, gc := gorchBench()
	println("BENCH gorch iters=72 cycles=", int(c), " checksum=", int(gc))

	c, ac := allocBench()
	println("BENCH alloc iters=512 cycles=", int(c), " checksum=", int(ac))

	c, pi := pi1000Bench()
	println("BENCH pi1000 iters=1000 cycles=", int(c), " checksum=", int(pi))
	println("BENCH end")
}

// pi1000: Rabinowitz-Wagon/Dik-Winter spigot, 1000 digits (c0=3500, 14-digit
// chunks, denominators 2b-1, f init 2000, base 10000). int64 lanes both sides
// (C uses long long). checksum = digit sum.
func pi1000Bench() (uint64, uint64) {
	const C = 3500
	a := make([]int64, C+1)
	for b := 1; b <= C; b++ {
		a[b] = 2000
	}
	sum := int64(0)
	e := int64(0)
	d := int64(0)
	c := int64(C)
	c0 := rdcycle()
	for ; c > 0; c -= 14 {
		d = 0
		for b := c; b > 0; b-- {
			d = d*b + a[b]*10000
			a[b] = d % (b + b - 1)
			d = d / (b + b - 1)
		}
		// chunk = e + d/10000: 4 digits per 14-digit chunk (leading zeros
		// included; first chunk is 0003). Verified on host: 1000 digits,
		// 3.14159265358979..., digit sum 4470.
		chunk := e + d/10000
		for k := 0; k < 4; k++ {
			sum += chunk % 10
			chunk /= 10
		}
		e = d % 10000
	}
	return rdcycle() - c0, uint64(sum)
}
