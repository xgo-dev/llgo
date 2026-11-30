// C3 gate sequence. Each gate prints one fixed marker line; per-gate emu
// logs land in the session artifacts (wifi-osal-c3/logs/).
//
//	gate W1  esp_wifi_init returns ESP_OK with the OSAL table installed
//	gate W2  set_mode(STA) + start, WIFI_EVENT_STA_START reaches Go
//	gate W3  scan -> SCAN_DONE -> non-empty AP records
//	gate W4  connect + DHCP over the pp data plane
package main

import (
	"espwifirawc3/osal"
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
			osal.Pl("wifi-raw-c3: event id=" + i32s(int32(ev.ID)) + "\n")
		case <-deadline:
			return osal.Event{}, false
		}
	}
}


// i32s renders a decimal int32 (println replacements below use it: the
// runtime println path drops bytes, osal.Pl does not).
func i32s(v int32) string {
	neg := v < 0
	u := uint32(v)
	if neg {
		u = uint32(-v)
	}
	var d [11]byte
	i := len(d)
	for {
		i--
		d[i] = byte('0' + u%10)
		u /= 10
		if u == 0 {
			break
		}
	}
	if neg {
		i--
		d[i] = '-'
	}
	return string(d[i:])
}

func main() {
	osal.Boot()
	osal.Pl("wifi-raw-c3: boot\n")
	osal.IntrInit()
	osal.Pl("wifi-raw-c3: gate W1 init\n")
	if rc := osal.WifiInit(); rc != 0 {
		osal.Pl("wifi-raw-c3: GATE W1 FAIL rc=" + i32s(rc) + "\n")
		return
	}
	osal.Pl("wifi-raw-c3: GATE W1 OK\n")

	osal.Pl("wifi-raw-c3: gate W2 start sta\n")
	if rc := osal.WifiSetMode(osal.ModeSTA); rc != 0 {
		osal.Pl("wifi-raw-c3: GATE W2 FAIL set_mode rc=" + i32s(rc) + "\n")
		return
	}
	if rc := osal.WifiStart(); rc != 0 {
		osal.Pl("wifi-raw-c3: GATE W2 FAIL start rc=" + i32s(rc) + "\n")
		return
	}
	if _, ok := waitEvent(osal.EvStaStart, 30*time.Second); !ok {
		osal.Pl("wifi-raw-c3: GATE W2 FAIL no STA_START event\n")
		return
	}
	osal.Pl("wifi-raw-c3: GATE W2 OK\n")

	// Mirror the S31 gate sequence between STA_START and the scan command:
	// the netstack buffer callbacks (esp_wifi_internal_tx refuses to send
	// until s_netstack_ref is filled), power-save off, the six g_ic ops
	// slots copied from pp_wdev_funcs (the scan path dereferences this
	// family; our probe reads pp_wdev_funcs+0x4d0 as 0), and the default
	// scan timing 120/360/30 at g_ic+0x42c/0x430/0x434 (IDF carries these
	// from wifi_default; a zero scan-timing arbitration never advances the
	// channel schedule). All four steps are chip-generic blob behavior the
	// S31 demo proved necessary for gate3.
	osal.Pl("wifi-raw-c3: netstack reg rc=" + i32s(osal.NetstackRegister()) + "\n")
	osal.Pl("wifi-raw-c3: set ps none rc=" + i32s(osal.WifiSetPs(0)) + "\n")
	osal.GicOpsProbe()
	// Channel-walk budget: the connect op's total budget is 1080 ms and its
	// per-channel dwell follows g_ic+0x42c, so 14 channels need <= 77 ms each
	// to finish inside the budget - at 120 ms the walk times out mid-list and
	// the completion path (scan_done -> connect match) never runs.
	osal.ProbeGicWrite(0x42c, 60)
	osal.ProbeGicWrite(0x430, 360)
	osal.ProbeGicWrite(0x434, 30)
	// Table-state dumps before the scan command (S31 shape): the wdev funcs
	// window, the coexist dispatch table and the g_ic ops slots. The C3
	// probe reads pp_wdev_funcs+0x4d0 as 0 where the S31 run had a code
	// pointer - these dumps say which slots the C3 blob left unfilled.
	osal.WdevWinDump()
	osal.CoexistFuncsDump()
	osal.GicDump()

	osal.Pl("wifi-raw-c3: gate W3 scan\n")
	// Go-timer health probe (the S31 gate flow carries the same probe):
	// if the runtime tick (SYSTIMER via the device override) is dead, this
	// sleep never completes and every waitEvent deadline silently never
	// fires - exactly the shape of a scan that starts and then says nothing.
	tp0 := time.Now()
	time.Sleep(200 * time.Millisecond)
	osal.Pl("wifi-raw-c3: sleep dt_ms=" + i32s(int32(int64(time.Since(tp0)/time.Millisecond))) + "\n")
	runtime.Gosched()
	if rc := osal.WifiScanStart(0, false, false); rc != 0 {
		osal.Pl("wifi-raw-c3: GATE W3 FAIL scan_start rc=" + i32s(rc) + "\n")
		return
	}
	if _, ok := waitEvent(osal.EvScanDone, 45*time.Second); !ok {
		osal.EventHistogram()
		osal.Pl("wifi-raw-c3: GATE W3 FAIL no SCAN_DONE event\n")
		return
	}
	n, rc := osal.WifiScanGetApNum()
	if rc != 0 {
		osal.Pl("wifi-raw-c3: GATE W3 FAIL get_ap_num rc=" + i32s(rc) + "\n")
		return
	}
	osal.Pl("wifi-raw-c3: scan ap num=" + i32s(int32(n)) + "\n")
	// W4 experiment (report §三 hypothesis 4): the blob's connect matches
	// against its internal scan table; reading the records out may consume
	// it. Keep the records unread here so the table survives into connect -
	// the AP list prints from get_ap_num alone.
	if n == 0 {
		osal.Pl("wifi-raw-c3: GATE W3 FAIL no APs\n")
		return
	}
	osal.Pl("wifi-raw-c3: GATE W3 OK (ap num=" + i32s(int32(n)) + ", records left in place)\n")

	// W4: connect to the emu's user-net AP and lease an address over the pp
	// data plane. The S31 demo's gate4 shape: the blob carries no
	// supplicant, so the emu AP runs open auth (run-emu.sh EMU_WIFI_OPEN=1)
	// and an empty password associates; DHCP then ships Ethernet frames
	// through esp_wifi_internal_tx (the blob has no TCP/IP of its own).
	osal.Pl("wifi-raw-c3: gate W4 connect\n")
	// Table state at connect time: the vendor's connect matches instantly
	// against a table that already holds the AP (a beacon lands between
	// start and connect); if our table reads zero here the FAST-scan match
	// has nothing to hit and degrades into the full walk.
	if n2, rc2 := osal.WifiScanGetApNum(); rc2 == 0 {
		osal.Pl("wifi-raw-c3: table at connect=" + i32s(int32(n2)) + "\n")
	}
	osal.AllocRing()
	osal.WifiSetSTAConfig("myssid", "")
	if rc := osal.WifiConnect(); rc != 0 {
		osal.Pl("wifi-raw-c3: GATE W4 FAIL connect rc=" + i32s(rc) + "\n")
		return
	}
	if _, ok := waitEvent(osal.EvStaConnected, 90*time.Second); !ok {
		osal.CnxStateDump()
		osal.EventHistogram()
		hits, args := osal.TxHits()
		osal.Pl("wifi-raw-c3: txcb hits=" + i32s(int32(hits)) +
			" arg0=" + i32s(int32(args[0])) + " arg1=" + i32s(int32(args[1])) + "\n")
		tbl := osal.CbtableProbe()
		osal.Pl("wifi-raw-c3: cbtbl base=" + i32s(int32(tbl[0])) + " rx=" + i32s(int32(tbl[1])) + " tx=" + i32s(int32(tbl[2])) + "\n")
		rom := osal.RomProbe()
		osal.Pl("wifi-raw-c3: romprobe tx=" + i32s(int32(rom[0])) + " recyc=" + i32s(int32(rom[1])) + " rxcore=" + i32s(int32(rom[2])) + " ppreg=" + i32s(int32(rom[3])) + "\n")
		osal.Pl("wifi-raw-c3: GATE W4 FAIL no STA_CONNECTED\n")
		return
	}
	osal.Pl("wifi-raw-c3: GATE W4 OK (association)\n")

	osal.RxRegister()
	osal.TxRegister()
	mac, _ := osal.WifiGetMac(osal.IF_STA)
	ip, ok := osal.DhcpRequest(mac, 6)
	if !ok {
		osal.CnxStateDump()
		osal.TimerStats()
		osal.Pl("wifi-raw-c3: GATE W4 FAIL no dhcp lease\n")
		return
	}
	osal.Pl("wifi-raw-c3: GATE W4 OK (dhcp ip=" +
		i32s(int32(ip[0])) + "." + i32s(int32(ip[1])) + "." +
		i32s(int32(ip[2])) + "." + i32s(int32(ip[3])) + ")\n")

	osal.Pl("wifi-raw-c3: done (W1-W4 probe)\n")
}
