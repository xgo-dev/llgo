package main

import (
	_ "unsafe"

	"github.com/xgo-dev/llgo/_demo/embed/cwrap"
)

//go:linkname WriteByte C.board_uart_write_char
func WriteByte(b byte)

//go:linkname sleep C.sleep
func sleep(c cwrap.Int)
