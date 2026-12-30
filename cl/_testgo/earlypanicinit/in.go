// Early-panic diagnostic fixture for the ESP baremetal targets: a nil
// dereference during package init must still produce the runtime's early
// banner ("llgo panic: ..." plus the scanned pc chain) even though stdio
// has not been set up yet, and then park the core for JTAG attach.
//
// No expect.txt: the banner carries build-specific PCs, so the assertion
// lives in cl/embed_earlypanic_test.go, which boots this fixture under
// esp-emu and scans for the banner markers. Hosted and the emu auto-walk
// treat a fixture without expect.txt as run-less (IR checks only).

package main

const LLGoFiles = "shim.c"

func init() {
	var p *int
	_ = *p
}

func main() {
	println("unreachable")
}
