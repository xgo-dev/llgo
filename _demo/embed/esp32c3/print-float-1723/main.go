package main

import "github.com/xgo-dev/llgo/_demo/embed/cwrap"

func main() {
	println("go", 0)
	cwrap.Fflush(nil)
	cwrap.Printf(cwrap.Str("f=%f\n\x00"), 1.1)
}
