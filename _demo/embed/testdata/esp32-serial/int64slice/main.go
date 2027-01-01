package main

import "github.com/xgo-dev/llgo/_demo/embed/cwrap"

func main() {
	s := "hello"
	var idx int64 = 1
	tail := s[idx:]
	if len(tail) == 4 && tail[0] == 'e' && tail[1] == 'l' && tail[2] == 'l' && tail[3] == 'o' {
		cwrap.Printf(cwrap.Str("slice64 ok\n\x00"))
	} else {
		cwrap.Printf(cwrap.Str("slice64 bad\n\x00"))
	}
}
