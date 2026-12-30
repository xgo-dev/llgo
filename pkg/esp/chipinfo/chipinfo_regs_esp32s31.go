//go:build esp32s31

// eFuse identity of the ESP32-S31. Every register offset and field is
// transcribed from the ESP-IDF v6.1.1 headers (paths relative to
// components/):
//
//	soc/esp32s31/register/soc/reg_base.h:96          DR_REG_EFUSE_BASE = 0x20715000
//	soc/esp32s31/register/soc/efuse_reg.h:887-894    RD_MAC_SYS0_REG (+0x50), MAC_0 [31:0]
//	soc/esp32s31/register/soc/efuse_reg.h:899-906    RD_MAC_SYS1_REG (+0x54), MAC_1 [15:0]
//	soc/esp32s31/register/soc/efuse_reg.h:937-1035   RD_MAC_SYS3_REG (+0x5c):
//	    WAFER_VERSION_MINOR [21:18], WAFER_VERSION_MAJOR [23:22]
//	soc/esp32s31/register/soc/efuse_reg.h:998-1026   RD_MAC_SYS4_REG (+0x60):
//	    PKG_VERSION [7:6]
//	hal/esp32s31/efuse_hal.c:18-26                   revision decode (no ECO0 quirk)
//	efuse/esp32s31/esp_efuse_table.c MAC entry  MAC word order (bits 40..0)
package chipinfo

const (
	efuseBase    uintptr = 0x20715000
	efuseRegMAC0         = 0x50 // RD_MAC_SYS0_REG
	efuseRegMAC1         = 0x54 // RD_MAC_SYS1_REG
	efuseRegMAC3         = 0x5c // RD_MAC_SYS3_REG
	efuseRegMAC4         = 0x60 // RD_MAC_SYS4_REG
)

// efuseRead decodes the S31 eFuse identity from the register window rd.
func efuseRead(rd func(addr uintptr) uint32) Info {
	w0 := rd(efuseBase + efuseRegMAC0)
	w1 := rd(efuseBase + efuseRegMAC1)
	w3 := rd(efuseBase + efuseRegMAC3)
	w4 := rd(efuseBase + efuseRegMAC4)

	info := Info{Model: ModelESP32S31}
	info.MAC = macFromWords(w0, w1)
	info.Major = (w3 >> 22) & 0x3
	info.Minor = (w3 >> 18) & 0xF
	info.Package = (w4 >> 6) & 0x3
	return info
}
