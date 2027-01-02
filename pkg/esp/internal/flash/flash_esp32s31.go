//go:build llgo && baremetal && esp32s31

package flash

import "unsafe"

//go:linkname cFlashRead C.llgo_esp_flash_read_esp32s31
func cFlashRead(offset uint32, dst unsafe.Pointer, n uint32) int32

//go:linkname cFlashWrite C.llgo_esp_flash_write_esp32s31
func cFlashWrite(offset uint32, src unsafe.Pointer, n uint32) int32

//go:linkname cFlashEraseSector C.llgo_esp_flash_erase_sector_esp32s31
func cFlashEraseSector(sector uint32) int32
