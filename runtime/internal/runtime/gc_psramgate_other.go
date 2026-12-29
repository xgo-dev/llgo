//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && !esp32s31.flash

package runtime

// The heap never grows into external RAM on these targets (see
// gc_psramgate_esp32s31flash.go); the exports stay present so C callers
// build unchanged, with nothing to close.
//
//export llgo_gc_psram_block
func llgo_gc_psram_block() {}

//export llgo_gc_psram_allow
func llgo_gc_psram_allow() {}
