//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

// The bare-metal eFuse reader shared by the three targets: the register
// layouts live in the chip-tagged chipinfo_regs_*.go files, the window is
// the volatile mmio accessor.
package chipinfo

import "github.com/xgo-dev/llgo/pkg/esp/internal/mmio"

// readEFuse decodes the chip's eFuse identity from the live eFuse read
// registers. The ROM boot loads those registers before handing over to the
// application (the MAC and the chip revision come from them during boot),
// so no read command has to be issued - the same direct read the temp
// backend uses for its eFuse trim word.
func readEFuse() (Info, error) {
	return efuseRead(mmio.Read32), nil
}
