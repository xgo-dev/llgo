//go:build llgo && baremetal && (esp32c3 || esp32s3 || esp32s31)

package flash

import (
	"sync"
	"unsafe"
)

type romFlash struct {
	mu sync.Mutex
}

var defaultDev = &romFlash{}

// Default returns the chip's internal SPI flash device.
func Default() Device { return defaultDev }

func (*romFlash) SectorSize() uint32 { return SectorSize }

func (f *romFlash) Read(offset uint32, dst []byte) error {
	if len(dst) == 0 {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if cFlashRead(offset, unsafe.Pointer(&dst[0]), uint32(len(dst))) != 0 {
		return ErrFlashIO
	}
	return nil
}

func (f *romFlash) Write(offset uint32, src []byte) error {
	if len(src) == 0 {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if cFlashWrite(offset, unsafe.Pointer(&src[0]), uint32(len(src))) != 0 {
		return ErrFlashIO
	}
	return nil
}

func (f *romFlash) EraseSector(sector uint32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cFlashEraseSector(sector) != 0 {
		return ErrFlashIO
	}
	return nil
}
