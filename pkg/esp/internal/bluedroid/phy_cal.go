//go:build llgo && baremetal && esp32s31

// PHY calibration persistence: the working-IDF boot stores the RF
// calibration record once (full calibration) and reuses it on every later
// boot (partial calibration). The baremetal link had the record dropped,
// so every boot ran full RF calibration and its per-boot variance showed
// up as the radio working on some boots and staying invisible on others.
// The record lives raw in the phy partition (0xf000, one 4 KiB sector) -
// the same region IDF reserves for phy data - with the board MAC inside
// the record acting as the validity gate, so a stale or foreign record is
// rejected by the C caller.
package bluedroid

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/flash"
	"unsafe"
)

//export llgo_phy_cal_flash_read
func phyCalFlashRead(off uint32, dst *uint8, length int32) int32 {
	dev := flash.Default()
	if dev == nil || dst == nil || length <= 0 {
		return -1
	}
	buf := make([]byte, length)
	if err := dev.Read(off, buf); err != nil {
		return -1
	}
	d := unsafeSlice(dst, length)
	copy(d, buf)
	return 0
}

//export llgo_phy_cal_flash_write
func phyCalFlashWrite(off uint32, src *uint8, length int32) int32 {
	dev := flash.Default()
	if dev == nil || src == nil || length <= 0 {
		return -1
	}
	sector := dev.SectorSize()
	start := off / sector * sector
	if err := dev.EraseSector(start / sector); err != nil {
		return -1
	}
	buf := make([]byte, length)
	s := unsafeSlice(src, length)
	copy(buf, s)
	if err := dev.Write(off, buf); err != nil {
		return -1
	}
	return 0
}

func unsafeSlice(p *uint8, n int32) []byte {
	/* the blob passes caller-controlled lengths; a bad one must not panic
	 * (a panic kills the task goroutine and hangs bluedroid_init) */
	if n <= 0 || int(n) > 65536 {
		println("phy: unsafeSlice bad n, pnil=", p == nil)
		return nil
	}
	return unsafe.Slice(p, int(n))
}
