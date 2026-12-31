// Package chipinfo reads the identity of the ESP32 chip a bare-metal llgo
// program runs on: the target model, the wafer revision, the chip package
// version and the factory base MAC from eFuse, and the SPI flash JEDEC ID
// from the flash chip's RDID (0x9F) command.
//
// Everything comes straight from the eFuse read registers and the SPI flash
// host controller - no ESP-IDF, no FreeRTOS, no glue templates - and the
// decoding follows IDF v6.1.1's efuse_hal / esp_chip_info so the values
// match what esptool and an IDF build report for the same chip:
//
//   - Model is the build target (esp_chip_model_t: C3=5, S3=9, S31=32);
//   - Major/Minor are the eFuse WAFER_VERSION_MAJOR / WAFER_VERSION_MINOR
//     fields and Revision() is the esp_chip_info_t encoding major*100+minor;
//   - MAC is the 48-bit factory base MAC (eFuse BLK1 bits 0..47, emitted
//     bit 40 down to bit 0 as esp_efuse_mac_get_default() does);
//   - Package is the eFuse PKG_VERSION field (the chip package id: QFN56 /
//     PICO-1 on the S3, esptool's CHIP_PACKAGE);
//   - FlashID is the 24-bit JEDEC ID of the SPI flash: manufacturer<<16 |
//     memory type<<8 | capacity, the layout esp_flash_read_id() returns.
//
// # Usage
//
//	info, err := chipinfo.Read()
//	if err != nil {
//		println("chipinfo:", err.Error())
//	} else {
//		println(info.Model.String(), "rev", info.Major, ".", info.Minor,
//			"mac", info.MACString(), "flash", info.FlashID)
//	}
//
//	// Only the flash ID (issues RDID): 0x852018 -> Puya, 16 MiB.
//	id, err := chipinfo.FlashID()
//
// # Backends
//
// A bare-metal build reads the eFuse registers directly and issues RDID on
// the chip's flash host controller (the SPI1 user transaction, with the
// caches suspended around it exactly like the ROM flash primitives the
// pkg/esp/internal/flash wrappers use). Every other build - host vet/test,
// gopls - keeps the honest stub and returns ErrUnsupported.
//
// Reading eFuse includes the ESP32-S3 v0.0 ECO0 quirk IDF's efuse_hal.c
// works around: when the wafer minor version reads 0 and the block version
// is v1.1, the major version field was in use for something else, so the
// decoded revision is 0.0.
//
// # Errors
//
// The package reports its own conditions as sentinels (match with
// errors.Is): ErrUnsupported on a host build and ErrFlashID when the flash
// does not answer the RDID command (an all-zero or all-ones response, or a
// controller that never went idle).
package chipinfo

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// Model identifies the ESP32 chip model. The values are esp_chip_model_t
// from ESP-IDF's esp_chip_info.h, so a printed model id matches IDF tooling.
type Model uint8

const (
	ModelESP32C3  Model = 5  // ESP32-C3
	ModelESP32S3  Model = 9  // ESP32-S3
	ModelESP32S31 Model = 32 // ESP32-S31
)

// String returns the human-readable model name, "INVALID" for an unknown
// value.
func (m Model) String() string {
	switch m {
	case ModelESP32C3:
		return "ESP32-C3"
	case ModelESP32S3:
		return "ESP32-S3"
	case ModelESP32S31:
		return "ESP32-S31"
	}
	return "INVALID"
}

// Info is one snapshot of the chip identity: the eFuse fields plus the SPI
// flash JEDEC ID.
type Info struct {
	// Model is the chip model this binary was built for.
	Model Model
	// Major and Minor are the eFuse wafer version fields
	// (WAFER_VERSION_MAJOR / WAFER_VERSION_MINOR); "v0.2" is 0, 2.
	Major uint32
	Minor uint32
	// MAC is the 48-bit factory base MAC address (eFuse BLK1 bits 0..47,
	// the byte order esp_efuse_mac_get_default() and esptool return).
	// MACString formats it.
	MAC [6]byte
	// Package is the eFuse PKG_VERSION field - the chip package variant
	// (0 = QFN56 and 1 = PICO-1 on the ESP32-S3).
	Package uint32
	// FlashID is the SPI flash JEDEC ID: manufacturer<<16 | memory
	// type<<8 | capacity (e.g. 0x852018 = Puya, 16 MiB).
	FlashID uint32
}

// Revision returns the wafer revision in the esp_chip_info_t encoding:
// major*100 + minor (v0.2 -> 2, v1.2 -> 102).
func (i Info) Revision() uint32 { return i.Major*100 + i.Minor }

// MACString formats the base MAC as aa:bb:cc:dd:ee:ff.
func (i Info) MACString() string {
	const hex = "0123456789abcdef"
	var b [17]byte
	for n, v := range i.MAC {
		o := n * 3
		b[o] = hex[v>>4]
		b[o+1] = hex[v&0xF]
		if n < len(i.MAC)-1 {
			b[o+2] = ':'
		}
	}
	return string(b[:])
}

// ErrUnsupported reports a chipinfo read on a build without the eFuse and
// flash register backends (a host build).
var ErrUnsupported = esperr.New("esp/chipinfo: unsupported on this target")

// ErrFlashID reports an RDID command that did not produce a JEDEC ID: the
// flash returned all zeroes or all ones (no device answering) or the flash
// host controller never went idle.
var ErrFlashID = esperr.New("esp/chipinfo: flash RDID failed")

// Read returns the chip identity: the eFuse fields plus the flash JEDEC ID.
// The flash part issues one RDID command with the caches suspended, so call
// it outside timing-critical sections.
func Read() (Info, error) {
	info, err := readEFuse()
	if err != nil {
		return Info{}, err
	}
	id, err := flashID()
	if err != nil {
		return Info{}, err
	}
	info.FlashID = id
	return info, nil
}

// FlashID issues the SPI flash RDID (0x9F) command and returns the 24-bit
// JEDEC ID as manufacturer<<16 | memory type<<8 | capacity (the layout
// esp_flash_read_id() uses). It returns ErrFlashID when the flash does not
// answer.
func FlashID() (uint32, error) { return flashID() }

// macFromWords assembles the 48-bit factory base MAC from the eFuse words
// MAC_0 (BLK1 bits 0..31) and MAC_1 (BLK1 bits 32..47). The MAC field is
// listed in the eFuse table from bit 40 down to bit 0
// (efuse/esp32s3/esp_efuse_table.c:695-700), and the blob read emits the
// chunks in that order (esp_efuse_utility_fill_buff), so mac[0] is bits
// 40..47 and mac[5] bits 0..7 - the byte order esptool's read_mac prints
// and esp_efuse_mac_get_default() returns. MAC_1 bits 16..31 are unused.
func macFromWords(w0, w1 uint32) [6]byte {
	return [6]byte{
		byte(w1 >> 8), byte(w1),
		byte(w0 >> 24), byte(w0 >> 16), byte(w0 >> 8), byte(w0),
	}
}

// decodeFlashID turns the 24-bit MISO word of the RDID command into the
// JEDEC ID layout above. The controller's data buffer holds the first byte
// received in its low byte (manufacturer, then memory type, then capacity),
// and memspi_host_read_id_hs (memspi_host_driver.c:93) reorders the same
// three bytes into mfg<<16 | type<<8 | capacity.
func decodeFlashID(raw uint32) (uint32, error) {
	id := raw & 0xFFFFFF
	if id == 0 || id == 0xFFFFFF {
		return 0, ErrFlashID
	}
	mfg := id & 0xFF
	typ := (id >> 8) & 0xFF
	cap := (id >> 16) & 0xFF
	return mfg<<16 | typ<<8 | cap, nil
}
