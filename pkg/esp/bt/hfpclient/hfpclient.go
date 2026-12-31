// Package hfpclient binds llgo-compiled Go code to the ESP-IDF Bluedroid
// HFP Hands-Free client (HF) role: connect a Hands-Free unit to a phone's
// audio gateway, wait for the service-level connection (SLC), observe call
// and network indicators, and control calls, audio, and voice recognition.
//
// # Layout
//
//	hfpclient.go                    public API, no build tag
//	hfpclient_baremetal_esp32s31.go //go:build llgo && baremetal && esp32s31
//	hfpclient_stub.go               //go:build !(llgo && baremetal && esp32s31)
//	_wrap/hfp_client_glue.c         C glue (ESP_PLATFORM only)
//
// Events are published through the shared bt ctrl mailbox; subscribe with
// bt.Subscribe(...) using the kinds below (40..61). The glue only copies
// events on the BTC task and never enters Go; Go polls and fans out events.
// Caller numbers and operator names are kept in a small C-side seqlock
// snapshot and fetched with LastText after the matching event.
//
// Bluedroid's HFP client API is asynchronous: Enable waits for the profile
// init event, Connect waits for ESP_HF_CLIENT_CONNECTION_STATE_SLC_CONNECTED,
// and ConnectAudio waits for the audio state event. Dial/Answer/Reject and
// the other call-control commands return once the stack queued the AT
// command; their results arrive through the event kinds below.
//
// # SCO audio
//
// This build uses the HCI SCO data path with wideband speech off, so the
// audio is 8 kHz/16-bit mono CVSD PCM and Bluedroid's legacy pull callbacks
// (esp_hf_client_register_data_callback) are the active interface. StartAudio
// registers those callbacks and enables two 1 KiB static SPSC rings (2 KiB
// total SRAM; no heap allocation). ReadAudio drains received PCM and
// WriteAudio queues PCM for outgoing packets (non-blocking; retry the
// remainder when the ring is full). The callbacks run on the BTC/BTA tasks
// and only memcpy into/out of the rings - they never enter Go or block.
// StopAudio gates and clears the path; HFP Disable also stops it.
package hfpclient

import (
	"github.com/xgo-dev/llgo/pkg/esp/bt"
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
)

const (
	codeGlueABI         = 0x7811
	codeNotReady        = 0x7812
	codeInitFailed      = 0x7813
	codeDeinitFailed    = 0x7814
	codeAudioNotStarted = 0x7815
	codeTimeout         = 0x107
	codeInvalidArg      = 0x102
	codeUnsupport       = 0x7F00
)

var (
	ErrGlueABI         *esperr.Error
	ErrNotReady        *esperr.Error
	ErrInitFailed      *esperr.Error
	ErrDeinitFailed    *esperr.Error
	ErrAudioNotStarted *esperr.Error
	ErrTimeout         *esperr.Error
	ErrInvalidArg      *esperr.Error
	ErrUnsupported     *esperr.Error
)

func initSentinels() {
	ErrGlueABI = newSentinel("esp/bt/hfpclient: glue abi mismatch", codeGlueABI)
	ErrNotReady = newSentinel("esp/bt/hfpclient: not ready", codeNotReady)
	ErrInitFailed = newSentinel("esp/bt/hfpclient: init failed", codeInitFailed)
	ErrDeinitFailed = newSentinel("esp/bt/hfpclient: deinit failed", codeDeinitFailed)
	ErrAudioNotStarted = newSentinel("esp/bt/hfpclient: audio not started", codeAudioNotStarted)
	ErrTimeout = newSentinel("esp/bt/hfpclient: timeout", codeTimeout)
	ErrInvalidArg = newSentinel("esp/bt/hfpclient: invalid argument", codeInvalidArg)
	ErrUnsupported = newSentinel("esp/bt/hfpclient: unsupported", codeUnsupport)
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
	case codeAudioNotStarted:
		return ErrAudioNotStarted
	case codeInvalidArg:
		return ErrInvalidArg
	case codeUnsupport:
		return ErrUnsupported
	}
	return esperr.Coded(code, bt.ErrName(code))
}

func wrapArg(op string) error {
	return esperr.Wrap("hfpclient: "+op, ErrInvalidArg)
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

	hfpTextCap = 64
)

// Event kinds. HFP owns 40..61 in the shared ctrl-ring vocabulary (SPP owns
// 1..8, A2DP 9..14/30..32, AVRCP 21..23/27..29).
const (
	// EvProfState reports the profile init/deinit state in Status
	// (esp_hf_prof_state_t: 0 init success, 1 already, 2 fail, 3 deinit
	// success, 4 deinit already, 5 deinit fail).
	EvProfState bt.EventKind = 40
	// EvConnState reports the RFCOMM/SLC state in Status
	// (esp_hf_client_connection_state_t: 0 disconnected, 1 connecting,
	// 2 connected, 3 SLC connected, 4 disconnecting), Aux is peer_feat,
	// Handle is chld_feat, Addr is the peer.
	EvConnState bt.EventKind = 41
	// EvAudioState reports the (e)SCO audio state in Status
	// (0 disconnected, 1 connecting, 2 connected, 3 connected mSBC),
	// Handle is the sync connection handle, Aux the preferred frame size,
	// Addr the peer.
	EvAudioState bt.EventKind = 42
	// EvCall reports the call indicator in Status (0 no calls, 1 in progress).
	EvCall bt.EventKind = 43
	// EvCallSetup reports the call setup indicator in Status (0 idle,
	// 1 incoming, 2 outgoing dialing, 3 outgoing alerting).
	EvCallSetup bt.EventKind = 44
	// EvCallHeld reports the call held indicator in Status.
	EvCallHeld bt.EventKind = 45
	// EvService reports network service availability in Status.
	EvService bt.EventKind = 46
	// EvSignal reports signal strength 0..5 in Status.
	EvSignal bt.EventKind = 47
	// EvRoaming reports roaming status in Status.
	EvRoaming bt.EventKind = 48
	// EvBattery reports battery level 0..5 in Status.
	EvBattery bt.EventKind = 49
	// EvVolumeControl reports an AG volume command: Status is the target
	// (0 speaker, 1 microphone), Aux the gain 0..15.
	EvVolumeControl bt.EventKind = 50
	// EvAtResponse reports an AT result code in Status
	// (esp_hf_at_response_code_t) and a CME error in Aux.
	EvAtResponse bt.EventKind = 51
	// EvBTRH reports the call response-and-hold status in Status.
	EvBTRH bt.EventKind = 52
	// EvRing reports an incoming-call ring indication.
	EvRing bt.EventKind = 53
	// EvVoiceRecognition reports the voice-recognition state in Status.
	EvVoiceRecognition bt.EventKind = 54
	// EvInBandRing reports the in-band ring tone state in Status.
	EvInBandRing bt.EventKind = 55
	// EvClip reports a calling line identification; LastText holds the
	// caller number.
	EvClip bt.EventKind = 56
	// EvCcwa reports a call-waiting number; LastText holds the number.
	EvCcwa bt.EventKind = 57
	// EvCnum reports a subscriber number response: Status is the service
	// type, LastText holds the number.
	EvCnum bt.EventKind = 58
	// EvOperator reports a current-operator response; LastText holds the
	// operator name.
	EvOperator bt.EventKind = 59
	// EvBinp reports the last voice-tag number; LastText holds it.
	EvBinp bt.EventKind = 60
	// EvCurrentCall reports one CLCC entry: Status is the call index,
	// Handle is dir<<16 | status, Aux is the multi-party flag, and
	// LastText holds the optional number.
	EvCurrentCall bt.EventKind = 61
)

// Enable registers the HFP client callback, initializes the profile, and
// waits for the profile init confirmation. Call it after bt.Init.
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

// Disable tears the HFP client profile down and waits for its deinit
// confirmation. It is also run by bt.Deinit's teardown hook.
func Disable() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvProfState)
	defer sub.Close()
	if err := errOf(disable()); err != nil {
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
		if ev.Status == 3 || ev.Status == 4 {
			return nil
		}
		return ErrDeinitFailed
	}
}

// IsConnected reports whether the service-level connection (SLC) is up.
func IsConnected() bool {
	initSentinels()
	return connected() != 0
}

// Connect establishes the HFP SLC to the audio gateway at addr and waits
// until ESP_HF_CLIENT_CONNECTION_STATE_SLC_CONNECTED is reported.
func Connect(addr [6]uint8, timeoutMs int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvConnState)
	defer sub.Close()
	if err := errOf(connect(&addr[0])); err != nil {
		return err
	}
	deadline := int64(nowMs()) + int64(bound(timeoutMs))
	for {
		ev, err := sub.Next(0)
		if err == nil && ev.Kind == int32(EvConnState) {
			if addr != [6]uint8{} && ev.Addr != addr {
				// A different peer's event; keep waiting for ours.
			} else if ev.Status == 3 {
				return nil
			} else if ev.Status == 0 {
				return esperr.Wrap("hfpclient: connect", errOf(0x103))
			}
		}
		if int64(nowMs())-deadline >= 0 {
			return ErrTimeout
		}
		pollRest()
	}
}

// Disconnect tears the HFP connection to addr down and waits for the
// disconnected state.
func Disconnect(addr [6]uint8, timeoutMs int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvConnState)
	defer sub.Close()
	if err := errOf(disconnect(&addr[0])); err != nil {
		return err
	}
	deadline := int64(nowMs()) + int64(bound(timeoutMs))
	for {
		ev, err := sub.Next(0)
		if err == nil && ev.Kind == int32(EvConnState) &&
			(addr == [6]uint8{} || ev.Addr == addr) && ev.Status == 0 {
			return nil
		}
		if int64(nowMs())-deadline >= 0 {
			return ErrTimeout
		}
		pollRest()
	}
}

// ConnectAudio establishes the (e)SCO audio connection to addr and waits
// for the connected state (CVSD or mSBC).
func ConnectAudio(addr [6]uint8, timeoutMs int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvAudioState)
	defer sub.Close()
	if err := errOf(connectAudio(&addr[0])); err != nil {
		return err
	}
	deadline := int64(nowMs()) + int64(bound(timeoutMs))
	for {
		ev, err := sub.Next(0)
		if err == nil && ev.Kind == int32(EvAudioState) &&
			(addr == [6]uint8{} || ev.Addr == addr) {
			if ev.Status == 2 || ev.Status == 3 {
				return nil
			}
			if ev.Status == 0 {
				return esperr.Wrap("hfpclient: connect audio", errOf(0x103))
			}
		}
		if int64(nowMs())-deadline >= 0 {
			return ErrTimeout
		}
		pollRest()
	}
}

// DisconnectAudio tears the (e)SCO audio connection down and waits for the
// disconnected state.
func DisconnectAudio(addr [6]uint8, timeoutMs int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	sub := btSubscribe(EvAudioState)
	defer sub.Close()
	if err := errOf(disconnectAudio(&addr[0])); err != nil {
		return err
	}
	deadline := int64(nowMs()) + int64(bound(timeoutMs))
	for {
		ev, err := sub.Next(0)
		if err == nil && ev.Kind == int32(EvAudioState) &&
			(addr == [6]uint8{} || ev.Addr == addr) && ev.Status == 0 {
			return nil
		}
		if int64(nowMs())-deadline >= 0 {
			return ErrTimeout
		}
		pollRest()
	}
}

// Answer answers an incoming call.
func Answer() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(answer())
}

// Reject rejects an incoming call or terminates an ongoing call (AT+CHUP).
func Reject() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(reject())
}

// Dial places a call to number (1..32 bytes, no NUL). The call state is
// reported through EvCallSetup / EvCall.
func Dial(number string) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	if len(number) == 0 || len(number) > 32 {
		return wrapArg("dial")
	}
	var buf [33]byte
	for i := 0; i < len(number); i++ {
		if number[i] == 0 {
			return wrapArg("dial")
		}
		buf[i] = number[i]
	}
	return errOf(dial(&buf[0]))
}

// DialMemory dials a memory location on the audio gateway.
func DialMemory(location int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	if location < 0 {
		return wrapArg("dial memory")
	}
	return errOf(dialMemory(location))
}

// SendCHLD sends an AT+CHLD call-hold/multiparty command (cmd 0..6) with an
// optional call index (used by the 1x/2x variants).
func SendCHLD(cmd, idx int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	if cmd < 0 || cmd > 6 || idx < 0 {
		return wrapArg("send chld")
	}
	return errOf(sendCHLD(cmd, idx))
}

// SendBTRH sends an AT+BTRH response-and-hold command (0 hold, 1 accept,
// 2 reject).
func SendBTRH(cmd int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	if cmd < 0 || cmd > 2 {
		return wrapArg("send btrh")
	}
	return errOf(sendBTRH(cmd))
}

// SetVolume sends a speaker/microphone gain (target 0 speaker, 1 mic;
// volume 0..15) to the audio gateway.
func SetVolume(target, volume int32) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	if (target != 0 && target != 1) || volume < 0 || volume > 15 {
		return wrapArg("set volume")
	}
	return errOf(setVolume(target, volume))
}

// StartVoiceRecognition asks the audio gateway to start voice recognition.
func StartVoiceRecognition() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(startVR())
}

// StopVoiceRecognition asks the audio gateway to stop voice recognition.
func StopVoiceRecognition() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(stopVR())
}

// QueryCurrentCalls asks the audio gateway for the current call list
// (answers as EvCurrentCall events).
func QueryCurrentCalls() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(queryCalls())
}

// QueryOperator asks for the current network operator name (answers as
// EvOperator; read the name with LastText).
func QueryOperator() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(queryOperator())
}

// RetrieveSubscriberInfo asks for the subscriber number (answers as EvCnum).
func RetrieveSubscriberInfo() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(retrieveSubscriber())
}

// SendDTMF sends one DTMF digit ('0'..'9', '*', or '#').
func SendDTMF(code byte) error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	if !((code >= '0' && code <= '9') || code == '*' || code == '#') {
		return wrapArg("send dtmf")
	}
	return errOf(sendDTMF(int32(code)))
}

// SendNREC sends the NREC (noise reduction/echo cancellation) command.
func SendNREC() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(sendNREC())
}

// RequestLastVoiceTag asks for the number attached to the last voice tag
// (answers as EvBinp).
func RequestLastVoiceTag() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(requestLastVoiceTag())
}

// StartAudio registers the SCO HCI data callbacks and enables the PCM rings.
// With WBS off and the HCI data path configured for this S31 profile, the
// stream is 8 kHz, 16-bit, mono CVSD PCM. It can be called before or after
// ConnectAudio; use AudioConnected/EvAudioState to know when audio is live.
func StartAudio() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(audioStart())
}

// StopAudio disables the PCM rings (the legacy callbacks cannot be
// unregistered in IDF, so the glue gates them off) and clears buffered audio.
func StopAudio() error {
	initSentinels()
	if !btReady() {
		return ErrNotReady
	}
	return errOf(audioStop())
}

// AudioConnected reports whether the (e)SCO audio link is currently up.
func AudioConnected() bool {
	initSentinels()
	return audioConnected() != 0
}

// audioError maps a negative C audio return to a sentinel/error. The C glue
// returns -ESP_ERR_INVALID_STATE when audio was not started and
// -ESP_ERR_INVALID_ARG for a bad pointer.
func audioError(rc int32) error {
	if rc >= 0 {
		return nil
	}
	switch -rc {
	case codeInvalidArg:
		return ErrInvalidArg
	case codeUnsupport:
		return ErrUnsupported
	case 0x103, codeAudioNotStarted:
		return ErrAudioNotStarted
	default:
		return esperr.Coded(-rc, bt.ErrName(-rc))
	}
}

// ReadAudio drains received SCO PCM into pcm. A non-positive timeout is
// non-blocking (returns 0, nil when no data); a positive timeout waits up to
// timeoutMs and returns ErrTimeout if no audio arrives. The return value is
// the number of bytes copied.
func ReadAudio(pcm []byte, timeoutMs int32) (int, error) {
	initSentinels()
	if len(pcm) == 0 {
		return 0, nil
	}
	deadline := int64(nowMs()) + int64(bound(timeoutMs))
	for {
		n := int(audioRead(&pcm[0], int32(len(pcm))))
		if n < 0 {
			return 0, audioError(int32(n))
		}
		if n > 0 {
			return n, nil
		}
		if timeoutMs <= 0 {
			return 0, nil
		}
		if int64(nowMs())-deadline >= 0 {
			return 0, ErrTimeout
		}
		pollRest()
	}
}

// WriteAudio queues PCM samples for the next outgoing SCO packet(s). It is
// non-blocking and may accept fewer than len(pcm) bytes when the small TX
// ring is full; callers should retry the remainder after the audio task pulls
// data. It returns the number of bytes copied into the ring.
func WriteAudio(pcm []byte) (int, error) {
	initSentinels()
	if len(pcm) == 0 {
		return 0, nil
	}
	n := int(audioWrite(&pcm[0], int32(len(pcm))))
	if n < 0 {
		return 0, audioError(int32(n))
	}
	return n, nil
}

// AudioStats reports byte counters since StartAudio (or the last reset):
// bytes received from the stack, bytes ReadAudio delivered, bytes dropped
// when the RX ring was full, bytes queued by WriteAudio, and bytes sent to
// the stack by the outgoing callback.
func AudioStats() (rxReceived, rxDelivered, rxDropped, txQueued, txSent uint32) {
	audioStats(&rxReceived, &rxDelivered, &rxDropped, &txQueued, &txSent)
	return
}

// LastText returns the most recent number/operator string reported by the
// stack (CLIP, CCWA, CNUM, COPS, BINP, or CLCC). Read it after the matching
// event arrives; an empty string means none has been captured.
func LastText() string {
	var buf [hfpTextCap]byte
	n := int(lastText(&buf[0], int32(len(buf))))
	if n <= 0 || n >= len(buf) {
		return ""
	}
	return string(buf[:n])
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
