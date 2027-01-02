// Host-build tests for the wifi binding wrappers and the reconnect machine:
// the stub bindings are function values, so each test replaces the ones it
// needs with a scripted fake and drives every wrapper/state-machine path.
package wifi

import (
	"errors"
	"os"
	"testing"
	"time"
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

func TestMain(m *testing.M) {
	initSentinels()
	pollerStarted = true // keep Subscribe from spawning the poller goroutine
	os.Exit(m.Run())
}

func override[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func codeOf(err error) int32 {
	if err == nil {
		return 0
	}
	return esperr.Code(err)
}

func TestHostBindingDefaults(t *testing.T) {
	if glueABI() != glueABIVersion {
		t.Error("glueABI default mismatch")
	}
	if setup() != errUnsupported || eventsRegister() != errUnsupported ||
		printVersion() != errUnsupported || start() != errUnsupported ||
		stop() != errUnsupported || setMode(modeSTA) != errUnsupported {
		t.Error("control defaults wrong")
	}
	var b [64]uint8
	if setSTA(&b[0], 1, &b[0], 1) != errUnsupported || setAP(&b[0], 1, &b[0], 1, 1, 0, 1, 3) != errUnsupported {
		t.Error("config defaults wrong")
	}
	var i1, i2, i3, i4, i5 int32
	if getAPConfig(&b[0], 32, &i1, &i2, &i3, &i4, &i5) != errUnsupported {
		t.Error("getAPConfig default wrong")
	}
	if scanStart(1) != errUnsupported || scanStop() != errUnsupported {
		t.Error("scanStart/scanStop default wrong")
	}
	var ap ApInfo
	if scanFetch(&ap, 1, &i1) != errUnsupported {
		t.Error("scanFetch default wrong")
	}
	if setPowerSave(1) != errUnsupported || getPowerSave(&i1) != errUnsupported ||
		setMaxTxPower(80) != errUnsupported {
		t.Error("power defaults wrong")
	}
	if connect() != errUnsupported || disconnect() != errUnsupported || getIP() != 0 {
		t.Error("link defaults wrong")
	}
	var ip uint32
	if getAPIP(&ip) != errUnsupported {
		t.Error("getAPIP default wrong")
	}
	var st Station
	if apStaList(&st, 1, &i1) != errUnsupported || maxSTA() != MaxAPStations {
		t.Error("AP station defaults wrong")
	}
	if deauthSta(&b[0]) != errUnsupported {
		t.Error("deauthSta default wrong")
	}
	defaultSTA(&b[0], 32, &i1, &b[0], 64, &i2)
	finish()
	if heapFree() != 0 || heapInternalFree() != 0 || heapSpiramFree() != 0 || heapMin() != 0 {
		t.Error("heap defaults wrong")
	}
	var k, aux int32
	var mac uint8
	var aid uint16
	if poll(&k, &aux, &ip, &mac, &aid) != 0 {
		t.Error("poll default wrong")
	}
	if promProbe(1) != errUnsupported || txProbe() != errUnsupported ||
		lockBSSID(&b[0], 1) != errUnsupported || setMgmtRate(1) != errUnsupported {
		t.Error("probe defaults wrong")
	}
	if getMAC(&b[0]) != errUnsupported {
		t.Error("getMAC default wrong")
	}
	vTaskDelay(1)
	gosched()
}

func TestSetupAndWrappers(t *testing.T) {
	t.Run("abi mismatch", func(t *testing.T) {
		override(t, &glueABI, func() int32 { return 99 })
		err := Setup()
		if !errors.Is(err, ErrGlueABI) || codeOf(err) != 0x7F01 {
			t.Fatalf("Setup(abi mismatch) = %v", err)
		}
	})
	t.Run("setup error", func(t *testing.T) {
		override(t, &setup, func() int32 { return 0x3001 })
		if err := Setup(); codeOf(err) != 0x3001 {
			t.Fatalf("Setup = %v", err)
		}
	})
	t.Run("setup ok", func(t *testing.T) {
		override(t, &setup, func() int32 { return 0 })
		if err := Setup(); err != nil {
			t.Fatalf("Setup = %v", err)
		}
	})

	override(t, &eventsRegister, func() int32 { return 0x3001 })
	if err := EventsRegister(); codeOf(err) != 0x3001 {
		t.Fatalf("EventsRegister = %v", err)
	}
	override(t, &printVersion, func() int32 { return 0 })
	if err := PrintVersion(); err != nil {
		t.Fatalf("PrintVersion = %v", err)
	}
	for _, c := range []struct {
		name string
		fn   func() error
		want int32
	}{
		{"SetModeSTA", SetModeSTA, modeSTA},
		{"SetModeAP", SetModeAP, modeAP},
		{"SetModeAPSTA", SetModeAPSTA, modeAPSTA},
	} {
		var got int32 = -1
		override(t, &setMode, func(mode int32) int32 { got = mode; return 0 })
		if err := c.fn(); err != nil || got != c.want {
			t.Errorf("%s = %v mode=%d, want %d", c.name, err, got, c.want)
		}
	}
	override(t, &start, func() int32 { return 0 })
	if err := Start(); err != nil {
		t.Fatalf("Start = %v", err)
	}
	override(t, &stop, func() int32 { return 0 })
	if err := Stop(); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	override(t, &start, func() int32 { return 0x3002 })
	if err := Start(); codeOf(err) != 0x3002 {
		t.Fatalf("Start error = %v", err)
	}
	override(t, &stop, func() int32 { return 0x3003 })
	if err := Stop(); codeOf(err) != 0x3003 {
		t.Fatalf("Stop error = %v", err)
	}

	// ScanStart blocking flag mapping.
	var gotB int32 = -1
	override(t, &scanStart, func(b int32) int32 { gotB = b; return 0 })
	if err := ScanStart(true); err != nil || gotB != 1 {
		t.Fatalf("ScanStart(true) = %v b=%d", err, gotB)
	}
	if err := ScanStart(false); err != nil || gotB != 0 {
		t.Fatalf("ScanStart(false) = %v b=%d", err, gotB)
	}
	override(t, &scanStart, func(b int32) int32 { return 0x3002 })
	if err := ScanStart(false); codeOf(err) != 0x3002 {
		t.Fatalf("ScanStart error = %v", err)
	}
}

func TestScanFetch(t *testing.T) {
	if res, err := ScanFetch(0); err != nil || len(res) != 0 {
		t.Fatalf("ScanFetch(0) = %v, %v", res, err)
	}
	if res, err := ScanFetch(-3); err != nil || len(res) != 0 {
		t.Fatalf("ScanFetch(-3) = %v, %v", res, err)
	}
	override(t, &scanFetch, func(out *ApInfo, max int32, count *int32) int32 { return 0x3002 })
	if res, err := ScanFetch(5); res != nil || codeOf(err) != 0x3002 {
		t.Fatalf("ScanFetch error = %v, %v", res, err)
	}
	var gotMax int32
	override(t, &scanFetch, func(out *ApInfo, max int32, count *int32) int32 {
		gotMax = max
		copy(unsafe.Slice(out, int(max))[0].Ssid[:], "ap1")
		*count = 1
		return 0
	})
	res, err := ScanFetch(5)
	if err != nil || len(res) != 1 || res[0].SsidString() != "ap1" || gotMax != 5 {
		t.Fatalf("ScanFetch = %v, %v max=%d", res, err, gotMax)
	}
	// Over-limit request is clamped and reported alongside the prefix.
	res, err = ScanFetch(MaxScanResults + 5)
	if len(res) != 1 || codeOf(err) != 0x102 || gotMax != MaxScanResults {
		t.Fatalf("ScanFetch(over) = %v, %v max=%d", res, err, gotMax)
	}
}

func TestSsidString(t *testing.T) {
	a := ApInfo{}
	copy(a.Ssid[:], "llgo-ap")
	if got := a.SsidString(); got != "llgo-ap" {
		t.Fatalf("SsidString = %q", got)
	}
	full := ApInfo{}
	for i := range full.Ssid {
		full.Ssid[i] = 'x'
	}
	if got := full.SsidString(); len(got) != 33 {
		t.Fatalf("SsidString(full) len = %d", len(got))
	}
}

func TestScanStateMachine(t *testing.T) {
	t.Run("start error", func(t *testing.T) {
		override(t, &scanStart, func(b int32) int32 { return 0x3002 })
		if _, err := Scan(ScanOptions{TimeoutMs: 100}); codeOf(err) != 0x3002 {
			t.Fatalf("Scan = %v, want 0x3002", err)
		}
	})
	t.Run("done event", func(t *testing.T) {
		override(t, &scanStart, func(b int32) int32 {
			dispatch(Event{Kind: EvScanDone})
			return 0
		})
		override(t, &scanFetch, func(out *ApInfo, max int32, count *int32) int32 {
			*count = 0
			return 0
		})
		res, err := Scan(ScanOptions{TimeoutMs: 100})
		if err != nil || len(res) != 0 {
			t.Fatalf("Scan = %v, %v", res, err)
		}
	})
	t.Run("overflow skipped then done", func(t *testing.T) {
		override(t, &scanStart, func(b int32) int32 {
			dispatch(Event{Kind: EvOverflow})
			dispatch(Event{Kind: EvScanDone})
			return 0
		})
		override(t, &scanFetch, func(out *ApInfo, max int32, count *int32) int32 {
			*count = 0
			return 0
		})
		if _, err := Scan(ScanOptions{TimeoutMs: 100}); err != nil {
			t.Fatalf("Scan = %v", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		override(t, &vTaskDelay, func(uint32) {})
		override(t, &scanStart, func(b int32) int32 { return 0 })
		stopped := 0
		override(t, &scanStop, func() int32 { stopped++; return 0 })
		_, err := Scan(ScanOptions{TimeoutMs: 100})
		if !errors.Is(err, ErrTimeout) || codeOf(err) != 0x107 {
			t.Fatalf("Scan timeout = %v", err)
		}
		if stopped != 1 {
			t.Fatalf("Scan timeout called scanStop %d times, want 1", stopped)
		}
	})
	t.Run("unexpected event kind", func(t *testing.T) {
		override(t, &vTaskDelay, func(uint32) {})
		override(t, &scanStart, func(b int32) int32 {
			// Push a kind the scan subscription does not filter in.
			for _, s := range subscribers {
				s.ch <- Event{Kind: EvStaStart}
			}
			return 0
		})
		stopped := 0
		override(t, &scanStop, func() int32 { stopped++; return 0 })
		_, err := Scan(ScanOptions{TimeoutMs: 100})
		if !errors.Is(err, ErrTimeout) {
			t.Fatalf("Scan unexpected = %v, want ErrTimeout", err)
		}
		if stopped != 1 {
			t.Fatalf("Scan unexpected called scanStop %d times, want 1", stopped)
		}
	})
	t.Run("fetch error", func(t *testing.T) {
		override(t, &scanStart, func(b int32) int32 {
			dispatch(Event{Kind: EvScanDone})
			return 0
		})
		override(t, &scanFetch, func(out *ApInfo, max int32, count *int32) int32 { return 0x3006 })
		if _, err := Scan(ScanOptions{TimeoutMs: 100}); codeOf(err) != 0x3006 {
			t.Fatalf("Scan = %v, want 0x3006", err)
		}
	})
}

func TestSetSTA(t *testing.T) {
	if err := SetSTA(string(make([]byte, 33)), ""); codeOf(err) != 0x102 {
		t.Fatalf("SetSTA(long ssid) = %v", err)
	}
	if err := SetSTA("x", string(make([]byte, 65))); codeOf(err) != 0x102 {
		t.Fatalf("SetSTA(long pass) = %v", err)
	}
	var gotSSID, gotPass string
	var gotSL, gotPL int32
	override(t, &setSTA, func(ssid *uint8, ssidLen int32, pass *uint8, passLen int32) int32 {
		gotSSID = string(unsafe.Slice(ssid, int(ssidLen)))
		gotPass = string(unsafe.Slice(pass, int(passLen)))
		gotSL, gotPL = ssidLen, passLen
		return 0
	})
	if err := SetSTA("ssid", "password"); err != nil {
		t.Fatalf("SetSTA = %v", err)
	}
	if gotSSID != "ssid" || gotPass != "password" || gotSL != 4 || gotPL != 8 {
		t.Fatalf("setSTA args = %q/%q len=%d/%d", gotSSID, gotPass, gotSL, gotPL)
	}
	override(t, &setSTA, func(ssid *uint8, ssidLen int32, pass *uint8, passLen int32) int32 { return 0x3006 })
	if err := SetSTA("s", "p"); codeOf(err) != 0x3006 {
		t.Fatalf("SetSTA error = %v", err)
	}
}

func TestSetAPArgs(t *testing.T) {
	var gotSSID, gotPass string
	var gotChannel, gotHidden, gotMax, gotAuth int32
	override(t, &setAP, func(ssid *uint8, ssidLen int32, pass *uint8, passLen int32,
		channel int32, hidden int32, maxSTA int32, authMode int32) int32 {
		gotSSID = string(unsafe.Slice(ssid, int(ssidLen)))
		gotPass = string(unsafe.Slice(pass, int(passLen)))
		gotChannel, gotHidden, gotMax, gotAuth = channel, hidden, maxSTA, authMode
		return 0
	})
	if err := SetAP(APConfig{SSID: "ap", Hidden: true}); err != nil {
		t.Fatalf("SetAP = %v", err)
	}
	if gotSSID != "ap" || gotPass != "" || gotChannel != 1 || gotHidden != 1 || gotMax != DefaultMaxSTA || gotAuth != 0 {
		t.Fatalf("setAP args = %q/%q ch=%d hid=%d max=%d auth=%d", gotSSID, gotPass, gotChannel, gotHidden, gotMax, gotAuth)
	}
	override(t, &setAP, func(ssid *uint8, ssidLen int32, pass *uint8, passLen int32,
		channel int32, hidden int32, maxSTA int32, authMode int32) int32 {
		return 0x3005
	})
	if err := SetAP(APConfig{SSID: "ap"}); codeOf(err) != 0x3005 {
		t.Fatalf("SetAP error = %v", err)
	}
}

func TestAPQueries(t *testing.T) {
	override(t, &getAPConfig, func(ssid *uint8, ssidMax int32, ssidLen *int32,
		channel *int32, hidden *int32, maxSTA *int32, authMode *int32) int32 {
		copy(unsafe.Slice(ssid, int(ssidMax)), "myap")
		*ssidLen = 4
		*channel, *hidden, *maxSTA, *authMode = 6, 1, 2, int32(AuthWPA2PSK)
		return 0
	})
	cfg, err := GetAPConfig()
	if err != nil || cfg.SSID != "myap" || cfg.Channel != 6 || !cfg.Hidden || cfg.MaxSTA != 2 || cfg.AuthMode != AuthWPA2PSK {
		t.Fatalf("GetAPConfig = %+v, %v", cfg, err)
	}
	override(t, &getAPConfig, func(ssid *uint8, ssidMax int32, ssidLen *int32,
		channel *int32, hidden *int32, maxSTA *int32, authMode *int32) int32 {
		return 0x3005
	})
	if _, err := GetAPConfig(); codeOf(err) != 0x3005 {
		t.Fatalf("GetAPConfig error = %v", err)
	}

	override(t, &getAPIP, func(ip *uint32) int32 { *ip = 0x0104A8C0; return 0 })
	if ip, err := GetAPIP(); err != nil || ip != 0x0104A8C0 {
		t.Fatalf("GetAPIP = %#x, %v", ip, err)
	}
	override(t, &getAPIP, func(ip *uint32) int32 { return 0x3005 })
	if _, err := GetAPIP(); codeOf(err) != 0x3005 {
		t.Fatalf("GetAPIP error = %v", err)
	}

	// maxSTA() out of range falls back to MaxAPStations.
	var gotMax int32
	override(t, &maxSTA, func() int32 { return 0 })
	override(t, &apStaList, func(out *Station, max int32, count *int32) int32 {
		gotMax = max
		unsafe.Slice(out, int(max))[0].MAC = [6]uint8{1, 2, 3, 4, 5, 6}
		*count = 1
		return 0
	})
	sts, err := APStations()
	if err != nil || len(sts) != 1 || gotMax != MaxAPStations {
		t.Fatalf("APStations = %v, %v max=%d", sts, err, gotMax)
	}
	override(t, &maxSTA, func() int32 { return 100 })
	if _, err := APStations(); err != nil || gotMax != MaxAPStations {
		t.Fatalf("APStations(max=100) = %v max=%d", err, gotMax)
	}
	override(t, &maxSTA, func() int32 { return 5 })
	override(t, &apStaList, func(out *Station, max int32, count *int32) int32 { return 0x3005 })
	if _, err := APStations(); codeOf(err) != 0x3005 {
		t.Fatalf("APStations error = %v", err)
	}

	var gotMAC [6]uint8
	override(t, &deauthSta, func(mac *uint8) int32 {
		copy(gotMAC[:], unsafe.Slice(mac, 6))
		return 0
	})
	mac := [6]uint8{9, 8, 7, 6, 5, 4}
	if err := DeauthStation(mac); err != nil || gotMAC != mac {
		t.Fatalf("DeauthStation = %v mac=%v", err, gotMAC)
	}
	override(t, &deauthSta, func(mac *uint8) int32 { return 0x105 })
	if err := DeauthStation(mac); codeOf(err) != 0x105 {
		t.Fatalf("DeauthStation error = %v", err)
	}
}

func TestPowerAndLink(t *testing.T) {
	var gotPS int32
	override(t, &setPowerSave, func(ps int32) int32 { gotPS = ps; return 0 })
	if err := SetPowerSave(PowerSaveMaxModem); err != nil || gotPS != 2 {
		t.Fatalf("SetPowerSave = %v ps=%d", err, gotPS)
	}
	override(t, &setPowerSave, func(ps int32) int32 { return 0x3005 })
	if err := SetPowerSave(PowerSaveNone); codeOf(err) != 0x3005 {
		t.Fatalf("SetPowerSave error = %v", err)
	}
	override(t, &getPowerSave, func(ps *int32) int32 { *ps = 1; return 0 })
	if ps, err := GetPowerSave(); err != nil || ps != PowerSaveMinModem {
		t.Fatalf("GetPowerSave = %v, %v", ps, err)
	}
	override(t, &getPowerSave, func(ps *int32) int32 { return 0x3005 })
	if _, err := GetPowerSave(); codeOf(err) != 0x3005 {
		t.Fatalf("GetPowerSave error = %v", err)
	}

	var gotQ int32
	override(t, &setMaxTxPower, func(q int32) int32 { gotQ = q; return 0 })
	if err := SetMaxTxPower(60); err != nil || gotQ != 60 {
		t.Fatalf("SetMaxTxPower = %v q=%d", err, gotQ)
	}
	override(t, &setMaxTxPower, func(q int32) int32 { return 0x102 })
	if err := SetMaxTxPower(1); codeOf(err) != 0x102 {
		t.Fatalf("SetMaxTxPower error = %v", err)
	}

	override(t, &connect, func() int32 { return 0 })
	if err := Connect(); err != nil {
		t.Fatalf("Connect = %v", err)
	}
	override(t, &connect, func() int32 { return 0x3006 })
	if err := Connect(); codeOf(err) != 0x3006 {
		t.Fatalf("Connect error = %v", err)
	}
}

func TestDisconnectIntent(t *testing.T) {
	autoReconnect, userDisconnect = false, false
	t.Cleanup(func() { autoReconnect, userDisconnect = false, false })
	override(t, &disconnect, func() int32 { return 0 })
	if err := Disconnect(); err != nil || userDisconnect {
		t.Fatalf("Disconnect (machine off) = %v userDisconnect=%v", err, userDisconnect)
	}
	autoReconnect = true
	if err := Disconnect(); err != nil || !userDisconnect {
		t.Fatalf("Disconnect (machine on) = %v userDisconnect=%v", err, userDisconnect)
	}
	// A failed driver call drops the flag again.
	userDisconnect = false
	override(t, &disconnect, func() int32 { return 0x3006 })
	if err := Disconnect(); codeOf(err) != 0x3006 || userDisconnect {
		t.Fatalf("failed Disconnect = %v userDisconnect=%v", err, userDisconnect)
	}
}

func TestGetMACAndDefaultSTA(t *testing.T) {
	override(t, &getMAC, func(out *uint8) int32 {
		copy(unsafe.Slice(out, 6), []byte{1, 2, 3, 4, 5, 6})
		return 0
	})
	mac, err := GetMAC()
	if err != nil || mac != [6]uint8{1, 2, 3, 4, 5, 6} {
		t.Fatalf("GetMAC = %v, %v", mac, err)
	}
	override(t, &getMAC, func(out *uint8) int32 { return 0x3005 })
	if _, err := GetMAC(); codeOf(err) != 0x3005 || !errors.Is(err, &esperr.Error{Code: 0x3005}) {
		t.Fatalf("GetMAC error = %v", err)
	}

	override(t, &defaultSTA, func(ssid *uint8, ssidMax int32, ssidLen *int32,
		pass *uint8, passMax int32, passLen *int32) {
		copy(unsafe.Slice(ssid, int(ssidMax)), "home")
		copy(unsafe.Slice(pass, int(passMax)), "secret")
		*ssidLen, *passLen = 4, 6
	})
	s, p := DefaultSTA()
	if s != "home" || p != "secret" {
		t.Fatalf("DefaultSTA = %q, %q", s, p)
	}

	override(t, &getIP, func() uint32 { return 0x0104A8C0 })
	if got := GetIP(); got != 0x0104A8C0 {
		t.Fatalf("GetIP = %#x", got)
	}
	finished := 0
	override(t, &finish, func() { finished++ })
	Finish()
	if finished != 1 {
		t.Fatal("Finish did not call the binding")
	}
	override(t, &heapFree, func() uint32 { return 100 })
	override(t, &heapMin, func() uint32 { return 50 })
	override(t, &heapInternalFree, func() uint32 { return 60 })
	override(t, &heapSpiramFree, func() uint32 { return 70 })
	if HeapFree() != 100 || HeapMin() != 50 || HeapInternalFree() != 60 || HeapSpiramFree() != 70 {
		t.Fatal("heap wrapper values wrong")
	}
}

func TestIPStringTwoDigit(t *testing.T) {
	if got := IPString(0x0100000A); got != "10.0.0.1" {
		t.Fatalf("IPString = %q, want 10.0.0.1", got)
	}
}

func TestPollAndWaitEvent(t *testing.T) {
	// Poll forwards every field.
	override(t, &poll, func(kind, aux *int32, ip *uint32, mac *uint8, aid *uint16) int32 {
		*kind = EvGotIP
		*aux = 7
		*ip = 0x0104A8C0
		copy(unsafe.Slice(mac, 6), []byte{1, 2, 3, 4, 5, 6})
		*aid = 9
		return 1
	})
	var ev Event
	if n := Poll(&ev); n != 1 || ev.Kind != EvGotIP || ev.Aux != 7 || ev.IP != 0x0104A8C0 || ev.MAC[0] != 1 || ev.AID != 9 {
		t.Fatalf("Poll = %d %+v", n, ev)
	}

	override(t, &vTaskDelay, func(uint32) {})
	// Matching event on the first poll.
	override(t, &poll, func(kind, aux *int32, ip *uint32, mac *uint8, aid *uint16) int32 {
		*kind = EvStaStart
		return 1
	})
	if got, ok := WaitEventMs([]int32{EvStaStart}, 100); !ok || got.Kind != EvStaStart {
		t.Fatalf("WaitEventMs = %+v, %v", got, ok)
	}
	if got, ok := WaitEvent([]int32{EvStaStart}, 10); !ok || got.Kind != EvStaStart {
		t.Fatalf("WaitEvent = %+v, %v", got, ok)
	}
	// Unmatched events are consumed and the last is returned on timeout.
	override(t, &poll, func(kind, aux *int32, ip *uint32, mac *uint8, aid *uint16) int32 {
		*kind = EvStaConnected
		return 1
	})
	if got, ok := waitEvent([]int32{EvStaStart}, 200); ok || got.Kind != EvStaConnected {
		t.Fatalf("waitEvent unmatched = %+v, %v", got, ok)
	}
	// Empty mailbox times out with the zero event.
	override(t, &poll, func(kind, aux *int32, ip *uint32, mac *uint8, aid *uint16) int32 { return 0 })
	if got, ok := waitEvent([]int32{EvStaStart}, 100); ok || got != (Event{}) {
		t.Fatalf("waitEvent empty = %+v, %v", got, ok)
	}
}

func TestSubscriptionPaths(t *testing.T) {
	t.Run("next buffered", func(t *testing.T) {
		s := &Subscription{kinds: []EventKind{EvStaStart}, ch: make(chan Event, 1)}
		s.ch <- Event{Kind: EvStaStart}
		if ev, err := s.Next(0); err != nil || ev.Kind != EvStaStart {
			t.Fatalf("Next = %+v, %v", ev, err)
		}
	})
	t.Run("next waits then receives", func(t *testing.T) {
		override(t, &vTaskDelay, func(uint32) {})
		s := &Subscription{kinds: []EventKind{EvStaStart}, ch: make(chan Event, 1)}
		once := false
		override(t, &gosched, func() {
			if !once {
				once = true
				s.ch <- Event{Kind: EvStaStart}
			}
		})
		if ev, err := s.Next(200); err != nil || ev.Kind != EvStaStart {
			t.Fatalf("Next = %+v, %v", ev, err)
		}
	})
	t.Run("next timeout", func(t *testing.T) {
		override(t, &vTaskDelay, func(uint32) {})
		s := &Subscription{kinds: []EventKind{EvStaStart}, ch: make(chan Event, 1)}
		if _, err := s.Next(100); !errors.Is(err, ErrTimeout) {
			t.Fatalf("Next = %v, want ErrTimeout", err)
		}
	})
	t.Run("delivers filters", func(t *testing.T) {
		all := &Subscription{}
		if !all.delivers(EvStaStart) {
			t.Fatal("empty filter missed kind")
		}
		f := &Subscription{kinds: []EventKind{EvStaStart}}
		if !f.delivers(EvStaStart) || f.delivers(EvStaConnected) {
			t.Fatal("kind filter wrong")
		}
		if !f.delivers(EvOverflow) {
			t.Fatal("overflow not broadcast")
		}
	})
	t.Run("dispatch drops on full", func(t *testing.T) {
		s := &Subscription{kinds: []EventKind{EvStaStart}, ch: make(chan Event, 1)}
		s.ch <- Event{Kind: EvStaStart, Aux: 1}
		subscribers = append(subscribers, s)
		t.Cleanup(func() { subscribers = subscribers[:0] })
		dispatch(Event{Kind: EvStaStart, Aux: 2})
		if len(s.ch) != 1 {
			t.Fatalf("queue length = %d, want 1", len(s.ch))
		}
	})
}

func TestPollerStartsLazily(t *testing.T) {
	pollerStarted = false
	t.Cleanup(func() { pollerStarted = true })
	events := make(chan Event, 1)
	done := make(chan struct{})
	parked := make(chan struct{}, 1)
	override(t, &poll, func(kind, aux *int32, ip *uint32, mac *uint8, aid *uint16) int32 {
		select {
		case ev := <-events:
			*kind, *aux, *ip = ev.Kind, ev.Aux, ev.IP
			return 1
		default:
			return 0
		}
	})
	override(t, &vTaskDelay, func(uint32) {
		select {
		case <-done:
			parked <- struct{}{}
			select {} // park the poller after the test gets its event
		default:
			time.Sleep(time.Millisecond)
		}
	})
	s := Subscribe(EvStaStart)
	if !pollerStarted {
		t.Fatal("Subscribe did not mark the poller started")
	}
	events <- Event{Kind: EvStaStart, Aux: 5}
	ev, err := s.Next(2000)
	if err != nil || ev.Kind != EvStaStart || ev.Aux != 5 {
		t.Fatalf("poller event = %+v, %v", ev, err)
	}
	close(done)
	// The poller goroutine outlives the test: wait until it is parked inside
	// the stubbed vTaskDelay before the cleanup restores the function value,
	// or the restored no-op vTaskDelay lets it spin forever and pick up the
	// next test's vTaskDelay override.
	<-parked
	s.Close()
}

// reconnectHarness drives runReconnect one quantum at a time.
type reconnectHarness struct {
	t       *testing.T
	tick    chan struct{}
	release chan struct{}
}

func newReconnectHarness(t *testing.T, sub *Subscription) *reconnectHarness {
	t.Helper()
	h := &reconnectHarness{t: t, tick: make(chan struct{}), release: make(chan struct{})}
	override(t, &vTaskDelay, func(uint32) {
		h.tick <- struct{}{}
		<-h.release
	})
	override(t, &gosched, func() {})
	go runReconnect(sub)
	<-h.tick // goroutine is parked at the top of its first iteration
	return h
}

// step injects events for the current iteration, releases the quantum and
// waits until the loop reaches the next vTaskDelay (so the iteration's
// processing has finished).
func (h *reconnectHarness) step(events ...Event) {
	for _, ev := range events {
		// The subscription's channel is buffered; send without blocking.
		select {
		case h.sub().ch <- ev:
		default:
			h.t.Fatal("reconnect subscription channel full")
		}
	}
	h.release <- struct{}{}
	<-h.tick
}

func (h *reconnectHarness) sub() *Subscription {
	// runReconnect's subscription is the last one registered by the test.
	for i := len(subscribers) - 1; i >= 0; i-- {
		if subscribers[i] != nil && subscribers[i].kinds != nil &&
			len(subscribers[i].kinds) == 2 && subscribers[i].kinds[0] == EvStaDisconnected {
			return subscribers[i]
		}
	}
	return subscribers[len(subscribers)-1]
}

func TestRunReconnectStateMachine(t *testing.T) {
	autoReconnect, reconnectPhase, userDisconnect = true, ReconnIdle, false
	reconnectDelayMs = reconnectStartMs
	t.Cleanup(func() {
		autoReconnect, reconnectPhase, userDisconnect = false, ReconnIdle, false
		reconnectDelayMs = reconnectStartMs
	})
	override(t, &connect, func() int32 { return 0 })

	sub := Subscribe(EvStaDisconnected, EvGotIP)
	t.Cleanup(sub.Close)
	h := newReconnectHarness(t, sub)

	// Unexpected disconnect: schedule a backoff (200ms -> 2 quanta; one is
	// consumed in the same iteration) and double the next delay.
	reconnectDelayMs = 200
	h.step(Event{Kind: EvStaDisconnected, Aux: 2})
	if reconnectPhase != ReconnBackoff || reconnectDelayMs != 400 {
		t.Fatalf("after disconnect: phase=%v delay=%d", reconnectPhase, reconnectDelayMs)
	}
	// One quantum drains the countdown and issues the attempt.
	h.step()
	if reconnectPhase != ReconnConnecting {
		t.Fatalf("after countdown: phase=%v, want connecting", reconnectPhase)
	}

	// GotIP resets the episode.
	h.step(Event{Kind: EvGotIP})
	if reconnectPhase != ReconnIdle || reconnectDelayMs != reconnectStartMs {
		t.Fatalf("after GotIP: phase=%v delay=%d", reconnectPhase, reconnectDelayMs)
	}

	// Intentional disconnect is consumed without scheduling a retry.
	userDisconnect = true
	h.step(Event{Kind: EvStaDisconnected})
	if reconnectPhase != ReconnIdle || userDisconnect {
		t.Fatalf("intentional disconnect: phase=%v userDisconnect=%v", reconnectPhase, userDisconnect)
	}

	// Delay cap: a huge delay clamps to reconnectMaxMs.
	reconnectDelayMs = reconnectMaxMs
	h.step(Event{Kind: EvStaDisconnected})
	if reconnectDelayMs != reconnectMaxMs {
		t.Fatalf("delay cap = %d, want %d", reconnectDelayMs, reconnectMaxMs)
	}
	// Reset the pending 300-quantum countdown.
	h.step(Event{Kind: EvGotIP})
	if reconnectPhase != ReconnIdle {
		t.Fatalf("phase after reset = %v", reconnectPhase)
	}

	// A failed attempt re-arms at the same delay, flooring the quantum count
	// at 1 for a sub-quantum delay.
	override(t, &connect, func() int32 { return 0x3006 })
	reconnectDelayMs = 200
	h.step(Event{Kind: EvStaDisconnected}) // quanta 2 -> 1, delay 400
	reconnectDelayMs = 50                  // less than one quantum
	h.step()                               // attempt fails; quanta floored to 1
	if reconnectPhase != ReconnBackoff {
		t.Fatalf("failed attempt phase = %v, want backoff", reconnectPhase)
	}
	// The next quantum retries and succeeds.
	override(t, &connect, func() int32 { return 0 })
	h.step()
	if reconnectPhase != ReconnConnecting {
		t.Fatalf("successful attempt phase = %v, want connecting", reconnectPhase)
	}

	// Disabled between quanta: the machine goes idle; events while disabled
	// are ignored.
	autoReconnect = false
	h.step(Event{Kind: EvStaDisconnected})
	if reconnectPhase != ReconnIdle {
		t.Fatalf("disabled phase = %v, want idle", reconnectPhase)
	}
	autoReconnect = true
}

func TestSetAutoReconnect(t *testing.T) {
	autoReconnect, reconnectPhase, userDisconnect, reconnectRunning = false, ReconnIdle, false, false
	reconnectDelayMs = reconnectStartMs
	t.Cleanup(func() {
		autoReconnect, reconnectPhase, userDisconnect = false, ReconnIdle, false
		reconnectDelayMs = reconnectStartMs
		subscribers = subscribers[:0]
	})
	override(t, &vTaskDelay, func(uint32) { select {} }) // park the machine goroutine

	SetAutoReconnect(false) // no-op when already disabled
	if autoReconnect {
		t.Fatal("SetAutoReconnect(false) enabled the machine")
	}
	SetAutoReconnect(true)
	if !autoReconnect || !reconnectRunning || reconnectDelayMs != reconnectStartMs {
		t.Fatalf("enable: auto=%v running=%v delay=%d", autoReconnect, reconnectRunning, reconnectDelayMs)
	}
	if len(subscribers) == 0 {
		t.Fatal("enable did not subscribe the machine")
	}
	SetAutoReconnect(true) // already enabled: no-op
	// Disable mid-episode: state resets.
	reconnectPhase = ReconnBackoff
	userDisconnect = true
	SetAutoReconnect(false)
	if autoReconnect || reconnectPhase != ReconnIdle || userDisconnect {
		t.Fatalf("disable: auto=%v phase=%v userDisc=%v", autoReconnect, reconnectPhase, userDisconnect)
	}
	// Re-enable with the machine goroutine already running: no second
	// subscription is created.
	before := len(subscribers)
	SetAutoReconnect(true)
	if !autoReconnect || len(subscribers) != before {
		t.Fatalf("re-enable: auto=%v subs=%d->%d", autoReconnect, before, len(subscribers))
	}
}
