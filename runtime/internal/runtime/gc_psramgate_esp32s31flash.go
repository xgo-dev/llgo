//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32s31.flash

// C-callable PSRAM segment gate for the one target whose collector grows
// into external RAM. Radio scan windows silently fault PSRAM loads (see
// tinygogc.PsramSegmentBlocked), so radio-bearing sessions can close the
// growth segment through these exports; other targets never grow there
// and get the no-op pair in gc_psramgate_other.go.
package runtime

import "github.com/xgo-dev/llgo/runtime/internal/runtime/tinygogc"

//export llgo_gc_psram_block
func llgo_gc_psram_block() {
	tinygogc.BlockPsramSegment()
}

//export llgo_gc_psram_allow
func llgo_gc_psram_allow() {
	tinygogc.AllowPsramSegment()
}
