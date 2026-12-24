//go:build llgo && baremetal && esp32c3flash

package radio

import "unsafe"

// txqPumpHook is the s31 TXQ pump wired by its Enable; the c3 build leaves
// it nil (the poll path in wifi_glue_esp32c3.go checks it).
var txqPumpHook func() int32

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

//go:linkname cArenaStats C.espradio_arena_stats
func cArenaStats(used, cap *uint32)

//go:linkname cEnsureOSIPtr C.espradio_ensure_osi_ptr
func cEnsureOSIPtr()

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

//go:linkname cNetifStartRx C.espradio_netif_start_rx
func cNetifStartRx(apMode int32) int32

//go:linkname cNetifRxAvailable C.espradio_netif_rx_available
func cNetifRxAvailable() int32

//go:linkname cNetifRxPop C.espradio_netif_rx_pop
func cNetifRxPop(dst unsafe.Pointer, dstLen uint16) uint16

//go:linkname cNetifTx C.espradio_netif_tx
func cNetifTx(buf unsafe.Pointer, length uint16) int32

//go:linkname cNetifSetConnected C.espradio_netif_set_connected
func cNetifSetConnected(connected int32)

//go:linkname cNetifConnected C.espradio_netif_connected
func cNetifConnected() int32

//go:linkname cNetifSetTxEnabled C.espradio_netif_set_tx_enabled
func cNetifSetTxEnabled(enabled int32)

//go:linkname cNetifGetMAC C.espradio_netif_get_mac
func cNetifGetMAC(mac *byte) int32

//go:linkname cNetifRxCBCount C.espradio_netif_rx_cb_count
func cNetifRxCBCount() uint32

//go:linkname cSnapshotIntEnable C.espradio_snapshot_intenable
func cSnapshotIntEnable()

//go:linkname cIntsOff C.espradio_ints_off
func cIntsOff(mask uint32)

//go:linkname cRestoreRomPtrs C.espradio_restore_rom_ptrs
func cRestoreRomPtrs()

//go:linkname cSaveRomPtrs C.espradio_save_rom_ptrs
func cSaveRomPtrs()

//go:linkname cRomPtrsReady C.espradio_rom_ptrs_ready
func cRomPtrsReady() int32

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

//go:linkname cSetCountryEU C.espradio_set_country_eu_manual
func cSetCountryEU() int32

//go:linkname cStartSTAMode C.espradio_c3_wifi_start_sta_mode
func cStartSTAMode() int32

//go:linkname cEspWiFiStart C.espradio_esp_wifi_start
func cEspWiFiStart() int32

//go:linkname cSetPSNone C.espradio_c3_wifi_set_ps_none
func cSetPSNone() int32

//go:linkname cWiFiStop C.espradio_c3_wifi_stop
func cWiFiStop() int32

//go:linkname cSTASetConfig C.espradio_sta_set_config
func cSTASetConfig(ssid *byte, ssidLen int32, pwd *byte, pwdLen int32) int32

//go:linkname cWiFiConnectInternal C.esp_wifi_connect_internal
func cWiFiConnectInternal() int32

//go:linkname cWiFiDisconnectInternal C.espradio_c3_wifi_disconnect
func cWiFiDisconnectInternal() int32

//go:linkname cScanStart C.espradio_c3_scan_start
func cScanStart(blocking int32) int32

//go:linkname cScanFetch C.espradio_c3_scan_fetch
func cScanFetch(out unsafe.Pointer, maxOut int32, outCount *int32) int32

//go:linkname cFlushStdout C.espradio_c3_flush_stdout
func cFlushStdout()

//go:linkname cParseDisconnectedReason C.espradio_c3_parse_disconnected_reason
func cParseDisconnectedReason(data unsafe.Pointer) uint8

//go:linkname cSetMode C.espradio_set_mode
func cSetMode(mode int32) int32

//go:linkname cAPSetConfigExt C.espradio_ap_set_config_ext
func cAPSetConfigExt(ssid *uint8, ssidLen int32, pwd *uint8, pwdLen int32,
	channel int32, hidden int32, maxSTA int32, authMode int32) int32

//go:linkname cAPGetConfig C.espradio_ap_get_config
func cAPGetConfig(ssid *uint8, ssidMax int32, ssidLen *int32,
	channel *int32, hidden *int32, maxSTA *int32, authMode *int32) int32

//go:linkname cAPGetSTAList C.espradio_ap_get_sta_list
func cAPGetSTAList(out unsafe.Pointer, max int32, outCount *int32) int32

//go:linkname cAPDeauthSTA C.espradio_ap_deauth_sta
func cAPDeauthSTA(mac *uint8) int32

//go:linkname cParseAPSTAEvent C.espradio_parse_ap_sta_event
func cParseAPSTAEvent(data unsafe.Pointer, macOut *uint8, aidOut *uint16, reasonOut *int32)

//go:linkname cNetifGetAPMAC C.espradio_netif_get_ap_mac
func cNetifGetAPMAC(mac *uint8) int32

//go:linkname cPuts C.puts
func cPuts(s *byte) int32
