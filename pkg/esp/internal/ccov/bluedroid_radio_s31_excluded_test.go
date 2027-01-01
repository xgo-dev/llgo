//go:build !llgo || !baremetal

// S31 Bluedroid/BTDM and radio C sources coverage scope. These files are
// hardware/vendor-stack glue or pure slices included by those files; they
// require the S31 radio/Bluedroid archives and SoC hardware context, with no
// host harness.
package ccov

func init() {
	cExcluded = append(cExcluded, []cExclusion{
		{path: "pkg/esp/internal/bluedroid/_inc/osal_pure.c", reason: "S31 Bluedroid OSAL pure helper included by osi_osal.c; compiled with the S31 Bluedroid stack, no standalone host harness"},
		{path: "pkg/esp/internal/bluedroid/bluedroid_shared.c", reason: "S31 Bluedroid shared stack glue; requires S31 BTDM/Bluedroid archives and radio context, no host harness"},
		{path: "pkg/esp/internal/bluedroid/bt_clock.c", reason: "S31 Bluedroid BT clock glue; requires S31 SoC timer/radio context, no host harness"},
		{path: "pkg/esp/internal/bluedroid/bt_stack.c", reason: "S31 Bluedroid stack lifecycle glue; requires S31 BTDM/Bluedroid archives and radio context, no host harness"},
		{path: "pkg/esp/internal/bluedroid/btdm_osal_llgo.c", reason: "S31 Bluedroid BTDM OSAL glue; requires S31 BTDM controller and CLIC/radio context, no host harness"},
		{path: "pkg/esp/internal/bluedroid/compat_dev.c", reason: "S31 Bluedroid dev compatibility shim; requires S31 Bluedroid stack, no host harness"},
		{path: "pkg/esp/internal/bluedroid/cpu1.c", reason: "S31 Bluedroid CPU1 bring-up glue; requires S31 dual-core hardware context, no host harness"},
		{path: "pkg/esp/internal/bluedroid/freertos_shim.c", reason: "S31 Bluedroid FreeRTOS shim; requires S31 Bluedroid OSAL and hardware context, no host harness"},
		{path: "pkg/esp/internal/bluedroid/osal_intr.c", reason: "S31 Bluedroid CLIC interrupt glue; requires S31 SoC CLIC/radio context, no host harness"},
		{path: "pkg/esp/internal/bluedroid/osi_osal.c", reason: "S31 Bluedroid OSI OSAL glue; requires S31 Bluedroid stack and hardware context, no host harness"},
		{path: "pkg/esp/internal/bluedroid/phy_init_data.c", reason: "S31 Bluedroid PHY init data table; hardware calibration data, no host harness"},
		{path: "pkg/esp/internal/radio/_pure/s31_pure.c", reason: "S31 WiFi pure helper included by s31_wifi.c; relies on S31 blob-facing esp_wifi entry points, no standalone host harness"},
		{path: "pkg/esp/internal/radio/cnx_timeout_addr.c", reason: "S31 WiFi link-time blob callback address glue; requires S31 radio link, no host harness"},
		{path: "pkg/esp/internal/radio/entropy_s31.c", reason: "S31 WiFi hardware entropy glue; requires S31 radio/ADC hardware context, no host harness"},
		{path: "pkg/esp/internal/radio/s31_arena.c", reason: "S31 WiFi shared radio arena glue; requires S31 radio/Bluedroid link and SRAM layout, no host harness"},
		{path: "pkg/esp/internal/radio/s31_dev_compat.c", reason: "S31 WiFi dev-bridge compatibility symbols; requires S31 radio link, no host harness"},
		{path: "pkg/esp/internal/radio/s31_osi_table.c", reason: "S31 WiFi OSI function table; requires S31 WiFi/Bluedroid link and hardware context, no host harness"},
		{path: "pkg/esp/internal/radio/s31_trace.c", reason: "S31 WiFi diagnostic trace dumps; requires S31 radio link and hardware state, no host harness"},
		{path: "pkg/esp/internal/radio/s31_txchain.c", reason: "S31 WiFi tx-chain census glue; requires S31 radio link and vendor blob internals, no host harness"},
		{path: "pkg/esp/internal/radio/s31_wifi.c", reason: "S31 WiFi driver/lwIP OSAL glue; requires S31 radio blobs, hardware context and shared Bluedroid OSAL, no host harness"},
	}...)
}
