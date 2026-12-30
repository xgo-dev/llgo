package main

import (
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

func main() {
	println("s3 wifi demo start")

	println("calling wifi.Setup")
	if err := wifi.Setup(); err != nil {
		println("FAIL wifi.Setup:", err.Error())
		return
	}
	if err := wifi.EventsRegister(); err != nil {
		println("FAIL wifi.EventsRegister:", err.Error())
		return
	}
	println("calling PrintVersion")
	_ = wifi.PrintVersion()
	println("PrintVersion done")

	if err := wifi.SetModeSTA(); err != nil {
		println("FAIL wifi.SetModeSTA:", err.Error())
		return
	}

	println("calling Start")
	staSub := wifi.Subscribe(wifi.EvStaStart)
	if err := wifi.Start(); err != nil {
		println("FAIL wifi.Start:", err.Error())
		return
	}
	_, err := staSub.Next(5000)
	println("Start event wait done, err=", err)
	staSub.Close()

	if mac, err := wifi.GetMAC(); err == nil {
		println("MAC:", formatMAC(mac))
	}

	println("calling Scan")
	time.Sleep(200 * time.Millisecond)
	scanSub := wifi.Subscribe(wifi.EvScanDone)
	println("scan sub ok")
	if err := wifi.ScanStart(false); err != nil {
		println("FAIL ScanStart:", err.Error())
		return
	}
	println("scan started")
	for {
		ev, err := scanSub.Next(12000)
		if err != nil {
			println("FAIL scan wait:", err.Error())
			return
		}
		println("scan ev", ev.Kind)
		if ev.Kind == wifi.EvScanDone {
			break
		}
	}
	aps, err := wifi.ScanFetch(16)
	if err != nil {
		println("FAIL ScanFetch:", err.Error())
		return
	}
	println("SCAN count=", len(aps))
	for i := range aps {
		println("AP:", aps[i].SsidString(), "ch=", aps[i].Channel, "rssi=", aps[i].Rssi, "auth=", aps[i].AuthMode)
	}

	if wifiSSID == "" {
		println("NO creds — stop after scan")
		return
	}

	gotIPSub := wifi.Subscribe(wifi.EvGotIP, wifi.EvStaDisconnected)
	defer gotIPSub.Close()
	if err := wifi.SetSTA(wifiSSID, wifiPassword); err != nil {
		println("FAIL wifi.SetSTA:", err.Error())
		return
	}
	if err := wifi.Connect(); err != nil {
		println("FAIL wifi.Connect:", err.Error())
		return
	}

	var ip uint32
	for attempt := 0; attempt < 3 && ip == 0; attempt++ {
		ev, err := gotIPSub.Next(15000)
		if err != nil {
			println("FAIL wait EvGotIP:", err.Error())
			return
		}
		if ev.Kind == wifi.EvGotIP {
			ip = ev.IP
			break
		}
		if ev.Kind == wifi.EvStaDisconnected {
			println("disconnected, retrying, reason=", ev.Aux)
			_ = wifi.Connect()
		}
	}
	if ip == 0 {
		println("FAIL no IP")
		return
	}
	println("CONNECTED IP=", wifi.IPString(ip))
	time.Sleep(2 * time.Second)
	println("s3 wifi demo done")
}

func formatMAC(m [6]uint8) string {
	const hex = "0123456789abcdef"
	var b [17]byte
	for i := range 6 {
		if i > 0 {
			b[i*3-1] = ':'
		}
		b[i*3] = hex[m[i]>>4]
		b[i*3+1] = hex[m[i]&0xf]
	}
	return string(b[:])
}
