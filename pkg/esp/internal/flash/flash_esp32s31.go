//go:build llgo && baremetal && esp32s31

package flash

import (
	"sync"
	"unsafe"
)

const (
	LLGoPackage = "link"
	LLGoFiles   = "_wrap/flash_esp32s31.c"
)

//go:linkname cFlashRead C.llgo_esp_flash_read
func cFlashRead(offset uint32, dst unsafe.Pointer, n uint32) int32

//go:linkname cFlashWrite C.llgo_esp_flash_write
func cFlashWrite(offset uint32, src unsafe.Pointer, n uint32) int32

//go:linkname cFlashEraseSector C.llgo_esp_flash_erase_sector
func cFlashEraseSector(sector uint32) int32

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
