package main

import (
	"github.com/xgo-dev/llgo/_demo/embed/cwrap"
	_ "github.com/xgo-dev/llgo/_demo/embed/targetsbuild/C"
)

func main() {
	defer cwrap.Printf(cwrap.Str("defer 1\n\x00"))
	defer cwrap.Printf(cwrap.Str("defer 2\n\x00"))
	var counter int = 1

	if counter > 0 {
		defer cwrap.Printf(cwrap.Str("defer in if\n\x00"))
	} else {
		defer cwrap.Printf(cwrap.Str("defer in else\n\x00"))
	}

	for i := 0; i < 3; i++ {
		defer cwrap.Printf(cwrap.Str("defer in loop %d\n\x00"), i)
	}
	panic("panic occured")
}
