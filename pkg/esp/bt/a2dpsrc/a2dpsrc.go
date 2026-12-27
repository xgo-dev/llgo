// Package a2dpsrc binds llgo-compiled Go code to the ESP-IDF Bluedroid
// A2DP SOURCE profile: the device streams its own audio OUT to a connected
// Bluetooth speaker or headset. It rides the shared classic-BT stack that
// pkg/esp/bt brings up (one BTDM controller, one Bluedroid host, one ctrl
// mailbox) and is written as a caller of that package: bt.Init for the
// stack, bt.Subscribe for this profile's events, nothing in pkg/esp/bt
// changes shape.
//
// # Layout
//
// The C glue cannot live in pkg/esp/bt: a package declares LLGoFiles once,
// and bt's list already names its own glue. This package therefore compiles
// its own glue file (same include set, same ESP_PLATFORM gate) and shares
// the mailbox through the sibling glue's deliberate non-static seams -
// ctrl_push and s_ready - plus one more: the weak bt_a2dp_teardown default
// in the bt glue, which this glue's strong override joins to the stack
// teardown, so bt.Deinit tears the profile down with the host.
//
//	a2dpsrc.go                     public API, no build tag
//	a2dpsrc_baremetal_esp32s31.go  //go:build llgo && baremetal && esp32s31
//	                               - LLGoFiles (compiles the glue below)
//	                               - //go:linkname externs
//	a2dpsrc_stub.go                //go:build !(llgo && baremetal && esp32s31)
//	                               - host-build stubs (go vet/gopls)
//	_wrap/a2dp_src_glue.c          the C glue template (ESP_PLATFORM only)
//
// # Usage
//
// On the device (llgo build -target esp32s31-flash) the package drives the
// A2DP source profile through the glue; on any other build every call
// reports ErrUnsupported, so `go build` / `go vet` / gopls stay clean:
//
//	err := bt.Init()                       // shared stack bring-up
//	bt.SetName("llgo-a2dp-src")
//	bt.SetDiscoverable(true)               // optional: let peers find us
//	err = a2dpsrc.Enable()                 // profile init (waits its confirm)
//	conn, err := a2dpsrc.Connect(addr, 10000)
//	err = a2dpsrc.SetConfig(conn, 44100, 2)
//	err = a2dpsrc.MediaStart(conn, 5000)   // CHECK_SRC_RDY -> START handshake
//	for streaming {
//	    n := a2dpsrc.Write(pcm[:])         // S16 LE interleaved, non-blocking
//	}
//	a2dpsrc.MediaSuspend(conn, 5000)
//	a2dpsrc.Disconnect(conn, 5000)
//	a2dpsrc.Disable()
//	bt.Deinit()
//
// # Events
//
// The profile reports through the bt package's mailbox: subscribe with
// bt.Subscribe(a2dpsrc.EvConnected, ...) - the event kinds below are
// bt.EventKind values in the range the bt package leaves free (its SPP and
// sink kinds own 1..14; this profile continues at 15). Connect, SetConfig
// and the media calls wait for their confirmations internally; a control
// plane watching the same kinds gets independent copies, exactly like the
// SPP profile's internal waits.
//
// # Audio path
//
// The audio never enters Go. Write pushes PCM S16 LE (interleaved) into a
// static 32 KiB ring inside the glue; the stack's own media task pulls from
// it on the air side and SBC-encodes into the AVDTP stream (the stack's
// internal encoder - no external codec config). A drained ring is served as
// silence instead of stalling the pull, so a slow producer never tears the
// stream down; Stats makes the loss visible (delivered-vs-requested gap,
// silence and push-drop counters). Write is non-blocking and returns the
// bytes it accepted, so a producer can pace itself against the ring.
package a2dpsrc

import (
	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

// ---- error domain ----
//
// The A2DP segment bt.go reserves for this profile: 0x77xx (bt itself lives
// in 0x76xx; its doc pins 0x77xx as the classic-audio domain's own). Raw
// esp_err codes and esp_bt_status_t values pass through unchanged as bare
// esperr.Coded values; the sentinels below are the package's own
// conditions, and the segment codes stay on Error.Code as the diagnostic
// annotation.
const (
	codeGlueABI   = 0x7701
	codeNotReady  = 0x7702
	codeTimeout   = 0x107 // ESP_ERR_TIMEOUT, the esp_err domain
	codeUnsupport = 0x7F00
)

var (
	// ErrGlueABI reports a glue whose contract version differs from this
	// package's: the firmware's a2dp_src_glue.c copy and this package were
	// not built from the same source. A semantic sentinel carrying the
	// 0x7701 segment code on Error.Code as the diagnostic annotation.
	ErrGlueABI *esperr.Error
	// ErrNotReady reports a control call made before bt.Init completed (or
	// after bt.Deinit): the shared stack is down, no profile call can
	// start. A semantic sentinel with the 0x7702 segment annotation.
	ErrNotReady *esperr.Error
	// ErrTimeout reports a deadline that passed with the operation
	// unfinished (ESP_ERR_TIMEOUT). A semantic sentinel that keeps the
	// esp_err value (0x107) on Error.Code as the annotation.
	ErrTimeout *esperr.Error
	// ErrUnsupported is what a host build reports for every call: the
	// value the stub bindings return. A semantic sentinel with the 0x7F00
	// stub-tag annotation.
	ErrUnsupported *esperr.Error
)

// initSentinels builds the sentinel block. It runs from the package's
// entry points, not from package init: llgo never invokes this package's
// init, and the llgo var-initializer context does not execute the
// cross-package call that constructs an esperr value (both leave every
// sentinel nil, and the entry guards are the first consumers).
func initSentinels() {
	ErrGlueABI = newSentinel("esp/bt/a2dpsrc: glue abi mismatch", codeGlueABI)
	ErrNotReady = newSentinel("esp/bt/a2dpsrc: not ready", codeNotReady)
	ErrTimeout = newSentinel("esp/bt/a2dpsrc: timeout", codeTimeout)
	ErrUnsupported = newSentinel("esp/bt/a2dpsrc: unsupported", codeUnsupport)
}

// newSentinel declares a semantic sentinel that keeps its historical segment
// code on Error.Code as the annotation (the bt package's pattern).
func newSentinel(text string, code int32) *esperr.Error {
	return esperr.NewSentinel(text, code, "")
}

// errOf turns one raw pipeline code into the error this package returns (nil
// for ESP_OK): a bare esperr.Coded value named through the bt package's
// ErrName table, so a printed error reads like the stack's own vocabulary.
func errOf(code int32) error {
	if code == 0 {
		return nil
	}
	return esperr.Coded(code, bt.ErrName(code))
}

// subscription is the slice of bt.Subscription this package uses. The
// btReady/btSubscribe indirections let host tests fake the shared stack's
// readiness and event delivery without a running poller.
type subscription interface {
	Next(timeoutMs int32) (bt.Event, error)
	Close()
}

var btReady = bt.Ready
var btSubscribe = func(kinds ...bt.EventKind) subscription { return bt.Subscribe(kinds...) }

// ---- constants ----
const (
	// GlueWaitMs bounds Enable's and SetConfig's waits for the profile's
	// confirmations (each is one BTC-task round trip; five seconds covers
	// a busy bring-up).
	GlueWaitMs = 5000

	// CloseWaitMs bounds Disconnect's wait for the stack's disconnected
	// confirmation after a local disconnect request.
	CloseWaitMs = 5000

	// pollQuantumMs is the wait quantum the bounded calls share (mirrors
	// the bt package's convention: a non-positive timeout means one
	// quantum).
	pollQuantumMs = 20
)

// glueABIVersion is the contract version this package expects from the glue
// (llgo_a2dpsrc_abi). Bump both sides together when a signature or an event
// kind changes.
const glueABIVersion = 1

// ---- events ----
//
// EventKind values are ctrl-ring kinds 15..22, the range the bt package
// leaves free (SPP and the A2DP sink own 1..14). They reuse the bt.Event
// struct's existing fields; each kind's payload is documented on the
// constant and mirrored in the glue's kind table.
const (
	// EvProfState reports the A2DP profile finished (or failed: Status) an
	// init or deinit round trip: Status 1 = init success, 0 = deinit
	// success (esp_a2d_init_state_t). Enable waits for it internally.
	EvProfState bt.EventKind = 15
	// EvConnected reports the AVDTP connection to a sink came up: Handle
	// is the A2DP connection handle, Addr the peer's BD address. Connect
	// waits for it internally.
	EvConnected bt.EventKind = 16
	// EvDisconnected reports the AVDTP connection tore down: Status is
	// the reason (0 = normal local/remote disconnect, 1 = abnormal link
	// loss), Handle the connection handle, Addr the peer. Disconnect
	// waits for it internally.
	EvDisconnected bt.EventKind = 17
	// EvMediaAck reports a media-control round trip finished: Aux is the
	// command (MediaCheckRdy 1, MediaStart 2, MediaSuspend 3), Status the
	// ack (0 success, 1 failure, 2 busy = the previous command is still
	// in flight). MediaStart and MediaSuspend wait for theirs internally.
	// (Aux command values: 1 readiness check, 2 start, 3 suspend.)
	EvMediaAck bt.EventKind = 18
	// EvSinkCaps reports the connected sink's SBC codec capabilities (the
	// stack discovers them right after the connection): Aux is the sample
	// rate in Hz (0 = a non-SBC caps report), Status packs
	// minBitpool | maxBitpool<<8 | channels<<16, Handle the connection
	// handle. SetConfig's argument choice comes from here.
	EvSinkCaps bt.EventKind = 19
	// EvSetCfg reports the set-preferred-codec verdict: Handle is the
	// connection handle, Status the esp_bt_status_t verdict (0 =
	// ESP_BT_STATUS_SUCCESS). SetConfig waits for it internally.
	EvSetCfg bt.EventKind = 20
	// EvVolume reports a volume in Aux (0..127): either the peer
	// confirmed our SetVolume (the AVRCP CT response) or the peer moved
	// its own volume (VOLUME_CHANGE notification, when it announces one).
	EvVolume bt.EventKind = 21
	// EvAvrcConn reports the AVRCP control channel over the A2DP
	// connection came up (Aux 1) or went down (Aux 0): Handle is the
	// connection handle, Addr the peer. SetVolume needs it up.
	EvAvrcConn bt.EventKind = 22
)

// Media control commands (the esp_a2d_media_ctrl_t values the glue's
// media_ctrl call takes; the ack comes back through EvMediaAck). Internal
// plumbing - the API's MediaStart/MediaSuspend drive them.
const (
	mediaCheckRdy   int32 = 1
	mediaStartCmd   int32 = 2
	mediaSuspendCmd int32 = 3
)

// SBC's mandatory bitpool range (A2DP spec, SBC CIE): the preferred codec
// record carries it until the sink's caps report narrows it in the glue.
const (
	sbcMinBitpool int32 = 2
	sbcMaxBitpool int32 = 53
)

// ---- lifecycle ----

// Enable brings the A2DP source profile up: data-callback registration (the
// stack's media task pulls PCM from the glue's ring), AVRCP CT registration
// (absolute volume), profile init, AVRCP init - and waits for the profile's
// init confirmation with a GlueWaitMs bound, so the call returns after the
// profile can actually accept a Connect. It must be called after bt.Init.
// A second Enable before Disable reports the stack's invalid-state error.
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
			continue // a foreign kind: keep waiting within the bound
		}
		if ev.Status != 1 { // a deinit (or failure) state while enabling
			return errOf(ev.Status)
		}
		return nil
	}
}

// Disable tears the profile down (any connection dies with it, the ring
// resets, the counters zero). bt.Deinit runs the same teardown through the
// glue's bt_a2dp_teardown override, so an explicit Disable before Deinit is
// optional. Disabling a profile that is not up reports the stack's
// invalid-state error.
func Disable() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(disable())
}

// Connect opens the A2DP connection (signaling + transport) to the sink at
// addr (6 raw BD-address bytes, MSB first - the bt package's storage order)
// and returns the A2DP connection handle the other calls take. timeoutMs
// bounds the wait for the stack's connected confirmation; the sink's codec
// capabilities usually arrive as EvSinkCaps shortly after. A peer-initiated
// disconnect during the wait surfaces as that disconnect's reason.
func Connect(addr [6]uint8, timeoutMs int32) (uint32, error) {
	initSentinels()
	if !btReady() {
		return 0, ErrNotReady
	}
	sub := btSubscribe(EvConnected, EvDisconnected)
	defer sub.Close()
	if err := errOf(connect(&addr[0])); err != nil {
		return 0, err
	}
	for {
		ev, err := waitEvent(sub, timeoutMs)
		if err != nil {
			return 0, err
		}
		if ev.Kind == int32(EvConnected) {
			return ev.Handle, nil
		}
		if ev.Kind == int32(EvDisconnected) {
			if ev.Status != 0 {
				return 0, errOf(ev.Status)
			}
			// Status 0 is the normal-disconnect reason, not a success:
			// errOf(0) is nil and would report a zero handle as a live
			// connection. The connect attempt ended without one.
			return 0, esperr.Wrap("a2dpsrc: connect", errOf(0x103))
		}
	}
}

// Disconnect tears the A2DP connection down and waits (CloseWaitMs) for the
// disconnected confirmation. Disconnecting a handle that is already gone
// reports the stack's invalid-state error.
func Disconnect(conn uint32, timeoutMs int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvDisconnected)
	defer sub.Close()
	if err := errOf(disconnect(conn)); err != nil {
		return err
	}
	for {
		ev, err := waitEvent(sub, CloseWaitMs)
		if err != nil {
			return err
		}
		if ev.Kind == int32(EvDisconnected) {
			return nil
		}
	}
}

// SetConfig requests the SBC codec configuration for the connection:
// sampleRate in Hz (16000, 32000, 44100 or 48000) and channels (1 or 2).
// The glue builds the CIE record the stack intersects with the sink's
// capabilities (EvSinkCaps), so a request the peer cannot serve reports the
// set verdict's failure status - the same verdict also lands as EvSetCfg
// for a control plane. The negotiated configuration drives the PCM feeding
// rate and channel count: produce audio at the rate you requested here, or
// match whatever a later reconfiguration settles on.
func SetConfig(conn uint32, sampleRate, channels int) error {
	initSentinels()
	// The argument check runs before the Ready gate: it validates pure
	// input, needs no stack, and a bad argument must not masquerade as a
	// lifecycle state.
	switch sampleRate {
	case 16000, 32000, 44100, 48000:
	default:
		return esperr.Wrap("a2dpsrc: config", errOf(0x102)) // ESP_ERR_INVALID_ARG
	}
	if channels != 1 && channels != 2 {
		return esperr.Wrap("a2dpsrc: config", errOf(0x102))
	}
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvSetCfg)
	defer sub.Close()
	if err := errOf(setPrefMCC(conn, int32(sampleRate), int32(channels),
		sbcMinBitpool, sbcMaxBitpool)); err != nil {
		return err
	}
	for {
		ev, err := waitEvent(sub, GlueWaitMs)
		if err != nil {
			return err
		}
		if ev.Kind != int32(EvSetCfg) {
			continue
		}
		if ev.Status != 0 { // esp_bt_status_t: 0 = success
			return errOf(ev.Status)
		}
		return nil
	}
}

// MediaStart runs the source-side media handshake on a connected
// (and configured) connection: a readiness check, then the stream START,
// each waited with the timeoutMs bound. The ACK_BUSY form of an ack means
// the previous command is still in flight - MediaStart re-sends within the
// bound instead of surfacing it.
func MediaStart(conn uint32, timeoutMs int32) error {
	return mediaHandshake(conn, []int32{mediaCheckRdy, mediaStartCmd}, timeoutMs)
}

// MediaSuspend suspends the stream (the peer keeps the connection). The
// same ack discipline as MediaStart, without the readiness check.
func MediaSuspend(conn uint32, timeoutMs int32) error {
	return mediaHandshake(conn, []int32{mediaSuspendCmd}, timeoutMs)
}

// mediaHandshake sends each command in turn and waits for its success ack
// within one overall deadline. ACK_BUSY (the previous command still in
// flight) re-sends the same command; a foreign ack (a straggler from an
// earlier command) is skipped; the ack's command field discriminates the
// rounds.
func mediaHandshake(conn uint32, cmds []int32, timeoutMs int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvMediaAck)
	defer sub.Close()
	deadline := nowMs() + bound(timeoutMs)
	for _, cmd := range cmds {
		sent := false
		for !sent {
			if err := errOf(mediaCtrl(conn, cmd)); err != nil {
				return err
			}
			acked := false
			for !acked {
				ev, err := sub.Next(0) // non-blocking peek
				if err == nil && ev.Kind == int32(EvMediaAck) && ev.Aux == cmd {
					if ev.Status == 2 { // ACK_BUSY: previous command draining
						break // re-send the same command
					}
					if ev.Status != 0 {
						return errOf(ev.Status)
					}
					acked = true // this command's round trip is done
				}
				if int32(nowMs())-deadline >= 0 {
					return ErrTimeout
				}
				pollRest()
			}
			sent = acked
		}
	}
	return nil
}

// ---- audio path ----

// Write pushes one chunk of PCM (S16 LE, interleaved samples) into the
// glue's ring for the stack's encoder to pull. The call never blocks and
// never allocates: it returns the number of bytes accepted - a zero means
// the ring was full (or the profile is not up) and the whole chunk was
// dropped, which the producer answers by waiting one audio-chunk period
// and retrying. Write and the ring are a single-goroutine contract:
// exactly one goroutine feeds the audio, the same shape as an SPPConn.Read.
//
// The chunk is copied, so the caller's buffer is free as soon as Write
// returns; keep chunks whole-sample aligned (a multiple of 2 bytes, or of
// 4 for stereo) or the stream's sample framing drifts.
func Write(pcm []byte) int {
	initSentinels()
	return int(write(&pcm[0], int32(len(pcm))))
}

// Stats reports the audio path's byte counters since Enable (or the last
// Disable): requested is what the stack's encoder asked for, delivered is
// what the ring could serve, silence is the zero-filled remainder (the
// underrun telemetry), and pushDrop is what a full ring rejected on the
// Write side. requested-delivered-silence stays within one in-flight chunk;
// a steadily growing silence means the producer is starving the stream.
func Stats() (requested, delivered, silence, pushDrop uint32) {
	initSentinels()
	stats(&requested, &delivered, &silence, &pushDrop)
	return requested, delivered, silence, pushDrop
}

// ---- arena telemetry ----

// ArenaStats reports the blob arena's live usage: the profile's media-task
// and AVDTP allocations land in the OSAL's static arena, and the session's
// usage level is the evidence the SRAM sizing decisions ride on. Intended
// for run telemetry (the demo prints it alongside Stats), not for control.
func ArenaStats() (used, total uint32) {
	initSentinels()
	arenaStats(&used, &total)
	return used, total
}

// ---- volume ----

// SetVolume pushes an absolute volume (0..127) to the connected sink's
// AVRCP controller. Fire-and-forget: the confirmed value arrives later as
// an EvVolume record. Reports the stack's invalid-state error while no
// A2DP connection is up (the AVRCP channel rides it).
func SetVolume(volume uint8) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(volumeSet(int32(volume)))
}

// ---- shared wait plumbing ----
//
// The llgo scheduler is cooperative: the wait loops above yield with
// Gosched and rest the FreeRTOS task one tick per pass, the same pacing the
// bt package's poller and SPP read loop use, so a waiting call feeds the
// idle tasks and the watchdog while it waits.

// bound turns a call's timeout argument into the wall-clock bound the
// loops use: non-positive means one pollQuantumMs quantum (the bt
// package's convention).
func bound(timeoutMs int32) int32 {
	if timeoutMs > 0 {
		return timeoutMs
	}
	return pollQuantumMs
}

// waitEvent waits (whole bound, one Subscription.Next call at a time) for
// the subscription's next event, skipping only the mailbox's overflow
// records: overflow reports go to every subscriber and carry no state this
// package consumes, but they must not terminate a wait that would otherwise
// still have time left. The first real event wins; a drained bound reports
// ErrTimeout.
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

// pollRest is one passive wait slice between deadline checks: hand the
// scheduler to other goroutines, then rest the FreeRTOS task one tick so
// the idle tasks and the watchdog are fed while nothing is runnable here.
func pollRest() {
	gosched()
	vTaskDelay(1)
}
