//go:build llgo && baremetal && esp32c3flash

package radio

import "unsafe"

// LLGoFiles compiles the clean espradio C layer against the vendored ESP-IDF v6.1.1 C3 headers.
const LLGoFiles = "-I${LLGO_PKG_DIR}/../blobs/esp32c3/_include: " +
	"_wrap/arena.c; _wrap/osi.c; _wrap/isr.c; _wrap/esp_timer_shim.c; " +
	"_wrap/netif.c; _wrap/radio.c; _wrap/c3_phy_adapter.c; _wrap/c3_isr_base.c; " +
	"_wrap/c3_hal.c; _wrap/c3_trap.c; _wrap/lib.c"

// LLGoPackage links the normalized ESP-IDF v6.1.1 ESP32-C3 WiFi/PHY/Coex/WPA archives,
// ROM symbol scripts, and minimal libc/PM wraps without requiring external build scripts.
const LLGoPackage = "link: --start-group " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libcore.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libespnow.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libmesh.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libnet80211.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libpp.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libsmartconfig.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libwapi.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libphy.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libcoexist.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libwpa_supplicant.a " +
	"${LLGO_PKG_DIR}/../blobs/esp32c3/_lib/libregulatory.a " +
	"--end-group " +
	"--wrap=puts --wrap=printf --wrap=vprintf --wrap=putchar " +
	"--wrap=abort --wrap=_exit --wrap=exit " +
	"--wrap=_sbrk --wrap=_sbrk_r --wrap=gettimeofday --wrap=sleep --wrap=usleep " +
	"--wrap=ppCheckTxConnTrafficIdle " +
	"-T ${LLGO_PKG_DIR}/../blobs/esp32c3/_rom/esp32c3.rom.ld " +
	"-T ${LLGO_PKG_DIR}/../blobs/esp32c3/_rom/esp32c3.rom.api.ld " +
	"-T ${LLGO_PKG_DIR}/../blobs/esp32c3/_rom/esp32c3.rom.libgcc.ld " +
	"-T ${LLGO_PKG_DIR}/../blobs/esp32c3/_rom/esp32c3.rom.version.ld " +
	"-T ${LLGO_PKG_DIR}/../blobs/esp32c3/_rom/esp32c3.rom.eco3.ld"

//go:linkname cCurrentTask C.llgo_current_task
func cCurrentTask() unsafe.Pointer

//go:linkname cCheckRTCExc C.espradio_c3_check_rtc_exc
func cCheckRTCExc()

//go:linkname cIntDisable C.espradio_c3_int_disable
func cIntDisable() uint32

//go:linkname cIntRestore C.espradio_c3_int_restore
func cIntRestore(prev uint32)

//go:linkname cInitHardware C.espradio_c3_init_hardware
func cInitHardware()

//go:linkname cEnableWiFiISR C.espradio_c3_enable_wifi_isr
func cEnableWiFiISR()

//go:linkname cTakeKick C.espradio_c3_take_kick
func cTakeKick() uint32

//go:linkname cSetKick C.espradio_c3_set_kick
func cSetKick()

//go:linkname cHWISRCount C.espradio_c3_hw_isr_count
func cHWISRCount() uint32

//go:linkname cHalInitClocks C.espradio_hal_init_clocks_go
func cHalInitClocks()

//go:linkname cISRTablesInit C.espradio_isr_tables_init
func cISRTablesInit()

//go:linkname cWiFiIntRaisePriority C.espradio_wifi_int_raise_priority
func cWiFiIntRaisePriority()

//go:linkname cPrewireWiFiInterrupts C.espradio_prewire_wifi_interrupts
func cPrewireWiFiInterrupts()

//go:linkname cEventRegisterDefaultCB C.espradio_event_register_default_cb
func cEventRegisterDefaultCB()

//go:linkname cSetBlobLogLevel C.espradio_set_blob_log_level
func cSetBlobLogLevel(level uint32)

//go:linkname cWiFiInit C.espradio_wifi_init
func cWiFiInit() int32

//go:linkname cWiFiInitCompleted C.espradio_wifi_init_completed
func cWiFiInitCompleted()

//go:linkname cWiFiIntToLevel C.espradio_wifi_int_to_level
func cWiFiIntToLevel()

//go:linkname cNetifInitNetstackCB C.espradio_netif_init_netstack_cb
func cNetifInitNetstackCB()

//go:linkname cNetifRxSlotSize C.espradio_netif_rx_slot_size
func cNetifRxSlotSize() uintptr

//go:linkname cNetifRxRingInit C.espradio_netif_rx_ring_init
func cNetifRxRingInit(buf unsafe.Pointer, length uintptr)

//go:linkname cNetifRxAvailable C.espradio_netif_rx_available
func cNetifRxAvailable() int32

//go:linkname cNetifRxPop C.espradio_netif_rx_pop
func cNetifRxPop(dst unsafe.Pointer, dstLen uint16) uint16

//go:linkname cNetifTx C.espradio_netif_tx
func cNetifTx(buf unsafe.Pointer, length uint16) int32

//go:linkname cNetifRxCBCount C.espradio_netif_rx_cb_count
func cNetifRxCBCount() uint32

//go:linkname cSnapshotIntEnable C.espradio_snapshot_intenable
func cSnapshotIntEnable()

//go:linkname cIntsOff C.espradio_ints_off
func cIntsOff(mask uint32)

//go:linkname cRestoreRomPtrs C.espradio_restore_rom_ptrs
func cRestoreRomPtrs()

//go:linkname cCallWiFiISR C.espradio_call_wifi_isr
func cCallWiFiISR()

//go:linkname cGetWiFiISRCount C.espradio_get_wifi_isr_count
func cGetWiFiISRCount() uint32

//go:linkname cWiFiISRHandlerCalls C.espradio_wifi_isr_handler_calls
func cWiFiISRHandlerCalls() uint32

//go:linkname cISRRingHead C.espradio_isr_ring_head
func cISRRingHead() uint32

//go:linkname cISRRingTail C.espradio_isr_ring_tail
func cISRRingTail() uint32

//go:linkname cISRRingAdvanceTail C.espradio_isr_ring_advance_tail
func cISRRingAdvanceTail()

//go:linkname cISRRingEntryQueue C.espradio_isr_ring_entry_queue
func cISRRingEntryQueue(idx uint32) unsafe.Pointer

//go:linkname cISRRingEntryItem C.espradio_isr_ring_entry_item
func cISRRingEntryItem(idx uint32) unsafe.Pointer

//go:linkname cQueueSend C.espradio_queue_send
func cQueueSend(q, item unsafe.Pointer, blockTimeTick uint32) int32

//go:linkname cEventLoopRunOnce C.espradio_event_loop_run_once
func cEventLoopRunOnce() int32

//go:linkname cTimerPollDue C.espradio_timer_poll_due
func cTimerPollDue(maxFire int32) int32

//go:linkname cESPTimerPollDue C.espradio_esp_timer_poll_due
func cESPTimerPollDue(maxFire int32) int32

//go:linkname cWiFiUnmask C.espradio_wifi_unmask
func cWiFiUnmask()

//go:linkname cInHWISR C.espradio_in_hw_isr
func cInHWISR() bool

//go:linkname cRunTask C.espradio_run_task
func cRunTask(taskFunc, param unsafe.Pointer)

//go:linkname cPuts C.puts
func cPuts(s *byte) int32
