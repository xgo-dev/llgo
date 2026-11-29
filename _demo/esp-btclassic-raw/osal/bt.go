package osal

// Go bridge for the Bluedroid classic (SPP) API (see _wrap/bt_api.c): one
// event stream plus flat entry points, so main.go reads like the IDF
// example's main loop.

import (
	"sync"
	"time"
	_ "unsafe"
)

// Event kinds mirrored from bt_api.c.
const (
	EvStackUp  = 12 // bluedroid enabled + GAP registered
	EvSppInit  = 13 // esp_spp_enhanced_init confirmed (status in A)
	EvSppStart = 14 // server listening (scn in B)
	EvSppOpen  = 15 // peer connected: SRV_OPEN (handle in A, addr in Data)
	EvSppRx    = 16 // (reserved: RX drains through SppRead, not events)
	EvSppClose = 17 // RFCOMM closed (handle in A, peer-initiated in B)
	EvAclDisc  = 18 // ACL disconnected (reason in A, handle in B)
	EvSppCong  = 19 // TX congestion edge (handle in A, congested in B)
)

// BtEvent is one host callback, flattened.
type BtEvent struct {
	Kind int32
	A    int32 // kind-specific: status, handle, reason...
	B    int32 // kind-specific: scn, async flag, congested...
	Data []byte
}

var (
	btMu     sync.Mutex
	btEvents []BtEvent
	btHead   int // consumed prefix; slots are zeroed so the GC reclaims Data
	btWake   = make(chan struct{}, 4)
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
		if btHead < len(btEvents) {
			ev := btEvents[btHead]
			// zero the slot: the backing array otherwise keeps every
			// consumed event's Data reachable for the GC, and the mailbox
			// (the SPP records ride it) would pin the whole stream
			btEvents[btHead] = BtEvent{}
			btHead++
			if btHead == len(btEvents) {
				btEvents = btEvents[:0]
				btHead = 0
			}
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
// ACL disconnect can outrun the SPP close that triggered it), so they are
// put back at the head of the queue in arrival order.
func WaitKind(kind int32, d time.Duration) (BtEvent, bool) {
	deadline := time.Now().Add(d)
	var keep []BtEvent
	for {
		if time.Now().After(deadline) {
			btMu.Lock()
			btRequeueHead(keep)
			btMu.Unlock()
			return BtEvent{}, false
		}
		ev, ok := NextBtEvent(200 * time.Millisecond)
		if ok {
			if ev.Kind == kind {
				btMu.Lock()
				btRequeueHead(keep)
				btMu.Unlock()
				return ev, true
			}
			keep = append(keep, ev)
		}
	}
}

// btRequeueHead puts unmatched events back at the head of the mailbox, in
// arrival order (the WaitKind side-channel; the slots it re-occupies are the
// zeroed ones left by the consumer).
func btRequeueHead(keep []BtEvent) {
	if len(keep) == 0 {
		return
	}
	btEvents = append(keep, btEvents[btHead:]...)
	btHead = 0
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

//go:linkname cClassicInit C.llgo_bt_classic_init
func cClassicInit() int32

//go:linkname cStackUp C.llgo_btc_stack_up
func cStackUp() int32

//go:linkname cSetName C.llgo_btc_set_name
func cSetName(data uintptr, length int32) int32

//go:linkname cSetDiscoverable C.llgo_btc_set_discoverable
func cSetDiscoverable(on int32) int32

//go:linkname cSppListen C.llgo_btc_spp_listen
func cSppListen(scn int32) int32

//go:linkname cSppWrite C.llgo_btc_spp_write
func cSppWrite(handle uint32, data uintptr, length int32) int32

//go:linkname cSppRead C.llgo_btc_spp_read
func cSppRead(out uintptr, cap int32, handleOut uintptr, dropOut uintptr) int32

//go:linkname cSppDisconnect C.llgo_btc_spp_disconnect
func cSppDisconnect(handle uint32) int32

//go:linkname cRxTotal C.llgo_btc_rx_total
func cRxTotal() uint32

//go:linkname cAclLinks C.llgo_btc_acl_links
func cAclLinks() int32

//go:linkname cCHighWater C.llgo_bt_c_heap_used
func cCHighWater() uintptr

// llgo_bt_on_event: the single host-callback entry bt_api.c calls
// (kind, a, b, data, len flattened).
//
//export llgo_bt_on_event
func osalBtOnEvent(kind, a, b int32, data uintptr, length int32) {
	btPost(kind, a, b, data, length)
}

// ---- Go-facing API ----

// BtInit runs the full classic bring-up: OSAL interrupt framework,
// controller init+enable (CLASSIC_BT), bluedroid init/enable (synchronous -
// the BTC/BTU/HCI goroutines run their bring-up work while this task parks
// in the OSAL), GAP callback registration.
func BtInit() int32 {
	cStartCpu1()
	IntrInit()
	return cClassicInit()
}

// StackUp reports the bluedroid enable + GAP registration state.
func StackUp() bool { return cStackUp() != 0 }

// SetName sets the classic device name (async-read storage in C).
func SetName(name string) int32 {
	b := append([]byte(name), 0)
	return cSetName(uintptr(unsafe0(b)), int32(len(b)-1))
}

// SetDiscoverable switches the GAP scan mode (connectable + discoverable).
func SetDiscoverable(on bool) int32 {
	if on {
		return cSetDiscoverable(1)
	}
	return cSetDiscoverable(0)
}

// SppListen registers the SPP callbacks, brings the profile up and starts
// the server on the given channel number (SCN). INIT/START events confirm.
func SppListen(scn int32) int32 { return cSppListen(scn) }

// SppWrite queues one record on the SPP link (the profile copies it before
// returning; the return code is the flow-control answer).
func SppWrite(handle uint32, val []byte) int32 {
	return cSppWrite(handle, uintptr(unsafe0(val)), int32(len(val)))
}

// SppRead drains one received record (0 = empty); dropOut carries the
// producer's overflow count.
func SppRead(buf []byte) (int, uint32, uint32) {
	var meta [8]byte // handle (4) + drop (4), little endian out params
	n := cSppRead(uintptr(unsafe0(buf)), int32(len(buf)),
		uintptr(unsafe0(meta[:4])), uintptr(unsafe0(meta[4:])))
	handle := uint32(meta[0]) | uint32(meta[1])<<8 | uint32(meta[2])<<16 | uint32(meta[3])<<24
	drop := uint32(meta[4]) | uint32(meta[5])<<8 | uint32(meta[6])<<16 | uint32(meta[7])<<24
	return int(n), handle, drop
}

// SppDisconnect closes the RFCOMM session (and the ACL with it).
func SppDisconnect(handle uint32) int32 { return cSppDisconnect(handle) }

// RxTotal reports the total received bytes (the peer's payload volume).
func RxTotal() uint32 { return cRxTotal() }

// AclLinks reports the ACL link count (0 after a clean teardown).
func AclLinks() int32 { return cAclLinks() }

// CHeapHighWater reports the C heap pool's high-water usage in bytes.
func CHeapHighWater() int32 { return int32(cCHighWater()) }
