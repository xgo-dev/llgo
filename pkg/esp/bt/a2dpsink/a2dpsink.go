// Package a2dpsink binds llgo-compiled Go code to the ESP-IDF Bluedroid A2DP
// SINK profile: a phone or other A2DP source streams audio to this device,
// the stack decodes SBC to PCM (S16 LE), and the glue stages that PCM in a
// ring the caller drains with Read for playback (for example into pkg/esp/i2s).
//
// # Layout
//
//	a2dpsink.go                    public API, no build tag
//	a2dpsink_baremetal_esp32s31.go //go:build llgo && baremetal && esp32s31
//	a2dpsink_stub.go               //go:build !(llgo && baremetal && esp32s31)
//	_wrap/a2dp_sink_glue.c         C glue (ESP_PLATFORM only)
//
// The package rides the shared classic-BT stack pkg/esp/bt brings up and
// publishes through its ctrl mailbox: subscribe with bt.Subscribe(...) using
// the event kinds below (the bt package's 9..12 A2DP kinds plus a profile
// state kind 30 and audio state kind 31).
//
// # Audio path
//
// The stack's decoded-PCM data callback runs on the BTC task and only copies
// into a static 32 KiB SPSC ring; it never blocks and never enters Go. A full
// ring drops the bytes that do not fit and counts them (Stats). The caller
// drains the ring with Read: a non-positive timeout is non-blocking, a
// positive timeout waits for data up to that many milliseconds.
//
// # Lifecycle and AVRCP
//
// Enable waits for the profile's init confirmation, Disable tears the profile
// down (bt.Deinit also runs the teardown hook). To use the AVRCP controller
// alongside the sink, call avrc.Enable before a2dpsink.Enable: Bluedroid
// requires AVRCP to be initialized before A2DP. A2DP has a single global
// callback, so do not enable a2dpsrc and a2dpsink in the same firmware.
package a2dpsink

import (
	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

const (
	codeGlueABI   = 0x7711
	codeNotReady  = 0x7712
	codeTimeout   = 0x107
	codeUnsupport = 0x7F00
)

var (
	ErrGlueABI     *esperr.Error
	ErrNotReady    *esperr.Error
	ErrTimeout     *esperr.Error
	ErrUnsupported *esperr.Error
)

func initSentinels() {
	ErrGlueABI = newSentinel("esp/bt/a2dpsink: glue abi mismatch", codeGlueABI)
	ErrNotReady = newSentinel("esp/bt/a2dpsink: not ready", codeNotReady)
	ErrTimeout = newSentinel("esp/bt/a2dpsink: timeout", codeTimeout)
	ErrUnsupported = newSentinel("esp/bt/a2dpsink: unsupported", codeUnsupport)
}

func newSentinel(text string, code int32) *esperr.Error {
	return esperr.NewSentinel(text, code, "")
}

func errOf(code int32) error {
	switch code {
	case 0:
		return nil
	case codeTimeout:
		return ErrTimeout
	case codeUnsupport:
		return ErrUnsupported
	}
	return esperr.Coded(code, bt.ErrName(code))
}

type subscription interface {
	Next(timeoutMs int32) (bt.Event, error)
	Close()
}

var btReady = bt.Ready
var btSubscribe = func(kinds ...bt.EventKind) subscription { return bt.Subscribe(kinds...) }

const (
	GlueWaitMs     = 5000
	CloseWaitMs    = 5000
	pollQuantumMs  = 20
	glueABIVersion = 1
)

// Event kinds published by the sink glue. The A2DP data events reuse the bt
// package's 9..12 vocabulary; profile/audio state use the next free kinds.
const (
	EvConnected    bt.EventKind = bt.EvA2DPConnected
	EvDisconnected bt.EventKind = bt.EvA2DPDisconnected
	EvAudioCfg     bt.EventKind = bt.EvA2DPAudioCfg
	EvVolume       bt.EventKind = bt.EvA2DPVolume
	EvProfState    bt.EventKind = 30 // Status: esp_a2d_init_state_t (1 init ok, 0 deinit)
	EvAudioState   bt.EventKind = 31 // Aux: esp_a2d_audio_state_t (1 started, 0 suspended)
)

// Enable registers the sink callbacks and brings the profile up, waiting for
// the stack's init confirmation. It must be called after bt.Init (and after
// avrc.Enable when using the AVRCP controller).
func Enable() error {
	initSentinels()
	if abi() != glueABIVersion {
		return ErrGlueABI
	}
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvProfState)
	defer sub.Close()
	if err := errOf(enable()); err != nil {
		return err
	}
	for {
		ev, err := waitEvent(sub, GlueWaitMs)
		if err != nil {
			return err
		}
		if ev.Kind != int32(EvProfState) {
			continue
		}
		if ev.Status == 1 {
			return nil
		}
		return esperr.Wrap("a2dpsink: enable", errOf(0x103))
	}
}

// Disable tears the sink profile down and resets the PCM ring and counters.
func Disable() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(disable())
}

// Connect asks the sink to connect to the A2DP source at addr (6 BD-address
// bytes, MSB first) and waits for the connected confirmation.
func Connect(addr [6]uint8, timeoutMs int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvConnected, EvDisconnected)
	defer sub.Close()
	if err := errOf(connect(&addr[0])); err != nil {
		return err
	}
	deadline := nowMs() + bound(timeoutMs)
	for {
		ev, err := sub.Next(0)
		if err == nil {
			if ev.Kind == int32(EvConnected) {
				return nil
			}
			if ev.Kind == int32(EvDisconnected) {
				return esperr.Wrap("a2dpsink: connect", errOf(0x103))
			}
		}
		if int32(nowMs())-deadline >= 0 {
			return ErrTimeout
		}
		pollRest()
	}
}

// Disconnect tears the A2DP link to addr down and waits for the disconnect
// confirmation.
func Disconnect(addr [6]uint8, timeoutMs int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvDisconnected)
	defer sub.Close()
	if err := errOf(disconnect(&addr[0])); err != nil {
		return err
	}
	deadline := nowMs() + bound(timeoutMs)
	for {
		ev, err := sub.Next(0)
		if err == nil && ev.Kind == int32(EvDisconnected) {
			return nil
		}
		if int32(nowMs())-deadline >= 0 {
			return ErrTimeout
		}
		pollRest()
	}
}

// Read drains decoded PCM (S16 LE, interleaved) from the sink ring. A
// non-positive timeout returns immediately with 0 bytes when the ring is
// empty; a positive timeout waits up to timeoutMs for data and returns
// ErrTimeout if none arrives. The return value is the number of bytes copied.
func Read(pcm []byte, timeoutMs int32) (int, error) {
	initSentinels()
	if len(pcm) == 0 {
		return 0, nil
	}
	deadline := nowMs() + bound(timeoutMs)
	for {
		if n := int(read(&pcm[0], int32(len(pcm)))); n > 0 {
			return n, nil
		}
		if timeoutMs <= 0 {
			return 0, nil
		}
		if int32(nowMs())-deadline >= 0 {
			return 0, ErrTimeout
		}
		pollRest()
	}
}

// Stats reports byte counters since Enable: bytes the stack delivered to the
// glue, bytes Read delivered to the caller, and bytes dropped because the
// ring was full.
func Stats() (received, delivered, dropped uint32) {
	initSentinels()
	stats(&received, &delivered, &dropped)
	return received, delivered, dropped
}

func bound(timeoutMs int32) int32 {
	if timeoutMs > 0 {
		return timeoutMs
	}
	return pollQuantumMs
}

func waitEvent(sub subscription, timeoutMs int32) (bt.Event, error) {
	for {
		ev, err := sub.Next(bound(timeoutMs))
		if err != nil {
			return bt.Event{}, ErrTimeout
		}
		if ev.Kind == int32(bt.EvOverflow) {
			continue
		}
		return ev, nil
	}
}

func pollRest() {
	gosched()
	vTaskDelay(1)
}
