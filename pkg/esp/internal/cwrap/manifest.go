package cwrap

// cHarness describes one host C coverage harness in src/<name>.c.
type cHarness struct {
	name    string   // harness source is src/<name>.c
	min     float64  // minimum line coverage for every target
	targets []string // repo-relative paths of the C files the harness exercises
	flags   []string // extra clang flags (include dirs are relative to this package)
}

// cExcluded lists owned glue C files that are intentionally outside the host
// coverage gate, with the reason. TestCScope requires every owned C file to be
// either a harness target or one of these entries, so a new glue file cannot
// silently skip the gate.
type cExclusion struct {
	path   string
	reason string
}

// cHarnesses is the host coverage gate for our own glue C. Harness sources
// include the target translation unit (or its *_pure.c slice) directly and
// stub the hardware/IDF/RTOS symbols it calls.
var cHarnesses = []cHarness{
	{
		name:    "arena_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/_wrap/arena.c"},
	},
	{
		name:    "osal_pure_test",
		min:     90,
		targets: []string{"pkg/esp/internal/bluedroid/_wrap/osal_pure.c"},
	},
	{
		name:    "osi_pure_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/_wrap/osi_pure.c"},
	},
	{
		name:    "netif_pure_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/_wrap/netif_pure.c"},
	},
	{
		name:    "s31_pure_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/_wrap_s31/s31_pure.c"},
	},
	{
		name:    "bt_arena_test",
		min:     90,
		targets: []string{"pkg/esp/internal/nimble/_wrap/bt_arena.c"},
	},
	{
		name:    "mmio_test",
		min:     90,
		targets: []string{"pkg/esp/internal/mmio/_wrap/mmio.c"},
	},
	{
		name:    "cnx_timeout_addr_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/_wrap_s31/cnx_timeout_addr.c"},
	},
	{
		name:    "opus_glue_test",
		min:     90,
		targets: []string{"pkg/esp/opus/_wrap/opus_glue.c"},
		flags:   []string{"-I../opus/_inc"},
	},
	{
		name:    "espnow_glue_test",
		min:     90,
		targets: []string{"pkg/esp/espnow/_wrap/espnow_glue.c"},
		flags:   []string{"-Ihost_inc"},
	},
	{
		name:    "esp_timer_shim_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/_wrap/esp_timer_shim.c"},
		flags:   []string{"-Ihost_inc"},
	},
	{
		name:    "lib_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/_wrap/lib.c"},
	},
	{
		name:    "nimble_npl_test",
		min:     90,
		targets: []string{"pkg/esp/internal/nimble/_wrap/nimble_npl_llgo.c"},
		flags:   []string{"-I../nimble/_inc", "-I../nimble/_src/nimble/nimble/include"},
	},
	{
		name:    "lwip_wrap_test",
		min:     90,
		targets: []string{"pkg/esp/lwip/_wrap/wrap.c"},
	},
	{
		name:    "lwip_sys_arch_test",
		min:     90,
		targets: []string{"pkg/esp/lwip/_wrap/sys_arch.c"},
		flags: []string{
			"-I../../lwip/_src/include",
			"-I../../lwip/_include",
			"-include", "sys/fcntl.h",
			"-Wno-unused-but-set-variable",
			"-Wno-address-of-packed-member",
		},
	},
	{
		name:    "lwip_net_glue_test",
		min:     90,
		targets: []string{"pkg/esp/lwip/_wrap/net_glue.c"},
		flags: []string{
			"-I../../lwip/_src/include",
			"-I../../lwip/_include",
			"-include", "sys/fcntl.h",
			"-Wno-unused-but-set-variable",
			"-Wno-address-of-packed-member",
			"-Wno-macro-redefined",
		},
	},
	{
		name:    "lwip_dhcps_test",
		min:     90,
		targets: []string{"pkg/esp/lwip/_wrap/dhcps.c"},
		flags: []string{
			"-I../../lwip/_src/include",
			"-I../../lwip/_include",
			"-include", "sys/fcntl.h",
			"-Wno-unused-but-set-variable",
			"-Wno-address-of-packed-member",
			"-Wno-macro-redefined",
		},
	},
	{
		name:    "lwip_netif_wifi_test",
		min:     90,
		targets: []string{"pkg/esp/lwip/_wrap/netif_wifi.c"},
		flags: []string{
			"-I../../lwip/_src/include",
			"-I../../lwip/_include",
			"-include", "sys/fcntl.h",
			"-Wno-unused-but-set-variable",
			"-Wno-address-of-packed-member",
		},
	},
	{
		name:    "lwip_psram_heap_test",
		min:     90,
		targets: []string{"pkg/esp/lwip/_wrap/psram_heap.c"},
		flags: []string{
			"-I../../lwip/_src/include",
			"-I../../lwip/_include",
			"-include", "sys/fcntl.h",
			"-Wno-unused-but-set-variable",
			"-Wno-address-of-packed-member",
		},
	},
	{
		name:    "cpu1_test",
		min:     90,
		targets: []string{"pkg/esp/internal/bluedroid/_wrap/cpu1.c"},
	},
	{
		name:    "freertos_shim_test",
		min:     90,
		targets: []string{"pkg/esp/internal/bluedroid/_wrap/freertos_shim.c"},
		flags: []string{
			"-DESP_PLATFORM=1",
			"-Wno-macro-redefined",
			"-I../bluedroid/_inc",
			"-I../bluedroid/_inc/freertos",
			"-I../blobs/esp32s31/_include",
			"-include", "string.h",
			"-include", "stdlib.h",
			"-include", "esp_misc_shims.h",
			"-include", "esp_compiler.h",
		},
	},
	{
		name:    "tls_baremetal_test",
		min:     90,
		targets: []string{"pkg/esp/tls/_wrap/tls_baremetal.c"},
		flags: []string{
			"-I../mbedtls/_include",
			`-DMBEDTLS_CONFIG_FILE="mbedtls_config_llgo.h"`,
			`-DTF_PSA_CRYPTO_CONFIG_FILE="crypto_config_llgo.h"`,
		},
	},
	{
		name:    "wn_baremetal_glue_test",
		min:     90,
		targets: []string{"pkg/esp/wakenet/glue/wn_baremetal_glue.c"},
		flags:   []string{"-I../espsr/_inc"},
	},
	{
		name:    "btdm_osal_test",
		min:     90,
		targets: []string{"pkg/esp/internal/bluedroid/_wrap/btdm_osal_llgo.c"},
		flags: []string{
			"-DESP_PLATFORM=1",
			"-Wno-macro-redefined",
			"-I../bluedroid/_inc",
			"-I../bluedroid/_inc/freertos",
			"-I../blobs/esp32s31/_include",
		},
	},
	{
		name:    "a2dp_sink_glue_test",
		min:     90,
		targets: []string{"pkg/esp/bt/a2dpsink/_wrap/a2dp_sink_glue.c"},
		flags:   []string{"-DESP_PLATFORM=1", "-Ihost_inc"},
	},
	{
		name:    "avrc_glue_test",
		min:     90,
		targets: []string{"pkg/esp/bt/avrc/_wrap/avrc_glue.c"},
		flags:   []string{"-DESP_PLATFORM=1", "-Ihost_inc"},
	},
	{
		name:    "hfp_client_glue_test",
		min:     90,
		targets: []string{"pkg/esp/bt/hfpclient/_wrap/hfp_client_glue.c"},
		flags:   []string{"-DESP_PLATFORM=1", "-Ihost_inc"},
	},
}

// cExcluded documents the owned glue C that the host gate does not
// measure. The categories are: hardware/ROM/MMIO and inline-asm code that
// cannot run on the host; the device target boot files; link-time stubs for
// prebuilt archives; and the large BT/BLE stack bindings whose callbacks
// live inside the closed-source Bluedroid/NimBLE stacks (the pure logic
// slices of the radio/Bluedroid glue are split into *_pure.c files, which
// are in cHarnesses above).
var cExcluded = []cExclusion{
	{"pkg/esp/ble/_wrap/ble_glue_bluedroid.c",
		"Bluedroid GATT/GAP binding (~3.3k lines) whose callbacks run in the closed-source BTC task; needs the full Bluedroid host and is exercised by the device BLE demos."},
	{"pkg/esp/ble/_wrap/ble_glue_nimble.c",
		"NimBLE host binding (~2.4k lines) over vendored NimBLE and the BT controller; needs the full BLE stack and is exercised by the device BLE demos."},
	{"pkg/esp/bt/_wrap/bt_glue_bluedroid.c",
		"Classic BT/SPP lifecycle glue over the closed-source Bluedroid stack and BTC-task callbacks; exercised by the device BT demos."},
	{"pkg/esp/bt/a2dpsrc/_wrap/a2dp_src_glue.c",
		"A2DP source glue driving the Bluedroid A2DP/AVRCP callbacks and PCM pump; needs the BT stack and is exercised by the device A2DP demos."},
	{"pkg/esp/core1/glue/core1_esp32s3.c",
		"Core-1 startup/trap entry and work slot; runs before the Go runtime and uses SoC startup/asm."},
	{"pkg/esp/core1/glue/core1_esp32s31.c",
		"Core-1 startup/trap entry and work slot; runs before the Go runtime and uses SoC startup/asm."},
	{"pkg/esp/internal/bluedroid/_wrap/bluedroid_shared.c",
		"Bluedroid lifecycle coordinator over IDF BT APIs and hardware coexistence; exercised on device."},
	{"pkg/esp/internal/bluedroid/_wrap/bt_clock.c",
		"S31 BT modem clock/reset MMIO register sequence; hardware only."},
	{"pkg/esp/internal/bluedroid/_wrap/bt_stack.c",
		"Bluedroid BT stack bring-up over ROM/OSAL interrupt framework and inline asm; hardware only."},
	{"pkg/esp/internal/bluedroid/_wrap/osal_intr.c",
		"RISC-V CLIC interrupt-controller setup and trap handling (inline asm and fixed CLIC registers)."},
	{"pkg/esp/internal/bluedroid/_wrap/osi_osal.c",
		"Includes the host-tested osal_pure.c slice; the rest is the Go-exported OSAL adapter surface and OSI table, exercised on device."},
	{"pkg/esp/internal/bluedroid/_wrap/phy_init_data.c",
		"RF PHY calibration data table and MMIO register writes; hardware only."},
	{"pkg/esp/internal/espsr/scripts/p4_wrap_stubs.c",
		"Link-time stubs for the prebuilt ESP-SR archive; no host-runnable logic."},
	{"pkg/esp/internal/espsr/scripts/shim_heapcaps.c",
		"Link-time heap_caps shim for the prebuilt ESP-SR archive; no host-runnable logic."},
	{"pkg/esp/internal/espsr/scripts/shim_s3.c",
		"Link-time ESP-SR S3 shim; no host-runnable logic."},
	{"pkg/esp/internal/espsr/scripts/stubs_misc.c",
		"Link-time miscellaneous stubs for the prebuilt ESP-SR archive; no host-runnable logic."},
	{"pkg/esp/internal/flash/_wrap/flash_esp32c3.c",
		"SPI flash ROM driver wrapper (ROM function pointers and IRAM/cache handling); hardware only."},
	{"pkg/esp/internal/flash/_wrap/flash_esp32s3.c",
		"SPI flash ROM driver wrapper (ROM function pointers and IRAM/cache handling); hardware only."},
	{"pkg/esp/internal/flash/_wrap/flash_esp32s31.c",
		"SPI flash ROM driver wrapper (ROM function pointers and IRAM/cache handling); hardware only."},
	{"pkg/esp/chipinfo/_wrap/chipinfo_esp32c3.c",
		"SPI flash RDID command over the SPI_MEM user transaction in IRAM with caches suspended; hardware only."},
	{"pkg/esp/chipinfo/_wrap/chipinfo_esp32s3.c",
		"SPI flash RDID command over the SPI_MEM user transaction in IRAM with caches suspended; hardware only."},
	{"pkg/esp/chipinfo/_wrap/chipinfo_esp32s31.c",
		"SPI flash RDID command over the SPI_MEM user transaction in IRAM with caches suspended; hardware only."},
	{"pkg/esp/internal/nimble/_wrap/btdm_c3.c",
		"NimBLE controller glue for ESP32-C3 with ROM calls and fixed registers; exercised on device."},
	{"pkg/esp/internal/nimble/_wrap/btdm_s3.c",
		"NimBLE controller glue for ESP32-S3 with ROM calls and fixed registers; exercised on device."},
	{"pkg/esp/internal/nimble/_wrap/nimble_port_c3.c",
		"NimBLE port bring-up for ESP32-C3 over ROM/OSAL hooks; exercised on device."},
	{"pkg/esp/internal/radio/_wrap/c3_hal.c",
		"ESP32-C3 SoC HAL with fixed MMIO register addresses; hardware only."},
	{"pkg/esp/internal/radio/_wrap/c3_isr_base.c",
		"ESP32-C3 interrupt vector base/table setup; hardware only."},
	{"pkg/esp/internal/radio/_wrap/c3_phy_adapter.c",
		"ESP32-C3 PHY adapter over ROM PHY calls and MMIO; hardware only."},
	{"pkg/esp/internal/radio/_wrap/c3_trap.c",
		"ESP32-C3 trap handler entry (assembly/register state); hardware only."},
	{"pkg/esp/internal/radio/_wrap/isr.c",
		"Interrupt dispatch and trap code using fixed MMIO addresses and inline asm."},
	{"pkg/esp/internal/radio/_wrap/netif.c",
		"Includes the host-tested netif_pure.c slice; the rest patches Bluedroid blob callback variables and snapshots ROM pointers at fixed addresses."},
	{"pkg/esp/internal/radio/_wrap/osi.c",
		"Includes the host-tested osi_pure.c slice; the rest is the WiFi OSI adapter table and Xtensa/RISC-V trap paths."},
	{"pkg/esp/internal/radio/_wrap/radio.c",
		"WiFi radio bring-up over fixed MMIO registers and ROM calls; hardware only."},
	{"pkg/esp/internal/radio/_wrap/s3_hal.c",
		"ESP32-S3 SoC HAL with fixed MMIO register addresses; hardware only."},
	{"pkg/esp/internal/radio/_wrap/s3_isr_base.c",
		"ESP32-S3 interrupt vector base/table setup; hardware only."},
	{"pkg/esp/internal/radio/_wrap/s3_phy_adapter.c",
		"ESP32-S3 PHY adapter over ROM PHY calls and MMIO; hardware only."},
	{"pkg/esp/internal/radio/_wrap/s3_trap.c",
		"ESP32-S3 trap handler entry (assembly/register state); hardware only."},
	{"pkg/esp/internal/radio/_wrap_s31/s31_osi_table.c",
		"Static wifi_osi_funcs table mapping OSAL symbols; the compiler checks slot signatures and the device link resolves every slot."},
	{"pkg/esp/internal/radio/_wrap_s31/s31_trace.c",
		"Hardware register dumps reading fixed MMIO addresses (0x2010fxxx/0x20104xxx)."},
	{"pkg/esp/internal/radio/_wrap_s31/s31_txchain.c",
		"Hooks ROM function-table entries at fixed addresses; hardware only."},
	{"pkg/esp/internal/radio/_wrap_s31/s31_wifi.c",
		"Includes the host-tested s31_pure.c slice; the rest is the S31 WiFi blob bring-up over MMIO/ROM."},
	{"pkg/esp/pm/_wrap/pm_s3.c",
		"ESP32-S3 ROM power-management calls; hardware only."},
	{"pkg/esp/pm/_wrap/pm_s31.c",
		"ESP32-S31 ROM power-management calls; hardware only."},
	{"pkg/esp/sleep/_wrap/sleep_s3.c",
		"ESP32-S3 sleep entry over ROM/MMIO; hardware only."},
	{"targets/device/esp/esp32c3-flash-appdesc.c",
		"Device target boot/app-descriptor C; runs before the Go runtime and touches fixed flash layout."},
	{"targets/device/esp/esp32c3-flash.c",
		"Device target boot/entry C for ESP32-C3 flash builds; runs before the Go runtime."},
	{"targets/device/esp/esp32c3.c",
		"Device target boot/entry C for ESP32-C3; runs before the Go runtime."},
	{"targets/device/esp/esp32s3-psram.c",
		"Device target PSRAM bring-up C for ESP32-S3; hardware only."},
	{"targets/device/esp/esp32s3.c",
		"Device target boot/entry C for ESP32-S3; runs before the Go runtime."},
	{"targets/device/esp/esp32s31-f.c",
		"Device target boot/entry C for ESP32-S31; runs before the Go runtime."},
	{"targets/device/esp/esp32s31-flash-appdesc.c",
		"Device target boot/app-descriptor C for ESP32-S31; runs before the Go runtime."},
	{"targets/device/esp/esp32s31-psram.c",
		"Device target PSRAM bring-up C for ESP32-S31; hardware only."},
	{"targets/device/esp/esp32s31.c",
		"Device target boot/entry C for ESP32-S31; runs before the Go runtime."},
}
