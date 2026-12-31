//go:build llgo && baremetal && esp32s31

package chipinfo

import _ "unsafe" // for go:linkname

//go:linkname cFlashID C.llgo_chipinfo_flash_id_esp32s31
func cFlashID(out *uint32) int32

// flashID issues the flash RDID command and decodes the three ID bytes.
// The C helper reports a controller that never went idle as a non-zero
// return; a no-answer response (all zeroes / all ones) is caught in
// decodeFlashID.
func flashID() (uint32, error) {
	var raw uint32
	if rc := cFlashID(&raw); rc != 0 {
		return 0, ErrFlashID
	}
	return decodeFlashID(raw)
}
