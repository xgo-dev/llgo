// Command esp-chipinfo-s3 prints the ESP32-S3 chip identity read through
// pkg/esp/chipinfo: the eFuse wafer revision and chip package version, the
// factory base MAC, and the SPI flash JEDEC ID obtained with the flash
// chip's RDID (0x9F) command.
//
// Build: llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/chipinfo"
)

// hex formats a 32-bit value as 0x... without the fmt package (the demo
// keeps the image lean); leading zero nibbles are dropped.
func hex(v uint32) string {
	const digits = "0123456789abcdef"
	var b [8]byte
	i := len(b) - 1
	for {
		b[i] = digits[v&0xF]
		v >>= 4
		if v == 0 || i == 0 {
			break
		}
		i--
	}
	return "0x" + string(b[i:])
}

func main() {
	println("=== esp-chipinfo-s3 ===")

	info, err := chipinfo.Read()
	if err != nil {
		println("FAIL chipinfo.Read:", err.Error())
		return
	}
	println("model:", info.Model.String())
	println("wafer version:", info.Major, ".", info.Minor, "revision", info.Revision())
	println("package:", info.Package)
	println("mac:", info.MACString())
	println("flash jedec id:", hex(info.FlashID))

	// FlashID alone issues the RDID command again: the two readings must
	// agree.
	id, err := chipinfo.FlashID()
	if err != nil {
		println("FAIL chipinfo.FlashID:", err.Error())
		return
	}
	println("flash jedec id (second read):", hex(id), "consistent:", id == info.FlashID)

	println("=== DONE ===")
}
