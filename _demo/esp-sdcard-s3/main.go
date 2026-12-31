// Command esp-sdcard-s3 probes pkg/esp/sdcard on the ESP32-S3: it brings an
// SD card up over SPI, prints its capacity, writes and reads back a block,
// and mounts a pkg/esp/fs filesystem on the first 1 MiB of the card.
//
// The pins below are the wiring documented in the demo README; adjust them
// to the socket on your board.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/fs"
	"github.com/xgo-dev/llgo/pkg/esp/sdcard"
	"github.com/xgo-dev/llgo/pkg/esp/spi"
)

const (
	pinMOSI = spi.Pin(11)
	pinMISO = spi.Pin(13)
	pinSCLK = spi.Pin(12)
	pinCS   = spi.Pin(10)

	fsBase = uint32(0)
	fsSize = uint32(1 << 20) // 1 MiB filesystem window at the start of the card
)

func pattern(i int) byte { return byte(i*7 + i/251 + 0x5a) }

func main() {
	println("=== esp32s3 sdcard probe ===")
	card, err := sdcard.Open(sdcard.Config{
		MOSI: pinMOSI, MISO: pinMISO, SCLK: pinSCLK, CS: pinCS,
		Freq: spi.Freq10MHz,
	})
	if err != nil {
		println("FAIL sdcard.Open:", err.Error())
		return
	}
	defer card.Close()
	println("S1 PASS blocks=", int(card.Blocks()), "blockSize=", int(card.BlockSize()),
		"highCap=", card.HighCapacity(), "capacityMiB=", int(card.Capacity()>>20))

	// S2: write/read round trip on the card's last block (outside the
	// filesystem window).
	lba := card.Blocks() - 1
	buf := make([]byte, card.BlockSize())
	for i := range buf {
		buf[i] = pattern(i)
	}
	if err := card.WriteBlocks(lba, buf); err != nil {
		println("S2 FAIL WriteBlocks:", err.Error())
		return
	}
	got := make([]byte, card.BlockSize())
	if err := card.ReadBlocks(lba, got); err != nil {
		println("S2 FAIL ReadBlocks:", err.Error())
		return
	}
	for i := range got {
		if got[i] != buf[i] {
			println("S2 FAIL mismatch at", i)
			return
		}
	}
	println("S2 PASS block", int(lba), "round trip")

	// S3: a filesystem in the first 1 MiB of the card. Mount first so an
	// already formatted card keeps its data; format only when unformatted.
	fsys, err := fs.Mount(card, fsBase, fsSize)
	if err == fs.ErrNotFormatted {
		if err := fs.Format(card, fsBase, fsSize); err != nil {
			println("S3 FAIL Format:", err.Error())
			return
		}
		fsys, err = fs.Mount(card, fsBase, fsSize)
	}
	if err != nil {
		println("S3 FAIL Mount:", err.Error())
		return
	}
	msg := "hello from esp32s3 sdcard"
	if f, err := fsys.Open("/hello.txt", fs.O_WRONLY|fs.O_CREATE|fs.O_TRUNC); err != nil {
		println("S3 FAIL Open write:", err.Error())
		return
	} else {
		if _, err := f.Write([]byte(msg)); err != nil {
			f.Close()
			println("S3 FAIL Write:", err.Error())
			return
		}
		if err := f.Close(); err != nil {
			println("S3 FAIL Close:", err.Error())
			return
		}
	}
	// Remount and read the file back.
	fsys2, err := fs.Mount(card, fsBase, fsSize)
	if err != nil {
		println("S3 FAIL remount:", err.Error())
		return
	}
	f, err := fsys2.Open("/hello.txt", fs.O_RDONLY)
	if err != nil {
		println("S3 FAIL Open read:", err.Error())
		return
	}
	rb := make([]byte, 64)
	n, rerr := f.Read(rb)
	f.Close()
	if rerr != nil && rerr != fs.ErrEOF {
		println("S3 FAIL Read:", rerr.Error())
		return
	}
	if string(rb[:n]) != msg {
		println("S3 FAIL content:", string(rb[:n]))
		return
	}
	println("S3 PASS fs file:", string(rb[:n]))
	println("=== ALL DONE (SDCARD PASS) ===")
}
