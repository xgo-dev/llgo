// Minimal BT-only program: importing pkg/esp/bt alone must link on the S31
// flash profile. It is the smallest reproduction of a BT-only link pulling
// in WiFi-only symbols from the bluedroid glue.
package main

import "github.com/xgo-dev/llgo/pkg/esp/bt"

var sink bool

func main() {
	if sink {
		if err := bt.Init(); err != nil {
			println(err.Error())
		}
	}
}
