// ESP32-S31 OTA demo.
//
// v1 (the default build) connects to WiFi, fetches a deliberately corrupted
// image from /app-bad.bin and confirms it is rejected without switching the
// boot slot, then fetches /app-v2.bin, applies it, and reboots. v2 (built
// with -tags ota_v2) prints its status, calls MarkAppValid and exits.
// -tags ota_v2_noconfirm builds v2 without MarkAppValid to exercise the
// bootloader's rollback behaviour.
package main

import (
	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/ota"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	println("OTA-DEMO boot", demoVersion)
	dev, err := ota.DefaultDevice()
	if err != nil {
		println("OTA FAIL DefaultDevice:", err.Error())
		return
	}
	st, err := ota.GetStatus(dev)
	if err != nil {
		println("OTA FAIL GetStatus:", err.Error())
		return
	}
	printStatus(st)

	if demoVersion == "v2" {
		if skipConfirm {
			println("OTA-DEMO v2: skipping MarkAppValid (rollback test)")
		} else if err := ota.MarkAppValid(dev); err != nil {
			println("OTA FAIL MarkAppValid:", err.Error())
			return
		} else {
			println("OTA-DEMO v2: MarkAppValid OK")
		}
		if st2, err := ota.GetStatus(dev); err == nil {
			printStatus(st2)
		}
		println("OTA-DEMO v2 PASS running=", st.Running.Label)
		return
	}

	if wifiSSID == "" {
		println("OTA-DEMO v1: no creds_local.go; status-only run")
		return
	}
	ip, ok := connectWiFi()
	if !ok {
		return
	}
	println("OTA-DEMO WiFi up ip=", wifi.IPString(ip))
	println("OTA-DEMO base URL:", otaBaseURL)

	// 1. A corrupted image must be rejected and must not change otadata.
	badURL := otaBaseURL + "/app-bad.bin"
	_, err = ota.Update(dev, badURL, nil)
	if err == nil {
		println("OTA FAIL: corrupted image was accepted")
		return
	}
	println("OTA-DEMO v1: bad image rejected:", err.Error())
	st2, err := ota.GetStatus(dev)
	if err != nil {
		println("OTA FAIL GetStatus after bad image:", err.Error())
		return
	}
	printStatus(st2)

	// 2. Apply the good image into the inactive slot and reboot.
	goodURL := otaBaseURL + "/app-v2.bin"
	res, err := ota.Update(dev, goodURL, nil)
	if err != nil {
		println("OTA FAIL Update:", err.Error())
		return
	}
	println("OTA-DEMO v1: updated target=", res.Target.Label,
		"len=", int(res.Image.Length), "bootSeq=", int(res.BootSeq),
		"descVersion=", res.Image.AppDesc.Version)
	println("OTA-DEMO v1: target sector offset=", hex32(res.Target.Offset))
	println("OTA-DEMO v1: restarting into", res.Target.Label)
	if err := ota.Restart(); err != nil {
		println("OTA FAIL Restart:", err.Error())
	}
	for {
	}
}

func printStatus(st *ota.Status) {
	println("OTA status: running=", st.Running.Label, "offset=", hex32(st.Running.Offset),
		"size=", int(st.Running.Size))
	if st.HasRunningDesc {
		println("OTA status: running app version=", st.RunningDesc.Version,
			"project=", st.RunningDesc.ProjectName, "idf=", st.RunningDesc.IDFVersion)
	} else {
		println("OTA status: running partition has no readable app descriptor")
	}
	if st.ActiveOTAData >= 0 {
		println("OTA status: otadata sector=", st.ActiveOTAData,
			"seq=", int(st.OTASeq), "state=", int(st.OTAState))
	} else {
		println("OTA status: otadata has no valid entry")
	}
	if st.HasTarget {
		println("OTA status: next update target=", st.Target.Label, "offset=", hex32(st.Target.Offset))
	} else {
		println("OTA status: no inactive OTA slot")
	}
}

func connectWiFi() (uint32, bool) {
	if err := wifi.Setup(); err != nil {
		println("OTA FAIL wifi.Setup:", err.Error())
		return 0, false
	}
	if err := wifi.EventsRegister(); err != nil {
		println("OTA FAIL wifi.EventsRegister:", err.Error())
		return 0, false
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("OTA FAIL wifi.SetModeSTA:", err.Error())
		return 0, false
	}
	startSub := wifi.Subscribe(wifi.EvStaStart)
	if err := wifi.Start(); err != nil {
		println("OTA FAIL wifi.Start:", err.Error())
		return 0, false
	}
	if _, err := startSub.Next(5000); err != nil {
		println("OTA FAIL wait EvStaStart:", err.Error())
		return 0, false
	}
	startSub.Close()
	println("OTA note: sta started")
	if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
		println("OTA FAIL wifi.SetSTA:", err.Error())
		return 0, false
	}
	sub := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer sub.Close()
	if err := wifi.Connect(); err != nil {
		println("OTA FAIL wifi.Connect:", err.Error())
		return 0, false
	}
	for attempt := 0; attempt < 20; attempt++ {
		ev, err := sub.Next(15000)
		if err == nil && ev.Kind == wifi.EvGotIP {
			return ev.IP, true
		}
		if err != nil {
			println("OTA note: waiting for IP timed out, reconnecting attempt=", int(attempt+1))
		} else {
			println("OTA note: sta disconnected, reconnecting attempt=", int(attempt+1))
		}
		_ = wifi.Connect()
	}
	println("OTA FAIL: no IP after retries")
	return 0, false
}

func hex32(v uint32) string {
	const digits = "0123456789abcdef"
	var b [10]byte
	b[0], b[1] = '0', 'x'
	for i := 0; i < 8; i++ {
		b[2+i] = digits[(v>>uint(28-4*i))&0xf]
	}
	return string(b[:])
}
