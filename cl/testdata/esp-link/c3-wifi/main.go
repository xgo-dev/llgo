// Minimal ESP32-C3 WiFi + lwIP link program: exercises the C3 radio wrappers
// and the IDF v6.1.1 C3 archives.
package main

import (
	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

var sink bool

func main() {
	if sink {
		if err := wifi.Setup(); err != nil {
			println(err.Error())
		}
	}
}
