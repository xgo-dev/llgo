// esp-twai-s31: bare-metal TWAI (CAN) self-test probe for ESP32-S31.
//
// The demo opens the TWAIFD controller in internal self-test/loopback mode,
// which needs neither an external CAN transceiver nor a second node. For four
// bitrates it sends and receives a standard and an extended frame, checks the
// echoed payloads, exercises the acceptance filter (accept and reject), and
// verifies listen-only initialization, status, bus-off recovery refusal and
// Close on the real controller.
package main

import (
	"errors"
	"time"

	"github.com/xgo-dev/llgo/pkg/esp/twai"
)

const (
	// TX and RX share one free GPIO so the pad itself loops TX back to RX
	// without a transceiver (the IDF TWAI tests use the same trick).
	txPin int32 = 4
	rxPin int32 = 4
)

var failures int

func fail(msg string, err error) {
	failures++
	if err != nil {
		println("esp-twai-s31 FAIL:", msg, err.Error())
	} else {
		println("esp-twai-s31 FAIL:", msg)
	}
}

func sameFrame(a, b twai.Frame) bool {
	if a.ID != b.ID || a.Extended != b.Extended || a.RTR != b.RTR || len(a.Data) != len(b.Data) {
		return false
	}
	for i := range a.Data {
		if a.Data[i] != b.Data[i] {
			return false
		}
	}
	return true
}

func sendRecv(bus *twai.Bus, label string, f twai.Frame) {
	if err := bus.SendTimeout(f, 200*time.Millisecond); err != nil {
		fail(label+" send", err)
		return
	}
	got, err := bus.ReceiveTimeout(200 * time.Millisecond)
	if err != nil {
		fail(label+" receive", err)
		return
	}
	if !sameFrame(f, got) {
		fail(label+" mismatch", nil)
	}
}

func runBitrate(bitrate int) {
	before := failures
	bus, err := twai.New(twai.Config{
		Controller: twai.Controller0,
		TXPin:      txPin,
		RXPin:      rxPin,
		Mode:       twai.ModeSelfTest,
		Bitrate:    bitrate,
	})
	if err != nil {
		fail("new "+itoa(bitrate), err)
		return
	}
	defer bus.Close()

	std := twai.Frame{ID: 0x123, Data: []byte{0x11, 0x22, 0x33, 0x44}}
	sendRecv(bus, "std@"+itoa(bitrate), std)
	ext := twai.Frame{ID: 0x1ABCDE, Extended: true, Data: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
	sendRecv(bus, "ext@"+itoa(bitrate), ext)

	st, err := bus.Status()
	if err != nil {
		fail("status@"+itoa(bitrate), err)
		return
	}
	if st.BusOff {
		fail("unexpected bus-off@"+itoa(bitrate), nil)
		return
	}
	if failures == before {
		println("esp-twai-s31 PASS bitrate:", bitrate, "std+ext TEC:", int(st.TEC), "REC:", int(st.REC))
	}
}

func runFilter() {
	bus, err := twai.New(twai.Config{
		TXPin:   txPin,
		RXPin:   rxPin,
		Mode:    twai.ModeSelfTest,
		Bitrate: 500000,
		Filter:  twai.Filter{ID: 0x321, Mask: 0x7ff},
	})
	if err != nil {
		fail("filter new", err)
		return
	}
	defer bus.Close()

	sendRecv(bus, "filter match", twai.Frame{ID: 0x321, Data: []byte{0xAA}})

	// A non-matching standard ID must be dropped by the filter.
	if err := bus.SendTimeout(twai.Frame{ID: 0x322, Data: []byte{0xBB}}, 200*time.Millisecond); err != nil {
		fail("filter reject send", err)
		return
	}
	if _, err := bus.ReceiveTimeout(50 * time.Millisecond); err == nil {
		fail("non-matching frame was not filtered", nil)
		return
	} else if !errors.Is(err, twai.ErrTimeout) && !errors.Is(err, twai.ErrNoMessage) {
		fail("filter reject receive", err)
		return
	}

	// Switch to an extended-ID filter: standard frames are now rejected and
	// matching extended frames pass.
	if err := bus.SetFilter(twai.Filter{Extended: true, ID: 0x12345, Mask: 0x1fffffff}); err != nil {
		fail("set extended filter", err)
		return
	}
	if err := bus.SendTimeout(twai.Frame{ID: 0x321, Data: []byte{0xCC}}, 200*time.Millisecond); err != nil {
		fail("filter std reject send", err)
		return
	}
	if _, err := bus.ReceiveTimeout(50 * time.Millisecond); err == nil {
		fail("standard frame passed extended filter", nil)
		return
	} else if !errors.Is(err, twai.ErrTimeout) && !errors.Is(err, twai.ErrNoMessage) {
		fail("filter std reject receive", err)
		return
	}
	sendRecv(bus, "filter ext match", twai.Frame{ID: 0x12345, Extended: true, Data: []byte{0xDE, 0xAD}})

	if err := bus.RecoverBusOff(); !errors.Is(err, twai.ErrNotBusOff) {
		fail("recover while not bus-off", err)
		return
	}
	println("esp-twai-s31 PASS filter accept/reject + recover-not-busoff")
}

func runListenOnly() {
	bus, err := twai.New(twai.Config{
		Controller: twai.Controller0,
		TXPin:      -1,
		RXPin:      -1,
		Mode:       twai.ModeListenOnly,
		Bitrate:    125000,
	})
	if err != nil {
		fail("listen-only new", err)
		return
	}
	st, err := bus.Status()
	if err != nil {
		fail("listen-only status", err)
		bus.Close()
		return
	}
	if _, err := bus.ReceiveTimeout(20 * time.Millisecond); err == nil {
		fail("listen-only received frame on quiet bus", nil)
		bus.Close()
		return
	} else if !errors.Is(err, twai.ErrTimeout) && !errors.Is(err, twai.ErrNoMessage) {
		fail("listen-only receive", err)
		bus.Close()
		return
	}
	if err := bus.Close(); err != nil {
		fail("listen-only close", err)
		return
	}
	if err := bus.Send(twai.Frame{ID: 1}); !errors.Is(err, twai.ErrClosed) {
		fail("send after close", err)
		return
	}
	println("esp-twai-s31 PASS listen-only status state:", int(st.State))
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [16]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func main() {
	println("esp-twai-s31: TWAI self-test probe")
	for _, br := range []int{125000, 250000, 500000, 1000000} {
		runBitrate(br)
	}
	runFilter()
	runListenOnly()

	// API validation on hardware.
	if _, err := twai.New(twai.Config{Mode: twai.Mode(99), Bitrate: 500000}); !errors.Is(err, twai.ErrBadMode) {
		fail("bad mode validation", err)
	}
	if _, err := twai.New(twai.Config{TXPin: txPin, RXPin: rxPin, Mode: twai.ModeSelfTest, Bitrate: 500000, Filter: twai.Filter{ID: 0x800}}); !errors.Is(err, twai.ErrBadFilter) {
		fail("bad filter validation", err)
	}

	if failures == 0 {
		println("esp-twai-s31: ALL PASS")
	} else {
		println("esp-twai-s31:", failures, "FAILURES")
	}
}
