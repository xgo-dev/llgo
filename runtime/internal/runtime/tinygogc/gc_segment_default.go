//go:build ((baremetal && !nogc) || (wasm && llgo.wasm.gc.linear)) && (!llgo || !wasip1 || !wasm || !llgo.wasi_threads || !llgo.wasm.gc.linear) && !esp32s31.flash && !esp32s3.psram && !esp32c3flash

package tinygogc

const segmentedHeap = false
const maxHeapSegments = 1

func newHeapSegment(minimum uintptr) (uintptr, uintptr) { return 0, 0 }
