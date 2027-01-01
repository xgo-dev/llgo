package main

import (
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	println("wifi-s31: start")
	if err := wifi.Setup(); err != nil {
		println("wifi-s31: setup failed:", err.Error())
		return
	}
	println("wifi-s31: setup ok")
}
