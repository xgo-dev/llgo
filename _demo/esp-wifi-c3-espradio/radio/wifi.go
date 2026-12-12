package radio

import (
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	rxRingFrames           = 8
	postStartMaxPasses     = 40
	connectSettleMaxPasses = 20

	wifiEventSTAStart        = 2
	wifiEventSTAStop         = 3
	wifiEventSTAConnected    = 4
	wifiEventSTADisconnected = 5
)

type AccessPoint struct {
	SSID     string
	BSSID    [6]byte
	Channel  uint8
	RSSI     int8
	AuthMode uint8
}

type apSummaryC struct {
	ssid     [33]byte
	bssid    [6]byte
	channel  uint8
	rssi     int8
	authmode uint8
}

type ConnectResult struct {
	Connected bool
	SSID      string
	Channel   uint8
	Reason    uint8
}

var (
	rxRingBuf     []byte
	wifiEnabled   atomic.Uint32
	wifiStarted   atomic.Uint32
	connectMu     sync.Mutex
	connectResult chan ConnectResult
	staLinkUp     bool
)

func CheckPrevException() {
	cCheckRTCExc()
}

func Enable(logLevel uint32) int32 {
	if !wifiEnabled.CompareAndSwap(0, 1) {
		return 0
	}

	cISRTablesInit()

	slotSize := int(cNetifRxSlotSize())
	rxRingBuf = make([]byte, rxRingFrames*slotSize)
	cNetifRxRingInit(unsafe.Pointer(&rxRingBuf[0]), uintptr(len(rxRingBuf)))

	if !schedStarted {
		startSchedTicker()
	}
	time.Sleep(schedTickerMs * time.Millisecond)

	cInitHardware()
	cEnsureOSIPtr()

	cEnableWiFiISR()
	cWiFiIntRaisePriority()
	cPrewireWiFiInterrupts()

	cEventRegisterDefaultCB()
	cSetBlobLogLevel(logLevel)

	mask := cIntDisable()
	cHalInitClocks()
	cIntRestore(mask)

	rc := cWiFiInit()
	if rc != 0 {
		return rc
	}
	cWiFiInitCompleted()
	cWiFiIntToLevel()
	wifiInitDone.Store(1)
	schedOnce()
	cNetifInitNetstackCB()
	return 0
}

func Start() int32 {
	if rc := cStartSTAMode(); rc != 0 {
		return rc
	}
	cSetCountryEU()
	if rc := cEspWiFiStart(); rc != 0 {
		return rc
	}
	cSetPSNone()
	for range postStartMaxPasses {
		pumpSched()
		time.Sleep(2 * time.Millisecond)
		cSaveRomPtrs()
		if cRomPtrsReady() != 0 {
			break
		}
	}
	cSaveRomPtrs()
	wifiStarted.Store(1)
	cNetifSetTxEnabled(1)
	return 0
}

func Scan(maxAP int) ([]AccessPoint, int32) {
	cEnsureOSIPtr()
	cSetPSNone()
	cSetCountryEU()
	time.Sleep(250 * time.Millisecond)

	if maxAP <= 0 {
		maxAP = 16
	}
	buf := make([]apSummaryC, maxAP)
	var count int32
	rc := cScanBlocking(unsafe.Pointer(&buf[0]), int32(maxAP), &count)
	if rc != 0 {
		return nil, rc
	}
	n := min(int(count), maxAP)
	out := make([]AccessPoint, n)
	for i := range n {
		end := 0
		for end < 32 && buf[i].ssid[end] != 0 {
			end++
		}
		out[i] = AccessPoint{
			SSID:     string(buf[i].ssid[:end]),
			BSSID:    buf[i].bssid,
			Channel:  buf[i].channel,
			RSSI:     buf[i].rssi,
			AuthMode: buf[i].authmode,
		}
	}
	return out, 0
}

func Connect(ssid, password string, timeout time.Duration) (ConnectResult, int32) {
	ch := make(chan ConnectResult, 1)
	connectMu.Lock()
	connectResult = ch
	staLinkUp = false
	connectMu.Unlock()
	defer func() {
		connectMu.Lock()
		connectResult = nil
		connectMu.Unlock()
	}()

	var ssidPtr, pwdPtr *byte
	if len(ssid) > 0 {
		ssidPtr = unsafe.StringData(ssid)
	}
	if len(password) > 0 {
		pwdPtr = unsafe.StringData(password)
	}
	if rc := cSTASetConfig(ssidPtr, int32(len(ssid)), pwdPtr, int32(len(password))); rc != 0 {
		return ConnectResult{}, rc
	}
	if rc := cWiFiConnectInternal(); rc != 0 {
		return ConnectResult{}, rc
	}

	deadline := timeUsNow() + uint64(timeout.Microseconds())
	for timeUsNow() < deadline {
		select {
		case res := <-ch:
			if res.Connected {
				for range connectSettleMaxPasses {
					pumpSched()
					cSaveRomPtrs()
					if cRomPtrsReady() != 0 {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				cNetifStartRx(0)
				connectMu.Lock()
				staLinkUp = true
				connectMu.Unlock()
				return res, 0
			}
			return res, -1
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	cWiFiDisconnectInternal()
	return ConnectResult{}, -2
}

//export espradio_on_wifi_event
func espradio_on_wifi_event(eventID int32, data unsafe.Pointer) {
	switch eventID {
	case wifiEventSTAConnected:
		cNetifSetConnected(1)
		var ssidBuf [33]byte
		var ch byte
		cParseConnectedEvt(data, &ssidBuf[0], &ch)
		end := 0
		for end < 32 && ssidBuf[end] != 0 {
			end++
		}
		reportConnect(ConnectResult{
			Connected: true,
			SSID:      string(ssidBuf[:end]),
			Channel:   ch,
		})
	case wifiEventSTADisconnected:
		cNetifSetConnected(0)
		reason := cParseDisconnectedReason(data)
		reportConnect(ConnectResult{
			Connected: false,
			Reason:    reason,
		})
	case wifiEventSTAStop:
		cNetifSetConnected(0)
	case wifiEventSTAStart:
	}
	onWifiEventGlue(eventID, data)
}

func reportConnect(res ConnectResult) {
	connectMu.Lock()
	ch := connectResult
	connectMu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- res:
	default:
	}
}

func MAC() ([6]byte, int32) {
	var mac [6]byte
	rc := cNetifGetMAC(&mac[0])
	return mac, rc
}

func NetifTx(frame []byte) int32 {
	if len(frame) == 0 {
		return 0
	}
	return cNetifTx(unsafe.Pointer(&frame[0]), uint16(len(frame)))
}

func NetifRxPop(dst []byte) int {
	if len(dst) == 0 || cNetifRxAvailable() == 0 {
		return 0
	}
	return int(cNetifRxPop(unsafe.Pointer(&dst[0]), uint16(len(dst))))
}

func Diagnostics() (hwISR, wifiISR, isrHandlers, passes, rxCB, arenaUsed, arenaCap uint32) {
	cArenaStats(&arenaUsed, &arenaCap)
	return cHWISRCount(), cGetWiFiISRCount(), cWiFiISRHandlerCalls(), schedPasses.Load(), cNetifRxCBCount(), arenaUsed, arenaCap
}

func RSSI() (int32, int32) {
	var r int32
	rc := cGetRSSI(&r)
	return r, rc
}
