//go:build !(llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3))

// Host and unsupported-target stubs: every binding is a package-level
// function value whose default reports ErrUnsupported (or an empty table).
// Host tests replace the values to drive the real state machines.
package ble

import (
	"time"
	"unsafe"
)

// errUnsupported is what every stub below returns: it lies above the
// esperr/ws/tls meta segments and below the nimble domain tag, so it can never
// be mistaken for a real code.
const errUnsupported = 0x7F00

// sleepControllerEnabled reports whether the target's NimBLE controller
// sleeps between BLE events (true on the C3/S3 bare-metal builds). Host tests
// override it to exercise the controller-sleep lock policy.
var sleepControllerEnabled = func() bool { return false }

// startSleepTimer / stopSleepTimer / setSleepHooks drive the controller
// sleep handshake in pkg/esp/internal/nimble; the host stub has no controller.
var startSleepTimer = func() {}
var stopSleepTimer = func() {}
var setSleepHooks = func(acquire, release func() error) {}
var setSleepHold = func(on bool) {}

var preInitHost = func() int32 { return 0 }
var initHost = func() int32 { return errUnsupported }
var deinitHost = func() int32 { return errUnsupported }

// bondedPeers has no host-side counterpart: a hosted build has no bonds.
var bondedPeers = func(out *uint8, maxPeers int32) int32 { return 0 }

var ready = func() int32 { return 0 }
var printVersion = func() int32 { return errUnsupported }

var nowMs = func() uint32 {
	// A real millisecond clock, not a frozen 0: Next(>0) and waitOp measure
	// their deadlines against it, and on the host (gosched is a no-op, nothing
	// else advances time) a frozen clock would turn every bounded wait into an
	// infinite hot spin. The device build links the glue's esp_timer clock
	// instead; this stub is host-only.
	return uint32(time.Now().UnixMilli())
}
var dtmRc = func() int32 { return -32768 }

var scanStart = func(itvlMs, windowMs, passive, filterDup, durationMs int32, opID uint32) int32 {
	_, _, _, _, _, _ = itvlMs, windowMs, passive, filterDup, durationMs, opID
	return errUnsupported
}
var scanStop = func(opID uint32) int32 { _ = opID; return errUnsupported }
var connect = func(addr *uint8, addrType, timeoutMs int32, opID uint32) int32 {
	_, _, _, _ = addr, addrType, timeoutMs, opID
	return errUnsupported
}
var cancel = func(opID uint32) int32 { _ = opID; return errUnsupported }
var disconnect = func(connID uint32) int32 { _ = connID; return errUnsupported }
var poll = func(out *Event) int32 { _ = out; return 0 }

// ---- GATT client ----
//
// A host build has no stack, so every procedure reports the unsupported
// sentinel and the record accessors report an empty table. The Go API turns
// those into ErrUnsupported / ErrNotReady exactly as it does for a firmware
// built without the NimBLE host; nothing here invents a discovery result.

var discSvcs = func(connID, opID uint32) int32 {
	_, _ = connID, opID
	return errUnsupported
}

var discChrs = func(connID uint32, startHandle, endHandle uint16, opID uint32) int32 {
	_, _, _, _ = connID, startHandle, endHandle, opID
	return errUnsupported
}

var readAttr = func(connID uint32, handle uint16, opID uint32) int32 {
	_, _, _ = connID, handle, opID
	return errUnsupported
}

var writeAttr = func(connID uint32, handle uint16, data *uint8, n, mode int32, opID uint32) int32 {
	_, _, _, _, _, _ = connID, handle, data, n, mode, opID
	return errUnsupported
}

var svcCount = func(connID uint32) int32 { _ = connID; return 0 }
var svcAt = func(connID uint32, idx int32, out *svcRec) int32 {
	_, _, _ = connID, idx, out
	return 0
}

var chrCount = func(connID uint32) int32 { _ = connID; return 0 }

var chrAt = func(connID uint32, idx int32, out *chrRec) int32 {
	_, _, _ = connID, idx, out
	return 0
}

var mtuGet = func(connID uint32, out *int32) int32 {
	_, _ = connID, out
	return errUnsupported
}

// ---- peripheral ----
//
// A host build has no stack, so every control call reports the unsupported
// sentinel and the accessors report an empty assignment table. The pure-Go
// registry functions (AddService, AddCharacteristic and the argument checks
// they run) still run, which is what the tests exercise.

var advStart = func(adv *uint8, advLen int32, rsp *uint8, rspLen, itvlMs, connectable int32, opID uint32) int32 {
	_, _, _, _, _, _, _ = adv, advLen, rsp, rspLen, itvlMs, connectable, opID
	return errUnsupported
}

var advStop = func(opID uint32) int32 { _ = opID; return errUnsupported }

var gattsDeclare = func(svcs *gsvcWire, nsvc int32, chrs *gchrWire, nchr int32, opID uint32) int32 {
	_, _, _, _, _ = svcs, nsvc, chrs, nchr, opID
	return errUnsupported
}

var gattsAttr = func(idx int32, out *uint16) int32 {
	_, _ = idx, out
	return 0
}

var gattsValue = func(handle uint16, data *uint8, n int32) int32 {
	_, _, _ = handle, data, n
	return errUnsupported
}

var gattsNotify = func(connID uint32, handle uint16, data *uint8, n, indicate int32) int32 {
	_, _, _, _, _ = connID, handle, data, n, indicate
	return errUnsupported
}

var gattsClose = func(connID uint32) int32 { _ = connID; return errUnsupported }

var securityParams = func(ioCap, mitm, bond int32, passkey uint32, keySize int32) int32 {
	_, _, _, _, _ = ioCap, mitm, bond, passkey, keySize
	return errUnsupported
}

var securityRequest = func(connID uint32) int32 { _ = connID; return errUnsupported }

// backendName reports "none": a host build carries no BT stack at all.
var backendName = func(buf *byte, n int32) int32 {
	const name = "none"
	if n <= 0 {
		return 0
	}
	dst := unsafe.Slice(buf, int(n))
	copied := copy(dst[:len(dst)-1], name)
	return int32(copied)
}

// vTaskDelay rests the host thread for the ticks a firmware build would yield
// to FreeRTOS. It is a real sleep rather than a no-op so that the package's
// poller goroutine idles instead of spinning when host-side code (a test, a
// `go run` smoke) exercises the API.
var vTaskDelay = func(ticks uint32) {
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond) // 100 Hz tick
}

// gosched is a no-op on the host: the stub build never runs the poller, and
// the host scheduler has no fibers to hand off to.
var gosched = func() {}
