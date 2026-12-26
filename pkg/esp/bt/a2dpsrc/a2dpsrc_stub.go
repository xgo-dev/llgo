//go:build !(llgo && baremetal && esp32s31)

// Host build (go build / go vet / gopls): the A2DP source glue only exists
// in the baremetal link environment, so every binding reports the package's
// unsupported sentinel. Nothing here talks to hardware; vTaskDelay sleeps
// so a host-side caller of the API (a test, a smoke program) idles instead
// of spinning.
package a2dpsrc

import "time"

func abi() int32 { return glueABIVersion } // no contract on a host: let the control stubs speak

func enable() int32  { return codeUnsupport }
func disable() int32 { return codeUnsupport }

func connect(addr *uint8) int32 {
	_ = addr
	return codeUnsupport
}
func disconnect(conn uint32) int32 {
	_ = conn
	return codeUnsupport
}
func mediaCtrl(conn uint32, ctrl int32) int32 {
	_, _ = conn, ctrl
	return codeUnsupport
}
func setPrefMCC(conn uint32, rateHz, channels int32) int32 {
	_, _, _ = conn, rateHz, channels
	return codeUnsupport
}
func write(pcm *uint8, n int32) int32 {
	_, _ = pcm, n
	return 0
}
func stats(requested, delivered, silence, pushDrop *uint32) int32 {
	*requested, *delivered, *silence, *pushDrop = 0, 0, 0, 0
	return 0
}
func volumeSet(volume int32) int32 {
	_ = volume
	return codeUnsupport
}

func nowMs() int32 { return int32(time.Now().UnixMilli()) }

func vTaskDelay(ticks uint32) {
	time.Sleep(time.Duration(ticks) * 10 * time.Millisecond) // 100 Hz tick
}

func gosched() { /* host goroutines schedule themselves */ }

func arenaStats(used, total *uint32) {
	*used = 0
	*total = 0
}
