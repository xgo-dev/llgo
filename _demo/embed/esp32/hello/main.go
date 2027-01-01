package main

import "github.com/xgo-dev/llgo/_demo/embed/cwrap"

func myprint(s *cwrap.Char) {
	for i := 0; i < int(cwrap.Strlen(s)); i++ {
		WriteByte(byte(cwrap.Index(s, i)))
	}
}

func main() {
	for {
		myprint(cwrap.Str("hello world\x00"))
		sleep(1)
	}
}
