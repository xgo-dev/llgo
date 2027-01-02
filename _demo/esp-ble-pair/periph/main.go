// ESP32-S3 bare-metal BLE peripheral for the GATT/pairing pair demo.
package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/ble"
)

const (
	svcUUID = 0xfff0
	valUUID = 0xfff1
	wrUUID  = 0xfff2
)

func printBonds(tag string) {
	peers, err := ble.BondedPeers()
	if err != nil {
		println("pair-periph: bonds", tag, "failed:", err.Error())
		return
	}
	println("pair-periph: bonds", tag, "=", len(peers))
}

func main() {
	println("pair-periph: start")
	if err := ble.Init(); err != nil {
		println("pair-periph: Init failed:", err.Error())
		return
	}
	println("pair-periph: init ok backend=", ble.Backend())
	printBonds("at-init")
	if err := ble.PrintVersion(); err != nil {
		println("pair-periph: PrintVersion failed:", err.Error())
	}

	// NoInputNoOutput + bond gives a deterministic just-works pairing and
	// stores the keys in NVS for a later reconnect.
	if err := ble.SetSecurityParams(ble.SecurityParams{
		IoCap: ble.IoCapNoInputNoOutput,
		Bond:  true,
		MITM:  false,
	}); err != nil {
		println("pair-periph: SetSecurityParams failed:", err.Error())
		return
	}
	svc, val, wr := ble.UUID16(svcUUID), ble.UUID16(valUUID), ble.UUID16(wrUUID)
	if err := ble.AddService(svc, 8); err != nil {
		println("pair-periph: AddService failed:", err.Error())
		return
	}
	if err := ble.AddCharacteristic(svc, val, ble.PropRead|ble.PropWrite|ble.PropNotify); err != nil {
		println("pair-periph: AddCharacteristic val failed:", err.Error())
		return
	}
	if err := ble.AddCharacteristic(svc, wr, ble.PropRead|ble.PropWrite); err != nil {
		println("pair-periph: AddCharacteristic wr failed:", err.Error())
		return
	}
	if err := ble.CommitServices(); err != nil {
		println("pair-periph: CommitServices failed:", err.Error())
		return
	}
	hval, err := ble.LocalHandle(val)
	if err != nil {
		println("pair-periph: LocalHandle val failed:", err.Error())
		return
	}
	hwr, err := ble.LocalHandle(wr)
	if err != nil {
		println("pair-periph: LocalHandle wr failed:", err.Error())
		return
	}
	println("pair-periph: handles val=", hval, "wr=", hwr)
	if err := ble.WriteCharValue(hval, []byte("hello-from-s3")); err != nil {
		println("pair-periph: WriteCharValue val failed:", err.Error())
		return
	}
	if err := ble.WriteCharValue(hwr, []byte("write-me")); err != nil {
		println("pair-periph: WriteCharValue wr failed:", err.Error())
		return
	}

	sub := ble.Subscribe(ble.EvPeriphConnect, ble.EvPeriphDisconnect, ble.EvCharWrite,
		ble.EvSubscribed, ble.EvAdvDone, ble.EvError)
	if _, err := ble.StartAdvertising(ble.AdvParams{Name: "llgo-s3-pair", IntervalMs: 60}); err != nil {
		println("pair-periph: StartAdvertising failed:", err.Error())
		return
	}
	var ev ble.Event
	subscribed := false
	for {
		if err := sub.NextInto(&ev, 5000); err != nil {
			println("pair-periph: adv wait failed:", err.Error())
			return
		}
		if ev.Kind == ble.EvAdvDone {
			println("pair-periph: adv ok status=", ev.Status)
			break
		}
	}

	for i := 0; i < 600; i++ {
		// Drain pending events; the hardware level-2 BT ISR keeps the
		// controller serviced while this loop sleeps between polls.
		for {
			if err := sub.NextInto(&ev, 0); err != nil {
				break
			}
			switch ev.Kind {
			case ble.EvPeriphConnect:
				println("pair-periph: CONNECT conn=", ev.ConnID, "addr=", ble.AddrString(ev.Addr))
				printBonds("connect")
				if err := ble.RequestSecurity(ev.ConnID); err != nil {
					println("pair-periph: RequestSecurity failed:", err.Error())
				}
			case ble.EvSubscribed:
				println("pair-periph: SUBSCRIBED handle=", ev.AttHandle, "cccd=", ev.Status)
				subscribed = ev.AttHandle == hval && ev.Status&1 != 0
				if subscribed {
					if err := ble.Notify(ev.ConnID, hval, []byte("notify-from-s3")); err != nil {
						println("pair-periph: Notify failed:", err.Error())
					} else {
						println("pair-periph: notify sent")
					}
				}
			case ble.EvCharWrite:
				println("pair-periph: WRITE handle=", ev.AttHandle, "len=", ev.DataLen, "data=", string(ev.DataBytes()))
				// A bonded peer may already have CCCD=1 restored at connect, so
				// its SubscribeChar write may not emit EvSubscribed. Trigger a
				// notification on a write to the notifying characteristic so the
				// central can verify the notify path deterministically.
				if ev.AttHandle == hval && subscribed {
					if err := ble.Notify(ev.ConnID, hval, []byte("notify-from-s3")); err != nil {
						println("pair-periph: Notify failed:", err.Error())
					} else {
						println("pair-periph: notify sent")
					}
				}
			case ble.EvPeriphDisconnect:
				println("pair-periph: DISCONNECT reason=", ble.DisconnectReasonName(ev.Status))
				subscribed = false
				printBonds("disconnect")
				if _, err := ble.StartAdvertising(ble.AdvParams{Name: "llgo-s3-pair", IntervalMs: 60}); err != nil {
					println("pair-periph: re-advertise failed:", err.Error())
				}
			case ble.EvAdvDone:
				println("pair-periph: ADVDONE status=", ev.Status, "op=", ev.OpID)
			case ble.EvError:
				println("pair-periph: ERR status=", ev.Status, "op=", ev.OpID)
			}
		}
		if i%25 == 24 {
			println("pair-periph: alive i=", i)
		}
		time.Sleep(200 * time.Millisecond)
	}
	printBonds("at-end")
	println("pair-periph: DONE")
}
