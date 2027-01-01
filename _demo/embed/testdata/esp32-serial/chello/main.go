package main

import "github.com/xgo-dev/llgo/_demo/embed/cwrap"

func main() {
	cwrap.Printf(cwrap.Str("Hello World\n\x00"))
}
