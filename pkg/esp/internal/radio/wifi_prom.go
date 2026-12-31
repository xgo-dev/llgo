//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package radio

import "github.com/xgo-dev/llgo/pkg/esp/internal/radio/semantics/wificonfig"

// Shared promiscuous-capture contract. C3/S3 and S31 keep their own RF/register
// setup and callback implementation, but the ABI, channel validation, cycle
// hook and packet counter live here so the two WiFi targets present one API.
func PromiscuousBegin(channel int32) int32 {
	if rc := wificonfig.ValidatePromChannel(channel); rc != 0 {
		return rc
	}
	return targetPromiscuousBegin(channel)
}

func PromiscuousEnd() int32    { return targetPromiscuousEnd() }
func PromiscuousCycle() int32  { return targetPromiscuousCycle() }
func PromiscuousCount() uint32 { return targetPromiscuousCount() }

//export llgo_wifi_prom_begin
func llgo_wifi_prom_begin(channel int32) int32 { return PromiscuousBegin(channel) }

//export llgo_wifi_prom_end
func llgo_wifi_prom_end() int32 { return PromiscuousEnd() }

//export llgo_wifi_prom_toggle
func llgo_wifi_prom_toggle() int32 { return PromiscuousCycle() }

//export llgo_wifi_prom_count
func llgo_wifi_prom_count() uint32 { return PromiscuousCount() }
