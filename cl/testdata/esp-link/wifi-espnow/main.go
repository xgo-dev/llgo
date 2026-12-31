// Minimal S31 WiFi + ESP-NOW link program: exercises the radio wrappers,
// the IDF net80211/pp/core/espnow archives and the shared bluedroid OSAL.
package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/espnow"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

var sink bool

func main() {
	if sink {
		if err := wifi.Setup(); err != nil {
			println(err.Error())
		}
		if err := espnow.Init(); err != nil {
			println(err.Error())
		}
	}
}
