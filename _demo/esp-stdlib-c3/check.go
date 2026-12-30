// Shared helpers for both build variants of the demo: the default build
// runs the pure-stdlib checks, the `net` build runs WiFi + stdlib net
// (the two halves do not fit one image's SRAM together on the C3).
package main

import "runtime"

var passN, failN int

func check(name string, ok bool, detail string) {
	if ok {
		passN++
		println("STDLIB", name, "PASS:", detail)
	} else {
		failN++
		println("STDLIB", name, "FAIL:", detail)
	}
}

func summary() {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	println("STDLIB SUMMARY pass=", passN, "fail=", failN, "heap.alloc=", int(ms.Alloc), "heap.sys=", int(ms.Sys))
	println("=== stdlib probe done ===")
}
