package main

import (
	"time"

	espnet "github.com/xgo-dev/llgo/pkg/esp/net"
	"github.com/xgo-dev/llgo/pkg/esp/pm"
	"github.com/xgo-dev/llgo/pkg/esp/wifi"
)

// peer is a LAN host running an HTTP server (python3 -m http.server 18080).
const peer = "192.168.1.101"

var evSub *wifi.Subscription

func drainEvents(tag string) {
	for {
		ev, err := evSub.Next(0)
		if err != nil {
			break
		}
		println("pmdemo:", tag, "event kind", int(ev.Kind), "aux", int(ev.Aux), "ip", wifi.IPString(ev.IP))
	}
}

func connectWifi() bool {
	if err := wifi.Setup(); err != nil {
		println("pmdemo: setup failed:", err.Error())
		return false
	}
	if err := wifi.EventsRegister(); err != nil {
		println("pmdemo: events register failed:", err.Error())
		return false
	}
	if err := wifi.SetModeSTA(); err != nil {
		println("pmdemo: mode failed:", err.Error())
		return false
	}
	if err := wifi.Start(); err != nil {
		println("pmdemo: start failed:", err.Error())
		return false
	}
	var target wifi.ApInfo
	found := false
	for tries := 0; tries < 20 && !found; tries++ {
		if rc := wifi.ScanFill(); rc != 0 {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		aps, err := wifi.ScanFetch(16)
		if err == nil {
			for _, ap := range aps {
				if ap.SsidString() == wifiSSID {
					target, found = ap, true
					break
				}
			}
		}
		if !found {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !found {
		println("pmdemo: ssid not found")
		return false
	}
	for tries := 0; tries < 20 && !wifi.BssListHas(target.Bssid); tries++ {
		_ = wifi.ScanFill()
		time.Sleep(100 * time.Millisecond)
	}
	wifi.LockBSSID(target.Bssid, int(target.Channel))
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("pmdemo: sta config failed:", err.Error())
		return false
	}
	wifi.SetSweepDwell(250)
	wifi.AuthTimerStretch(true)
	println("pmdemo: target ch", int(target.Channel), "rssi", int(target.Rssi))
	evSub = wifi.Subscribe(wifi.EvStaConnected, wifi.EvStaDisconnected, wifi.EvGotIP)
	guard := wifi.NewDirectConnectGuard(target.Bssid, int(target.Channel))
	defer guard.Close()
	deadline := time.Now().Add(30 * time.Second)
	var ip uint32
	if rc := guard.Arm(); rc != 0 {
		println("pmdemo: direct connect rc", int(rc))
	}
	for ip == 0 && time.Now().Before(deadline) {
		for {
			ev, err := evSub.Next(0)
			if err != nil {
				break
			}
			if ev.Kind == wifi.EvGotIP && ev.IP != 0 {
				ip = ev.IP
				break
			}
			if ev.Kind == wifi.EvStaDisconnected {
				println("pmdemo: disconnected reason", ev.Aux)
			}
		}
		if ip != 0 {
			break
		}
		if rc, rearmed := guard.Poll(3000); rearmed {
			println("pmdemo: rearm rc", int(rc))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ip == 0 {
		println("pmdemo: no ip")
		return false
	}
	println("pmdemo: GOT_IP", wifi.IPString(ip))
	return true
}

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

func udpPing() int64 {
	start := time.Now()
	udp, err := espnet.DialUDP(nil, &espnet.Addr{IP: espnet.IPv4(192, 168, 1, 101), Port: 18081})
	if err != nil {
		println("pmdemo: udp dial failed:", err.Error())
		return -1
	}
	defer udp.Close()
	_ = udp.SetDeadline(1000)
	if _, err := udp.Write([]byte("ping-udp")); err != nil {
		println("pmdemo: udp write failed:", err.Error())
		return -1
	}
	var buf [64]byte
	if _, err := udp.Read(buf[:]); err != nil {
		println("pmdemo: udp read failed:", err.Error(), "ms", time.Since(start).Milliseconds())
		return -1
	}
	return time.Since(start).Milliseconds()
}

// idleUDP sleeps 1 s between UDP echo round trips: the D6 scenario where the
// CPU light-sleeps between the periodic traffic bursts.
func idleUDP(rounds int) {
	for i := 0; i < rounds; i++ {
		time.Sleep(1 * time.Second)
		println("pmdemo: udp", i, "ms", udpPing())
	}
}

func dumpStats(tag string) pm.Stats {
	st := pm.GetStats()
	println("pmdemo:", tag, "ls", st.LightSleep, "sleeps", int(st.LightSleeps),
		"ms", int(st.LightSleepMs), "freq", st.FreqMHz, "switches", int(st.Switches))
	return st
}

func httpGet() {
	start := time.Now()
	conn, err := espnet.Dial(espnet.IPv4(192, 168, 1, 101), 18080, 5000)
	if err != nil {
		println("pmdemo: http dial failed:", err.Error(), "ms", time.Since(start).Milliseconds())
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(5000)
	req := "GET / HTTP/1.0\r\nHost: " + peer + "\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		println("pmdemo: http write failed:", err.Error())
		return
	}
	var buf [128]byte
	n, err := conn.Read(buf[:])
	if err != nil {
		println("pmdemo: http read failed:", err.Error())
		return
	}
	line := string(buf[:n])
	for i := 0; i < len(line); i++ {
		if line[i] == '\n' {
			line = line[:i]
			break
		}
	}
	println("pmdemo: HTTP OK", line, "ms", time.Since(start).Milliseconds())
}

func roundTrip() int64 {
	start := time.Now()
	conn, err := espnet.Dial(espnet.IPv4(192, 168, 1, 101), 18080, 5000)
	if err != nil {
		println("pmdemo: rt dial failed:", err.Error())
		return -1
	}
	defer conn.Close()
	_ = conn.SetDeadline(5000)
	req := "GET / HTTP/1.0\r\nHost: " + peer + "\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		println("pmdemo: rt write failed:", err.Error())
		return -1
	}
	var buf [64]byte
	if _, err := conn.Read(buf[:]); err != nil {
		println("pmdemo: rt read failed:", err.Error())
		return -1
	}
	return time.Since(start).Milliseconds()
}

func waitGotIP(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ev, err := evSub.Next(1000)
		if err != nil {
			continue
		}
		println("pmdemo: reconnect event kind", int(ev.Kind), "aux", int(ev.Aux))
		if ev.Kind == wifi.EvGotIP {
			return true
		}
	}
	return false
}

// listenCase reconfigures listen_interval, re-associates (SetSTA only writes
// the station config; the association picks it up on reconnect), then times
// HTTP round trips under MAX_MODEM.
func listenCase(listen uint16, mode wifi.PowerSaveMode, n int) {
	if err := wifi.SetListenInterval(listen); err != nil {
		println("pmdemo: set listen failed:", err.Error())
		return
	}
	if err := wifi.SetSTA(wifiSSID, wifiPass); err != nil {
		println("pmdemo: restat failed:", err.Error())
		return
	}
	_ = wifi.Disconnect()
	time.Sleep(200 * time.Millisecond)
	if err := wifi.Connect(); err != nil {
		println("pmdemo: connect failed:", err.Error())
		return
	}
	if !waitGotIP(20 * time.Second) {
		println("pmdemo: reconnect timeout")
		return
	}
	if err := wifi.SetPowerSave(mode); err != nil {
		println("pmdemo: set ps failed:", err.Error())
		return
	}
	ps, _ := wifi.GetPowerSave()
	println("pmdemo: listen", int(wifi.GetListenInterval()), "ps", ps.String())
	for i := 0; i < n; i++ {
		println("pmdemo: rt", int(listen), i, "ms", roundTrip())
	}
}

func main() {
	println("pmdemo: start")
	if !connectWifi() {
		return
	}
	dumpStats("connected-before-ps")
	println(pm.DumpLocks())
	// Prime the ARP cache for peer while the radio is still fully awake; the
	// first packet to a new host otherwise has to resolve ARP over the air.
	httpGet()

	if err := wifi.SetPowerSave(wifi.PowerSaveMinModem); err != nil {
		println("pmdemo: set ps failed:", err.Error())
		return
	}
	if mode, err := wifi.GetPowerSave(); err == nil {
		println("pmdemo: ps", mode.String())
	}
	if err := pm.Configure(pm.Config{MaxFreqMHz: 320, MinFreqMHz: 80, LightSleep: true}); err != nil {
		println("pmdemo: pm configure failed:", err.Error())
		return
	}
	before := dumpStats("idle-start")
	println(pm.DumpLocks())
	idleUDP(8)
	after := dumpStats("idle-end")
	drainEvents("idle")
	println("pmdemo: idle sleeps delta", int(after.LightSleeps-before.LightSleeps),
		"ms delta", int(after.LightSleepMs-before.LightSleepMs))
	httpGet()
	if after.LightSleeps > before.LightSleeps {
		println("pmdemo: WIFI+PM OK")
	} else {
		println("pmdemo: WIFI+PM NO_SLEEP")
	}

	// MAX_MODEM with listen_interval 3 vs 10: the longer interval wakes less
	// often, so each round trip waits longer for the next beacon.
	listenCase(3, wifi.PowerSaveMaxModem, 3)
	listenCase(10, wifi.PowerSaveMaxModem, 3)
	listenCase(3, wifi.PowerSaveMaxModem, 3)

	// Leaving modem sleep re-acquires the NoLightSleep lock.
	if err := wifi.SetPowerSave(wifi.PowerSaveNone); err != nil {
		println("pmdemo: set ps none failed:", err.Error())
	}
	dumpStats("ps-none")
	if err := wifi.SetPowerSave(wifi.PowerSaveMinModem); err != nil {
		println("pmdemo: set ps min failed:", err.Error())
	}
	dumpStats("ps-min-again")
	idleWait(3 * time.Second)
	dumpStats("idle-again")
	httpGet()
	println("pmdemo: DONE")
}
