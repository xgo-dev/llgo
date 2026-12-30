//go:build esp32c3

// eFuse identity of the ESP32-C3, the same RD_MAC_SPI_SYS_* layout the
// ESP32-S3 uses. Every register offset and field is transcribed from the
// ESP-IDF v6.1.1 headers (paths relative to components/):
//
//	soc/esp32c3/register/soc/reg_base.h:34          DR_REG_EFUSE_BASE = 0x60008800
//	soc/esp32c3/register/soc/efuse_reg.h:582-589    RD_MAC_SPI_SYS_0_REG (+0x44), MAC_0 [31:0]
//	soc/esp32c3/register/soc/efuse_reg.h:594-601    RD_MAC_SPI_SYS_1_REG (+0x48), MAC_1 [15:0]
//	soc/esp32c3/register/soc/efuse_reg.h:674-736    RD_MAC_SPI_SYS_3_REG (+0x50):
//	    WAFER_VERSION_MINOR_LO [20:18], PKG_VERSION [23:21]
//	soc/esp32c3/register/soc/efuse_reg.h:782-824    RD_MAC_SPI_SYS_5_REG (+0x58):
//	    WAFER_VERSION_MINOR_HI [23], WAFER_VERSION_MAJOR [25:24]
//	hal/esp32c3/efuse_hal.c:31-39                   revision decode (no ECO0 quirk)
//	efuse/esp32c3/esp_efuse_table.c:695-700  MAC word order (bits 40..0)
package chipinfo

const (
	efuseBase    uintptr = 0x60008800
	efuseRegMAC0         = 0x44 // RD_MAC_SPI_SYS_0_REG
	efuseRegMAC1         = 0x48 // RD_MAC_SPI_SYS_1_REG
	efuseRegMAC3         = 0x50 // RD_MAC_SPI_SYS_3_REG
	efuseRegMAC5         = 0x58 // RD_MAC_SPI_SYS_5_REG
)

// efuseRead decodes the C3 eFuse identity from the register window rd.
func efuseRead(rd func(addr uintptr) uint32) Info {
	w0 := rd(efuseBase + efuseRegMAC0)
	w1 := rd(efuseBase + efuseRegMAC1)
	w3 := rd(efuseBase + efuseRegMAC3)
	w5 := rd(efuseBase + efuseRegMAC5)

	info := Info{Model: ModelESP32C3}
	info.MAC = macFromWords(w0, w1)
	info.Package = (w3 >> 21) & 0x7
	info.Major = (w5 >> 24) & 0x3
	info.Minor = ((w5>>23)&0x1)<<3 | ((w3 >> 18) & 0x7)
	return info
}
