// Values shared by the chip register tables and the baremetal backend:
// the esp_err codes the backend returns (the values the IDF glue reports
// for the same misuse) and the bring-up knob for the mclk divider.
package i2s

// ForceIntMclkDiv forces an integer mclk divider (bring-up experiment).
var ForceIntMclkDiv bool

const (
	erInvalidArg   = 0x102 // ESP_ERR_INVALID_ARG
	erInvalidState = 0x103 // ESP_ERR_INVALID_STATE
	erNotFound     = 0x105 // ESP_ERR_NOT_FOUND: no free port/DMA channel
	erTimeout      = 0x107 // ESP_ERR_TIMEOUT: transfer budget exhausted
)
