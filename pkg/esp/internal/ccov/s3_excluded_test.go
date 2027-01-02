//go:build !llgo || !baremetal

// ESP32-S3 NimBLE/radio C-source coverage scope. The S3 controller and radio
// wrappers are hardware/vendor-archive code without a host harness; pkg/esp/ble
// exercises its Go state machines on the host instead.
package ccov

func init() {
	cExcluded = append(cExcluded, []cExclusion{
		{path: "pkg/esp/internal/nimble/btdm_s3.c", reason: "S3 BTDM controller OSI glue over the vendor libbtdm_app_flash.a/libbtbb.a archives and S3 radio MMIO; no host path"},
		{path: "pkg/esp/internal/vendortask/task_s3.c", reason: "Xtensa windowed-ABI context switch (naked assembly) and vendor stack housekeeping; depends on the S3 ABI/stack layout, no host path"},
		{path: "pkg/esp/internal/radio/entropy_s3.c", reason: "S3 hardware entropy glue reading the fixed WDEV_RND_REG MMIO register; no host path"},
		{path: "pkg/esp/internal/radio/s3_hal.c", reason: "S3 Wi-Fi/PHY clock, interrupt threshold, scan glue and arena malloc wrappers on fixed SoC MMIO and vendor archives; no host path"},
		{path: "pkg/esp/internal/radio/s3_isr_base.c", reason: "S3 interrupt matrix routing through ROM and MMIO; no host path"},
		{path: "pkg/esp/internal/radio/s3_phy_adapter.c", reason: "S3 PHY calibration and modem clock setup through ROM, MMIO and vendor archives; no host path"},
		{path: "pkg/esp/internal/radio/s3_trap.c", reason: "S3 Xtensa trap entry and fixed-address interrupt register handling; no host path"},
	}...)
}
