// Package avrc binds llgo-compiled Go code to the ESP-IDF Bluedroid AVRCP
// CONTROLLER (CT) role: connect/wait for the control channel over an A2DP
// link, push absolute volume, send transport commands (play, pause, next,
// previous, stop), and receive volume/play-status/notification events.
//
// # Layout
//
//	avrc.go                    public API, no build tag
//	avrc_baremetal_esp32s31.go //go:build llgo && baremetal && esp32s31
//	avrc_stub.go               //go:build !(llgo && baremetal && esp32s31)
//	_wrap/avrc_glue.c          C glue (ESP_PLATFORM only)
//
// Events are published through the shared bt ctrl mailbox. The volume and
// connection kinds reuse the values a2dpsrc already publishes (21/22), so an
// a2dpsrc subscriber keeps receiving them when this package owns the AVRCP
// callback; the controller-only events use kinds 23, 27, 28 and 29.
//
// Bluedroid has no standalone AVRCP connect API: the AVRCP control channel is
// established with the A2DP link. Connect therefore waits for the CT
// connection state event (and returns immediately when the glue reports the
// channel already up). For an A2DP sink, call Enable before a2dpsink.Enable
// (Bluedroid requires AVRCP to initialize before A2DP). For an A2DP source,
// call a2dpsrc.Enable first and then Enable (the later registration owns the
// single AVRCP callback and republishes the same 21/22 kinds).
package avrc

import (
	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

const (
	codeGlueABI    = 0x7711
	codeNotReady   = 0x7712
	codeInitFailed = 0x7713
	codeTimeout    = 0x107
	codeUnsupport  = 0x7F00
)

var (
	ErrGlueABI     *esperr.Error
	ErrNotReady    *esperr.Error
	ErrInitFailed  *esperr.Error
	ErrTimeout     *esperr.Error
	ErrUnsupported *esperr.Error
)

func initSentinels() {
	ErrGlueABI = newSentinel("esp/bt/avrc: glue abi mismatch", codeGlueABI)
	ErrNotReady = newSentinel("esp/bt/avrc: not ready", codeNotReady)
	ErrInitFailed = newSentinel("esp/bt/avrc: init failed", codeInitFailed)
	ErrTimeout = newSentinel("esp/bt/avrc: timeout", codeTimeout)
	ErrUnsupported = newSentinel("esp/bt/avrc: unsupported", codeUnsupport)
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
	case codeInitFailed:
		return ErrInitFailed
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
	pollQuantumMs  = 20
	glueABIVersion = 1
)

// Event kinds. Volume and AvrcConn match a2dpsrc's kinds so both packages'
// subscribers see the same records.
const (
	// EvVolume reports a volume 0..127 in Aux (response to SetVolume or a
	// VOLUME_CHANGE notification from the target).
	EvVolume bt.EventKind = 21
	// EvAvrcConn reports the AVRCP control channel: Aux 1 connected, 0 down;
	// Handle is the A2DP connection handle and Addr the peer.
	EvAvrcConn bt.EventKind = 22
	// EvProfState reports the AVRCP CT init state: Status is
	// esp_avrc_init_state_t (0 success, 1 already, 2 fail, ...).
	EvProfState bt.EventKind = 23
	// EvPlayStatus reports a playback status: Aux is the
	// esp_avrc_playback_stat_t value, Handle the song length in ms and
	// Status the song position in ms (zero for a change notification).
	EvPlayStatus bt.EventKind = 27
	// EvPassThrough reports a passthrough response: Status is the response
	// code, Handle the key code and Aux the key state (0 pressed, 1 released).
	EvPassThrough bt.EventKind = 28
	// EvRemoteFeatures reports the peer's AVRCP features: Handle is feat_mask,
	// Status tg_feat_flag and Addr the peer.
	EvRemoteFeatures bt.EventKind = 29
)

// Passthrough key codes (esp_avrc_pt_cmd_t values).
const (
	keyPlay  int32 = 0x44
	keyStop  int32 = 0x45
	keyPause int32 = 0x46
	keyNext  int32 = 0x4B // ESP_AVRC_PT_CMD_FORWARD
	keyPrev  int32 = 0x4C // ESP_AVRC_PT_CMD_BACKWARD
)

// Enable registers the AVRCP CT callback and initializes the controller,
// waiting for the profile state event. Success and "already initialized" both
// succeed. Call it after bt.Init; for the A2DP sink call it before
// a2dpsink.Enable.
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
		if ev.Status == 0 || ev.Status == 1 {
			return nil
		}
		return ErrInitFailed
	}
}

// Disable tears the AVRCP controller down.
func Disable() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(disable())
}

// IsConnected reports whether the glue currently sees an AVRCP control channel.
func IsConnected() bool {
	initSentinels()
	return connected() != 0
}

// Connect waits for the AVRCP control channel to come up (the A2DP link
// establishes it). It returns immediately if the channel is already up; a
// disconnect event while waiting is reported as an error.
func Connect(addr [6]uint8, timeoutMs int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	if connected() != 0 {
		return nil
	}
	sub := btSubscribe(EvAvrcConn)
	defer sub.Close()
	deadline := nowMs() + bound(timeoutMs)
	for {
		ev, err := sub.Next(0)
		if err == nil && ev.Kind == int32(EvAvrcConn) {
			if ev.Aux == 1 {
				if addr != [6]uint8{} && ev.Addr != addr {
					// A different peer connected; keep waiting for ours.
				} else {
					return nil
				}
			} else {
				return esperr.Wrap("avrc: connect", errOf(0x103))
			}
		}
		if int32(nowMs())-deadline >= 0 {
			return ErrTimeout
		}
		pollRest()
	}
}

// SetVolume sends an absolute volume (0..127) to the AVRCP target. The
// confirmed value arrives later as EvVolume.
func SetVolume(volume uint8) error {
	initSentinels()
	if volume > 127 {
		return esperr.Wrap("avrc: volume", errOf(0x102))
	}
	if !btReady() {
		return ErrNotReady
	}
	return errOf(setVolume(int32(volume)))
}

// Play sends the PLAY passthrough command (press + release).
func Play() error { return sendKey(keyPlay) }

// Pause sends the PAUSE passthrough command.
func Pause() error { return sendKey(keyPause) }

// Next sends the FORWARD (next track) passthrough command.
func Next() error { return sendKey(keyNext) }

// Prev sends the BACKWARD (previous track) passthrough command.
func Prev() error { return sendKey(keyPrev) }

// Stop sends the STOP passthrough command.
func Stop() error { return sendKey(keyStop) }

func sendKey(key int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(passthrough(key))
}

// GetPlayStatus requests the target's current playback status; the response
// arrives as EvPlayStatus.
func GetPlayStatus() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(getPlayStatus())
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
