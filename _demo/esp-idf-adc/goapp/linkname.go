// pull //go:linkname 声明集中在本文件：直连 C glue / IDF 符号，llgo.idf 构建
// 时由 ESP-IDF 链接环境解析。标准 Go 要求 //go:linkname 只能出现在 import 了
// "unsafe" 的文件里，故本文件显式 import；宿主构建时这些符号由 hosted.go 的
// 同名 push 桩供给。
package main

import _ "unsafe" // pull //go:linkname declarations live here; see file comment

// vTaskDelay yields the CPU for ticks: the pacing between the probe's
// sections, letting the console drain. On a host build the stub makes it a
// no-op.
//
//go:linkname vTaskDelay C.vTaskDelay
func vTaskDelay(ticks uint32)

// benchCycles reads the RISC-V cycle CSR through the demo glue - the
// [bench] timebase, one unit with the baremetal backends' tick source.
//
//go:linkname benchCycles C.llgo_bench_cycles
func benchCycles() uint32
