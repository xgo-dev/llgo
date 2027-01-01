package main

import "github.com/xgo-dev/llgo/pkg/esp/wifi"

func main() {
	println("wifi: setup")
	if err := wifi.Setup(); err != nil {
		println("wifi: setup:", err.Error())
		return
	}
	println("wifi: setup ok")
}
