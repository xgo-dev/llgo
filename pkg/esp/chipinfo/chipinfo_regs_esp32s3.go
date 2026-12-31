//go:build esp32s3

// eFuse identity of the ESP32-S3. Every register offset and field is
// transcribed from the ESP-IDF v6.1.1 headers (paths relative to
// components/):
//
//	soc/esp32s3/register/soc/reg_base.h:13          DR_REG_EFUSE_BASE = 0x60007000
//	soc/esp32s3/register/soc/efuse_reg.h:677-684    RD_MAC_SPI_SYS_0_REG (+0x44), MAC_0 [31:0]
//	soc/esp32s3/register/soc/efuse_reg.h:689-696    RD_MAC_SPI_SYS_1_REG (+0x48), MAC_1 [15:0]
//	soc/esp32s3/register/soc/efuse_reg.h:775-830    RD_MAC_SPI_SYS_3_REG (+0x50):
//	    WAFER_VERSION_MINOR_LO [20:18], PKG_VERSION [23:21], BLK_VERSION_MINOR [26:24]
//	soc/esp32s3/register/soc/efuse_reg.h:897-953    RD_MAC_SPI_SYS_5_REG (+0x58):
//	    WAFER_VERSION_MINOR_HI [23], WAFER_VERSION_MAJOR [25:24]
//	soc/esp32s3/register/soc/efuse_reg.h:1013-1017  RD_SYS_PART1_DATA4_REG (+0x6c):
//	    BLK_VERSION_MAJOR [1:0]
//	hal/esp32s3/efuse_hal.c:25-52                   revision decode + the ECO0 workaround
//	efuse/esp32s3/esp_efuse_table.c:695-700  MAC word order (bits 40..0)
package chipinfo

const (
	efuseBase      uintptr = 0x60007000
	efuseRegMAC0           = 0x44 // RD_MAC_SPI_SYS_0_REG
	efuseRegMAC1           = 0x48 // RD_MAC_SPI_SYS_1_REG
	efuseRegMAC3           = 0x50 // RD_MAC_SPI_SYS_3_REG
	efuseRegMAC5           = 0x58 // RD_MAC_SPI_SYS_5_REG
	efuseRegBlkVer         = 0x6c // RD_SYS_PART1_DATA4_REG
)

// efuseRead decodes the S3 eFuse identity from the register window rd.
func efuseRead(rd func(addr uintptr) uint32) Info {
	w0 := rd(efuseBase + efuseRegMAC0)
	w1 := rd(efuseBase + efuseRegMAC1)
	w3 := rd(efuseBase + efuseRegMAC3)
	w5 := rd(efuseBase + efuseRegMAC5)
	blk := rd(efuseBase + efuseRegBlkVer)

	info := Info{Model: ModelESP32S3}
	info.MAC = macFromWords(w0, w1)
	info.Package = (w3 >> 21) & 0x7
	info.Major = (w5 >> 24) & 0x3
	info.Minor = ((w5>>23)&0x1)<<3 | ((w3 >> 18) & 0x7)

	// ECO0 workaround (efuse_hal.c:is_eco0): when block version is v1.1
	// the major version field held other purposes, so a v0.0 chip reads
	// as revision 0.0 regardless of what the wafer fields say.
	if info.Minor&0x7 == 0 && blk&0x3 == 1 && (w3>>24)&0x7 == 1 {
		info.Major = 0
		info.Minor = 0
	}
	return info
}
