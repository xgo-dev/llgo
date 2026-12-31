//go:build llgo && freestanding && !(embedded && sched_none)

package runtime

import "unsafe"

// Zero-overhead synctest stubs for freestanding targets (wasm/embedded).

var (
	rtSynctestActive  uint32
	rtSynctestHooksOn uint32
)

//go:nosplit
func rtSynctestOnNewG(gp *g) { _ = gp }

//go:nosplit
func rtSynctestOnExitG(gp *g) { _ = gp }

//go:nosplit
func rtSynctestOnMakeChan(ch unsafe.Pointer) { _ = ch }

//go:nosplit
func rtSynctestCheckChan(ch unsafe.Pointer) { _ = ch }

//go:nosplit
func rtSynctestChanBlock(ch unsafe.Pointer, gp *g, doneFlag *uint32) { _, _, _ = ch, gp, doneFlag }

//go:nosplit
func rtSynctestSelectBlock(cas0 unsafe.Pointer, ncases int, gp *g, doneFlag *uint32) {
	_, _, _, _ = cas0, ncases, gp, doneFlag
}

//go:nosplit
func rtSynctestWakeG(gp *g) { _ = gp }

//go:nosplit
func rtSynctestWakeOnly(gp *g) { _ = gp }

//go:nosplit
func rtSynctestWakeAndReady(gp *g) {
	if gp != nil {
		goready(gp)
	}
}
