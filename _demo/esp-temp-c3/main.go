// The register-level temperature sensor smoke test for the ESP32-C3
// baremetal backend: Install → Start, then one ReadMilliC per second for
// twenty seconds, then Stop → Uninstall. Everything prints in integer
// milli-degrees - the baremetal println path has no float formatting, and
// the readings stay inspectable as ints.
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/temp"
)

func main() {
	println("=== esp32c3 baremetal pkg/esp/temp probe ===")

	if err := temp.Install(temp.DefaultOpts()); err != nil {
		println("FAIL Install:", err.Error())
		return
	}
	println("T0 install ok")

	if err := temp.Start(); err != nil {
		println("FAIL Start:", err.Error())
		return
	}
	println("T1 start ok")

	prev := int32(0)
	prevValid := false
	bad := 0
	for i := 1; i <= 20; i++ {
		milli, err := temp.ReadMilliC()
		if err != nil {
			println("FAIL read", i, ":", err.Error())
			return
		}
		if milli == -4095000 {
			println("FAIL read", i, ": raw -4095 sentinel leaked")
			return
		}
		jump := int32(0)
		if prevValid {
			jump = milli - prev
			if jump < 0 {
				jump = -jump
			}
			if jump > 2000 {
				bad++
			}
		}
		println("T", i, "milliC=", milli, "delta=", jump)
		prev = milli
		prevValid = true
		time.Sleep(time.Second)
	}

	if bad != 0 {
		println("FAIL", bad, "adjacent jumps exceeded 2000 milliC")
		return
	}
	if err := temp.Stop(); err != nil {
		println("FAIL Stop:", err.Error())
		return
	}
	if err := temp.Uninstall(); err != nil {
		println("FAIL Uninstall:", err.Error())
		return
	}
	println("DONE 20 reads ok, no jumps over 2C")
}
