// Minimal reproducer for long-lived Go heap objects being swept on bare metal:
// ProfileTiny did not request shadow roots, so package globals and coroutine
// stack locals were invisible to the precise GC overlay.
package main

import "runtime"

type box struct {
	handle uint32
	guard  uint32
	pad    [28]uint32
}

var global *box

//go:noinline
func newBox(handle, guard uint32) *box {
	return &box{handle: handle, guard: guard}
}

func check(tag string, i int, b *box, wantHandle, wantGuard uint32) bool {
	if b == nil || b.handle != wantHandle || b.guard != wantGuard {
		if b == nil {
			println(tag, "CORRUPT at", i, "nil")
		} else {
			println(tag, "CORRUPT at", i, "handle=", b.handle, "guard=", b.guard)
		}
		return false
	}
	return true
}

func main() {
	global = newBox(0x12345678, 0xCAFEBABE)
	local := newBox(0x87654321, 0xDEADBEEF)
	println("probe: start")
	runtime.GC()
	ok := true
	for i := 0; i < 2000; i++ {
		p := make([]byte, 512)
		for j := range p {
			p[j] = 0xAA
		}
		if i%100 == 0 {
			if !check("local", i, local, 0x87654321, 0xDEADBEEF) {
				ok = false
				break
			}
			if !check("global", i, global, 0x12345678, 0xCAFEBABE) {
				ok = false
				break
			}
		}
	}
	if ok {
		// Final check after all churn.
		ok = check("local-final", 2000, local, 0x87654321, 0xDEADBEEF) &&
			check("global-final", 2000, global, 0x12345678, 0xCAFEBABE)
	}
	if ok {
		println("probe: OK")
	} else {
		println("probe: FAIL")
	}
}
