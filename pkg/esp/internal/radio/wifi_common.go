//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package radio

import (
	"sync/atomic"

	"github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/netif"
)

// Shared state between the per-target WiFi bring-up code
// (wifi_esp32c3.go / wifi_esp32s31.go) and the shared ABI glue (wifi_glue.go).

const (
	connectSettleMaxPasses = 20

	wifiEventScanDone        = 1
	wifiEventSTAStart        = 2
	wifiEventSTAStop         = 3
	wifiEventSTAConnected    = 4
	wifiEventSTADisconnected = 5
	wifiEventAPStart         = 12
	wifiEventAPStop          = 13
	wifiEventAPSTAConnected  = 14
	wifiEventAPSTADisconn    = 15
)

type apSummaryC struct {
	ssid     [33]byte
	bssid    [6]byte
	channel  uint8
	rssi     int8
	authmode uint8
}

var (
	wifiEnabled  atomic.Uint32
	wifiStarted  atomic.Uint32
	wifiMode     atomic.Int32 // 0=unset, 1=STA, 2=AP, 3=APSTA
	wifiModeLock atomic.Uint32

	// netifState mirrors the shared connected/TX/RX gate for the Go glue's
	// bring-up abort checks. The C netif adapters remain authoritative for
	// their hardware TX/RX paths; target hooks keep this mirror in sync.
	netifState netif.State
)

// txqPumpHook drives the S31 TXQ pump from the event poll pass; the c3
// build leaves it nil. It is wired by Enable, not by a package init:
// this package is only blank-imported from the wifi package, and the
// bare-metal init call list skips such packages (radio.init never
// appears in the ELF), so a func init here would never run.
var txqPumpHook func() int32

// radioStatsHook is installed by the S31 target for periodic Bluedroid OSAL
// diagnostics. The C3/S3 path leaves it nil, so the shared glue does not
// depend on the Bluedroid package.
var radioStatsHook func()

// radioDebug gates historical S31 probes that are noisy on the default
// console but remain available when a target debug session enables them.
var radioDebug bool

// SetRadioDebug toggles target diagnostic probes (including the periodic
// Bluedroid OSAL stats, S31 TXQ trace, and S31 hot-path trace). They are off
// by default; the hooks let a target wire additional trace switches without
// making the shared radio package import its adapter.
func SetRadioDebug(on bool) {
	radioDebug = on
	targetSetDebug(on)
}
