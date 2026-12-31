//go:build llgo && baremetal && esp32s31

// Bare-metal ESP32-S31 build: binds the llgo_hfpclient_* C ABI against the
// HFP client glue and the shared Bluedroid stack.
package hfpclient

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"
	_ "unsafe"
)

const LLGoFiles = "-Os -DESP_PLATFORM=1 " +
	"-I${LLGO_PKG_DIR}/../../internal/bluedroid/_inc " +
	"-I${LLGO_PKG_DIR}/../../internal/bluedroid/_inc/freertos " +
	"-I${LLGO_PKG_DIR}/../../internal/blobs/esp32s31/_include " +
	"-include string.h -include stdlib.h -include esp_misc_shims.h -include esp_compiler.h " +
	"-Wno-macro-redefined -Wno-unused-function -Wno-unused-variable -Wno-deprecated-declarations: " +
	"_wrap/hfp_client_glue.c"

//go:linkname abi C.llgo_hfpclient_abi
func abi() int32

//go:linkname enable C.llgo_hfpclient_enable
func enable() int32

//go:linkname disable C.llgo_hfpclient_disable
func disable() int32

//go:linkname connected C.llgo_hfpclient_connected
func connected() int32

//go:linkname connect C.llgo_hfpclient_connect
func connect(addr *uint8) int32

//go:linkname disconnect C.llgo_hfpclient_disconnect
func disconnect(addr *uint8) int32

//go:linkname connectAudio C.llgo_hfpclient_connect_audio
func connectAudio(addr *uint8) int32

//go:linkname disconnectAudio C.llgo_hfpclient_disconnect_audio
func disconnectAudio(addr *uint8) int32

//go:linkname answer C.llgo_hfpclient_answer
func answer() int32

//go:linkname reject C.llgo_hfpclient_reject
func reject() int32

//go:linkname dial C.llgo_hfpclient_dial
func dial(number *uint8) int32

//go:linkname dialMemory C.llgo_hfpclient_dial_memory
func dialMemory(location int32) int32

//go:linkname sendCHLD C.llgo_hfpclient_send_chld
func sendCHLD(cmd, idx int32) int32

//go:linkname sendBTRH C.llgo_hfpclient_send_btrh
func sendBTRH(cmd int32) int32

//go:linkname setVolume C.llgo_hfpclient_set_volume
func setVolume(target, volume int32) int32

//go:linkname startVR C.llgo_hfpclient_start_vr
func startVR() int32

//go:linkname stopVR C.llgo_hfpclient_stop_vr
func stopVR() int32

//go:linkname queryCalls C.llgo_hfpclient_query_calls
func queryCalls() int32

//go:linkname queryOperator C.llgo_hfpclient_query_operator
func queryOperator() int32

//go:linkname retrieveSubscriber C.llgo_hfpclient_retrieve_subscriber
func retrieveSubscriber() int32

//go:linkname sendDTMF C.llgo_hfpclient_send_dtmf
func sendDTMF(code int32) int32

//go:linkname sendNREC C.llgo_hfpclient_send_nrec
func sendNREC() int32

//go:linkname requestLastVoiceTag C.llgo_hfpclient_request_last_voice_tag
func requestLastVoiceTag() int32

//go:linkname audioStart C.llgo_hfpclient_audio_start
func audioStart() int32

//go:linkname audioStop C.llgo_hfpclient_audio_stop
func audioStop() int32

//go:linkname audioConnected C.llgo_hfpclient_audio_connected
func audioConnected() int32

//go:linkname audioRead C.llgo_hfpclient_audio_read
func audioRead(buf *uint8, len int32) int32

//go:linkname audioWrite C.llgo_hfpclient_audio_write
func audioWrite(buf *uint8, len int32) int32

//go:linkname audioStats C.llgo_hfpclient_audio_stats
func audioStats(rxReceived, rxDelivered, rxDropped, txQueued, txSent *uint32) int32

//go:linkname lastText C.llgo_hfpclient_last_text
func lastText(buf *uint8, cap int32) int32

//go:linkname nowMs C.llgo_bt_now_ms
func nowMs() int32

//go:linkname cVTaskDelay C.vTaskDelay
func cVTaskDelay(ticks uint32)

func vTaskDelay(ticks uint32) {
	bluedroid.Idle()
	cVTaskDelay(ticks * 10)
}

//go:linkname gosched github.com/xgo-dev/llgo/runtime/internal/runtime.Gosched
func gosched()
