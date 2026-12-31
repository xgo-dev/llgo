//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package wifi

import _ "unsafe" // for go:linkname

// setRadioDebug forwards to internal/radio.SetRadioDebug. The radio package
// stays a blank import on purpose (see wifi_baremetal_esp32c3.go); this
// linkname declaration is the reference that keeps the setter linked in.
//
//go:linkname setRadioDebug github.com/xgo-dev/llgo/pkg/esp/internal/radio.SetRadioDebug
func setRadioDebug(on bool)
