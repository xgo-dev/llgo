package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

// idleWait blocks the caller on a channel while a helper goroutine sleeps, so
// the scheduler has no runnable work and can enter automatic light sleep.
func idleWait(d time.Duration) {
	done := make(chan struct{})
	go func() {
		time.Sleep(d)
		close(done)
	}()
	<-done
}

func dumpStats(tag string) pm.Stats {
	st := pm.GetStats()
	println("blepm:", tag, "ls", st.LightSleep, "sleeps", int(st.LightSleeps),
		"ms", int(st.LightSleepMs), "freq", st.FreqMHz)
	return st
}

func main() {
	println("blepm: start")
	if err := ble.Init(); err != nil {
		println("blepm: Init failed:", err.Error())
		return
	}
	println("blepm: init ok backend=", ble.Backend())
	sub := ble.Subscribe(ble.EvAdvDone, ble.EvError)
	if _, err := ble.StartAdvertising(ble.AdvParams{Name: "llgo-ble-pm", IntervalMs: 100}); err != nil {
		println("blepm: StartAdvertising failed:", err.Error())
		return
	}
	var ev ble.Event
	if err := sub.NextInto(&ev, 5000); err != nil || ev.Status != 0 {
		println("blepm: adv event failed status=", ev.Status, "err=", err)
		return
	}
	println("blepm: adv ok")
	if err := pm.Configure(pm.Config{MaxFreqMHz: 240, MinFreqMHz: 80, LightSleep: true}); err != nil {
		println("blepm: pm configure failed:", err.Error())
		return
	}
	before := dumpStats("idle-start")
	println(pm.DumpLocks())
	idleWait(10 * time.Second)
	after := dumpStats("idle-end")
	println("blepm: sleeps delta", int(after.LightSleeps-before.LightSleeps),
		"ms delta", int(after.LightSleepMs-before.LightSleepMs))
	if after.LightSleeps > before.LightSleeps {
		println("blepm: BLE+PM OK")
	} else {
		println("blepm: BLE+PM NO_SLEEP")
	}
	if err := ble.StopAdvertising(); err != nil {
		println("blepm: StopAdvertising failed:", err.Error())
	} else {
		println("blepm: adv stop ok")
	}
	// Let the controller enter sleep again, then deinit while it sleeps:
	// Deinit must wake the controller before disabling it.
	idleWait(1 * time.Second)
	if err := ble.Deinit(); err != nil {
		println("blepm: Deinit failed:", err.Error())
	} else {
		println("blepm: deinit ok")
	}
	println(pm.DumpLocks())
	println("blepm: DONE")
}
