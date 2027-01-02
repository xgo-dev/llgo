//go:build llgo && baremetal && esp32s31

package bluedroid

import (
	"sync"

	_ "github.com/xgo-dev/llgo/pkg/esp/core1" // core-1 boot owner called from _wrap/cpu1.c
	_ "github.com/xgo-dev/llgo/pkg/esp/nvs"   // strong NVS exports for Bluedroid config/bond storage
	_ "unsafe"
)

// Baremetal ESP32-S31 BTDM (Classic BT + BLE) Bluedroid runtime package.
// The S31 OSAL/CLIC/clock/PHY/coex C glue lives directly in this package
// directory so the dev sibling-C collector compiles it with the target flags;
// the archives and ROM scripts are attached through the flag-only cgo
// preamble below.

// #cgo llgo CFLAGS: -Os -march=rv32imafc_zicsr_zifencei_zaamo -I${SRCDIR}/_inc -I${SRCDIR}/_inc/freertos -I${SRCDIR}/../blobs/esp32s31/_include -I${SRCDIR}/../blobs/esp32s31/_include/private -include string.h -include stdlib.h -include esp_misc_shims.h -include esp_compiler.h -Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations
// #cgo llgo LDFLAGS: -Wl,--start-group ${SRCDIR}/../blobs/esp32s31/_lib/libbluedroid_btdm.a ${SRCDIR}/../blobs/esp32s31/_lib/libbtdm_common.a ${SRCDIR}/../blobs/esp32s31/_lib/libbtbb.a ${SRCDIR}/../blobs/esp32s31/_lib/libbredr_app.a ${SRCDIR}/../blobs/esp32s31/_lib/libble_app.a ${SRCDIR}/../blobs/esp32s31/_lib/libphy.a ${SRCDIR}/../blobs/esp32s31/_lib/libcoexist.a ${SRCDIR}/../blobs/esp32s31/_lib/libidf_heap.a ${SRCDIR}/../blobs/esp32s31/_lib/libidf_log.a ${SRCDIR}/../blobs/esp32s31/_lib/libidf_soc.a -Wl,--wrap=esp_vhci_host_register_callback -Wl,--wrap=esp_vhci_host_send_packet -Wl,--wrap=_sbrk -Wl,--wrap=wr_btdm_osal_malloc -Wl,--wrap=btdm_osal_elem_mempool_init -Wl,--wrap=wr_btdm_assert -Wl,--wrap=osi_thread_post_event -Wl,--wrap=heap_caps_malloc -Wl,--wrap=heap_caps_free -Wl,--wrap=heap_caps_calloc -Wl,--wrap=__assert_func -Wl,--wrap=phy_change_channel -Wl,--end-group -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.api.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.coexist.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.libc.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.heap.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.libgcc.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.net80211.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.newlib-nano.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.newlib.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.phy.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.pp.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.rvfp.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.spiflash.ld -Wl,-T,${SRCDIR}/../blobs/esp32s31/_rom/esp32s31.rom.version.ld
import "C"

var bootOnce sync.Once

// EnsureBoot initializes the baremetal Bluedroid OSAL maps and starts a
// lightweight background GC pacer once. Safe to call from both pkg/esp/bt and
// pkg/esp/ble in any order.
//
//go:linkname psramHeapStartEarly C.llgo_psram_heap_start
func psramHeapStartEarly() uintptr

//go:linkname gcDisable C.llgo_gc_disable
func gcDisable()

func EnsureBoot() {
	bootOnce.Do(func() {
		Boot()
		// Bring the PSRAM chip up before any BT bring-up: the lazy first
		// call would otherwise run the full modem-clock-touching sequence
		// inside the collector lock while the radio is scanning (the B4
		// tear family). At this point the OSAL/console are up and the
		// controller has not started, so nothing contends with it.
		// No collections for the whole BT session: the radio's C-side
		// references into the Go heap are invisible to the conservative
		// scan (see tinygogc.GCDisabled). The SRAM window plus the whole
		// PSRAM chip covers the session without reclaim.
		// gc-disable: llgo_gc_disable is exported by the runtime (see below)
		gcDisable()
		psramHeapStartEarly()
		// The blob's classic-BT timers arm through esp_timer (the shim maps
		// it onto this package's timer registry). CPU1-side arms take the
		// remote staging ring, which only this package's timer service
		// drains - and the service historically only started on the first
		// Go-side arm, so a boot whose arms all arrived from hart 1 left
		// every classic-stack timer dead (silent PSM3 accepts, missing
		// L2CAP config requests). Start it unconditionally at bring-up.
		timerKick()
		// No collections for the whole BT session (see gcDisable above):
		// a concurrent collector frees objects the blob still holds - its
		// C-side references into the Go heap are invisible to the stack
		// scan, so live objects were reclaimed and their memory zeroed on
		// reuse (map iterators spinning on wiped buckets, staged slice
		// headers trampled - the nvs write-gate wedge family). Baremetal
		// GC falls back to collect-on-exhaustion while the pacer is off.
	})
}

//go:linkname cIdle C.llgo_bluedroid_idle
func cIdle()

// Idle parks the core in WFI briefly so controller interrupts can advance.
func Idle() { cIdle() }
