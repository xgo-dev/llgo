package osal

// Go bridge for the NimBLE host API (see _wrap/bt_api.c): one event stream
// plus flat entry points, so main.go reads like the IDF example's main loop.

import (
	"sync"
	"time"
	_ "unsafe"
)

// Event kinds mirrored from bt_api.c.
const (
	EvSync       = 1
	EvAdv        = 2
	EvConnected  = 3
	EvDisconnect = 4
	EvSvc        = 5
	EvChr        = 6
	EvRead       = 7
	EvNotify     = 8
	EvWrite      = 9
	EvScanDone   = 10
	EvReset      = 11
)

// BtEvent is one host callback, flattened.
type BtEvent struct {
	Kind int32
	A    int32 // kind-specific: rssi/matched, handle, len, status...
	B    int32 // kind-specific: matched flag, chr role (1=read 2=notify 3=cccd)
	Data []byte
}

var (
	btMu      sync.Mutex
	btEvents  []BtEvent
	btWake    = make(chan struct{}, 4)
	btWaiters int
)

// btEventsCh returns a receive-only view: main.go drains via NextBtEvent.
func btPost(kind, a, b int32, data uintptr, length int32) {
	ev := BtEvent{Kind: kind, A: a, B: b}
	if length > 0 && data != 0 {
		ev.Data = make([]byte, length)
		copyFromC(ev.Data, data)
	}
	btMu.Lock()
	btEvents = append(btEvents, ev)
	btMu.Unlock()
	select {
	case btWake <- struct{}{}:
	default:
	}
}

// NextBtEvent blocks up to d for the next host event.
func NextBtEvent(d time.Duration) (BtEvent, bool) {
	deadline := time.NewTimer(d)
	defer deadline.Stop()
	for {
		btMu.Lock()
		if len(btEvents) > 0 {
			ev := btEvents[0]
			btEvents = btEvents[1:]
			btMu.Unlock()
			return ev, true
		}
		btMu.Unlock()
		// Park the core in wfi: the controller half of the stack delivers
		// its events from idle context.
		cIdle()
		select {
		case <-btWake:
		case <-deadline.C:
			return BtEvent{}, false
		}
	}
}

// WaitKind blocks until an event of the wanted kind arrives (or d elapses).
// Events of other kinds are not dropped: the host may interleave them (the
// peer's notification can outrun the write response that triggered it), so
// they are put back at the head of the queue in arrival order.
func WaitKind(kind int32, d time.Duration) (BtEvent, bool) {
	deadline := time.Now().Add(d)
	var keep []BtEvent
	for {
		if time.Now().After(deadline) {
			btMu.Lock()
			btEvents = append(keep, btEvents...)
			btMu.Unlock()
			return BtEvent{}, false
		}
		ev, ok := NextBtEvent(200 * time.Millisecond)
		if ok {
			if ev.Kind == kind {
				btMu.Lock()
				btEvents = append(keep, btEvents...)
				btMu.Unlock()
				return ev, true
			}
			keep = append(keep, ev)
		}
	}
}

// copyFromC copies length bytes from a C pointer (bridge.go's raw copier).
func copyFromC(dst []byte, src uintptr) {
	queueCopy(uintptr(unsafe0(dst)), src, uintptr(len(dst)))
}

// ---- C entry points (bt_api.c) ----

//go:linkname cIdle C.llgo_bt_idle
func cIdle()

//go:linkname cStartCpu1 C.llgo_bt_start_cpu1
func cStartCpu1()

//go:linkname cBleHostStart C.llgo_ble_host_start
func cBleHostStart() int32

//go:linkname cBleScanStart C.llgo_ble_scan_start
func cBleScanStart(itvlMs, windowMs uint32) int32

//go:linkname cBleScanStop C.llgo_ble_scan_stop
func cBleScanStop() int32

//go:linkname cBlePeerFound C.llgo_ble_peer_found
func cBlePeerFound() int32

//go:linkname cBlePeerAddr C.llgo_ble_peer_addr
func cBlePeerAddr(out uintptr)

//go:linkname cBlePeerAddrType C.llgo_ble_peer_addr_type
func cBlePeerAddrType() int32

//go:linkname cBleConnect C.llgo_ble_connect
func cBleConnect() int32

//go:linkname cBleConnHandle C.llgo_ble_conn_handle
func cBleConnHandle() int32

//go:linkname cBleDiscServices C.llgo_ble_disc_services
func cBleDiscServices() int32

//go:linkname cBleReadEcho C.llgo_ble_read_echo
func cBleReadEcho() int32

//go:linkname cBleWriteEcho C.llgo_ble_write_echo
func cBleWriteEcho(data uintptr, length int32) int32

//go:linkname cBleDisconnect C.llgo_ble_disconnect
func cBleDisconnect() int32

//go:linkname cBleSubscribe C.llgo_ble_subscribe
func cBleSubscribe(on int32) int32

//go:linkname cBleSynced C.llgo_ble_synced
func cBleSynced() int32

//go:linkname cNimblePortInit C.llgo_bt_nimble_port_init
func cNimblePortInit() int32

// llgo_bt_on_event: the single host-callback entry bt_api.c calls
// (kind, a, b, data, len flattened).
//
//export llgo_bt_on_event
func osalBtOnEvent(kind, a, b int32, data uintptr, length int32) {
	btPost(kind, a, b, data, length)
}

// ---- Go-facing API ----

// BtInit runs the full bring-up: OSAL interrupt framework, controller
// init+enable, NimBLE host init. Returns the first failing rc.
func BtInit() int32 {
	cStartCpu1()
	IntrInit()
	return cNimblePortInit()
}

// BleHostStart registers the host callbacks and spawns the host task.
func BleHostStart() int32 { return cBleHostStart() }

// BleSynced reports host-controller sync.
func BleSynced() bool { return cBleSynced() != 0 }

// BleScanStart starts an 8 s discovery with the given interval/window (ms).
func BleScanStart(itvlMs, windowMs uint32) int32 { return cBleScanStart(itvlMs, windowMs) }

// BleScanStop cancels discovery.
func BleScanStop() int32 { return cBleScanStop() }

// BlePeerFound reports whether the llgo-peer advertisement was seen.
func BlePeerFound() bool { return cBlePeerFound() != 0 }

// BlePeerAddr returns the peer address bytes and its address type.
func BlePeerAddr() ([6]byte, int32) {
	var out [6]byte
	buf := out[:]
	cBlePeerAddr(uintptr(unsafe0(buf)))
	return out, cBlePeerAddrType()
}

// BleConnect connects to the remembered peer.
func BleConnect() int32 { return cBleConnect() }

// BleConnHandle returns the connection handle or -1.
func BleConnHandle() int32 { return cBleConnHandle() }

// BleDiscServices starts full service discovery.
func BleDiscServices() int32 { return cBleDiscServices() }

// BleReadEcho reads the echo characteristic.
func BleReadEcho() int32 { return cBleReadEcho() }

// BleWriteEcho writes the echo characteristic (with response).
func BleWriteEcho(val []byte) int32 {
	return cBleWriteEcho(uintptr(unsafe0(val)), int32(len(val)))
}

// BleSubscribe enables/disables notifications via the discovered CCCD.
// BleDisconnect terminates the connection (gate B4 teardown).
func BleDisconnect() int32 { return cBleDisconnect() }

func BleSubscribe(on bool) int32 {
	if on {
		return cBleSubscribe(1)
	}
	return cBleSubscribe(0)
}
