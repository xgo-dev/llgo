// P1b gate sequence. Each gate prints one fixed marker line; per-gate emu
// logs land in the session artifacts (wifi-osal/logs/).
//
//	gate1  esp_wifi_init returns ESP_OK with the OSAL table installed
//	gate2  set_mode(STA) + start, WIFI_EVENT_STA_START reaches Go
//	gate3  scan -> SCAN_DONE -> non-empty AP records
//	gate4  (best effort) connect to the emu gateway AP + DHCP
package main

import (
	"espwifiraw/osal"
	"runtime"
	"time"
)

func waitEvent(id int32, timeout time.Duration) (osal.Event, bool) {
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-osal.Events():
			if ev.ID == id {
				return ev, true
			}
			println("wifi-raw: event id=", int(ev.ID))
		case <-deadline:
			return osal.Event{}, false
		}
	}
}

func hex32(v uint32) string {
	const digits = "0123456789abcdef"
	s := make([]byte, 10)
	s[0], s[1] = '0', 'x'
	for i := 0; i < 8; i++ {
		s[9-i] = digits[int(v>>uint(4*i)&0xf)]
	}
	return string(s)
}

func main() {
	osal.Boot()
	println("wifi-raw: boot")
	osal.IntrInit()
	println("wifi-raw: gate1 init")
	if rc := osal.WifiInit(); rc != 0 {
		println("wifi-raw: GATE1 FAIL rc=", rc)
		return
	}
	println("wifi-raw: GATE1 OK")

	println("wifi-raw: gate2 start sta")
	if rc := osal.WifiSetMode(osal.ModeSTA); rc != 0 {
		println("wifi-raw: GATE2 FAIL set_mode rc=", rc)
		return
	}
	if rc := osal.WifiStart(); rc != 0 {
		println("wifi-raw: GATE2 FAIL start rc=", rc)
		return
	}
	if _, ok := waitEvent(osal.EvStaStart, 15*time.Second); !ok {
		println("wifi-raw: GATE2 FAIL no STA_START event")
		return
	}
	println("wifi-raw: GATE2 OK")
	// IDF's STA_START default handler (wifi_default.c wifi_start) registers
	// the netstack buffer callbacks here; the ROM's esp_wifi_internal_tx
	// refuses to send until s_netstack_ref is filled.
	println("wifi-raw: netstack reg rc=", int(osal.NetstackRegister()))
	println("wifi-raw: set ps none rc=", int(osal.WifiSetPs(0)))

	osal.WdevWinDump()
	osal.GicDump()
	osal.GicOpsProbe()
	println("wifi-raw: gate3 scan")
	tp0 := time.Now()
	time.Sleep(100 * time.Millisecond)
	println("wifi-raw: clock dt_us=", int64(time.Since(tp0)/time.Microsecond))
	{
		e0 := osal.EspTimerUsForProbe()
		time.Sleep(100 * time.Millisecond)
		println("wifi-raw: osal esp_timer dt_us=", int64(osal.EspTimerUsForProbe()-e0))
	}
	// Arbitration probe: IDF's g_ic carries the default scan timing
	// (120/360/30 at +0x42c/+0x430/+0x434); ours is zero. Pure numeric
	// fields, safe to mirror.
	osal.ProbeGicWrite(0x42c, 120)
	osal.ProbeGicWrite(0x430, 360)
	osal.ProbeGicWrite(0x434, 30)
	// Give the pp task a chance to run before the scan parse window: on IDF
	// the pp task outranks the caller and preempts immediately, while the
	// cooperative fiber runtime only switches at yield points.
	runtime.Gosched()
	if rc := osal.WifiScanStart(0, false, false); rc != 0 {
		println("wifi-raw: GATE3 FAIL scan_start rc=", rc)
		return
	}
	if _, ok := waitEvent(osal.EvScanDone, 30*time.Second); !ok {
		osal.EventHistogram()
		osal.TimerStats()
		println("wifi-raw: GATE3 FAIL no SCAN_DONE event")
		return
	}
	n, rc := osal.WifiScanGetApNum()
	if rc != 0 {
		println("wifi-raw: GATE3 FAIL get_ap_num rc=", rc)
		return
	}
	println("wifi-raw: scan ap num=", int(n))
	aps, rc := osal.WifiScanGetApRecords(n)
	if rc != 0 || len(aps) == 0 {
		println("wifi-raw: GATE3 FAIL records rc=", rc>>16)
		return
	}
	for i, ap := range aps {
		ssid := ""
		for _, c := range ap.SSID {
			if c == 0 {
				break
			}
			ssid += string(rune(c))
		}
		println("wifi-raw: ap[", i, "] ssid=", ssid, " ch=", int(ap.Channel), " rssi=", int(ap.RSSI))
	}
	println("wifi-raw: GATE3 OK")
	osal.CnxStateDump()

	println("wifi-raw: gate4 connect (best effort)")
	osal.TimerTraceSet(true)
	// The emu user-net gateway AP: open/WPA2 by emu default; the S31 blob
	// ships no supplicant, so WPA handshakes stop at the 4-way exchange.
	osal.WifiSetSTAConfig("myssid", "")
	rc2 := osal.WifiConnect()
	println("wifi-raw: gate4 connect rc=", int(rc2))
	if rc2 != 0 {
		println("wifi-raw: GATE4 FAIL connect rc=", rc2)
		return
	}
	println("wifi-raw: gate4 waiting for STA_CONNECTED")
	// One-shot state probe 5 s in: the connect command struct (wifi_nvs_get)
	// and the scan table the connect process matches against.
	go func() {
		time.Sleep(5 * time.Second)
		osal.CnxStateDump()
	}()
	if _, ok := waitEvent(osal.EvStaConnected, 20*time.Second); !ok {
		println("wifi-raw: GATE4 FAIL no STA_CONNECTED")
		osal.CnxStateDump()
		osal.EventHistogram()
		return
	}
	println("wifi-raw: GATE4 OK (association)")

	// Gate 4's second half: DHCP over the pp data plane. The blob has no
	// TCP/IP; the client in osal/dhcp.go ships Ethernet frames through
	// ROM esp_wifi_internal_tx and polls the ppRegisterRxCallback mailbox.
	osal.RxRegister()
	osal.TxRegister()
	tbl := osal.CbtableProbe()
	println("wifi-raw: cbtbl base=", hex32(tbl[0]), " rx-slot=", hex32(tbl[1]), " tx-slot=", hex32(tbl[2]))
	mac, _ := osal.WifiGetMac(osal.IF_STA)
	rom := osal.RomProbe()
	println("wifi-raw: rom probe tx-slot=", hex32(rom[0]), " recycle-slot=", hex32(rom[1]),
		" rx-core=", hex32(rom[2]), " ppReg=", hex32(rom[3]))
	println("wifi-raw: wdev 24=0x", hex32(osal.ProbeWdevRead(0x24)), " 38=0x", hex32(osal.ProbeWdevRead(0x38)),
		" poke:", int(osal.ProbeWdevWrite(0x24, 1)), int(osal.ProbeWdevWrite(0x38, 1)),
		" now 24=0x", hex32(osal.ProbeWdevRead(0x24)), " 38=0x", hex32(osal.ProbeWdevRead(0x38)))
	println("wifi-raw: gate4b dhcp discover")
	ip, ok := osal.DhcpRequest(mac, 6)
	if !ok {
		println("wifi-raw: GATE4 FAIL no dhcp lease")
		osal.TimerStats()
		hits, args := osal.TxHits()
		println("wifi-raw: txcb hits=", int(hits), " args=", hex32(args[0]), " ", hex32(args[1]), " ", hex32(args[2]), " ", hex32(args[3]))
		tbl = osal.CbtableProbe()
		println("wifi-raw: cbtbl base=", hex32(tbl[0]), " rx-slot=", hex32(tbl[1]), " tx-slot=", hex32(tbl[2]))
		g := osal.TxguardProbe()
		println("wifi-raw: txguard p90=", hex32(g[0]), " p90+0f8=", hex32(g[1]),
			" f68=", hex32(g[2]), " f5c=", hex32(g[3]))
		osal.CnxStateDump()
		return
	}
	println("wifi-raw: GATE4 OK (dhcp ip=", int(ip[0]), ".", int(ip[1]), ".", int(ip[2]), ".", int(ip[3]), ")")

	println("wifi-raw: done")
}
