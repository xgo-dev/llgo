//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package wdt

// hwEnable is a package-level variable so host tests can substitute a
// scripted backend and exercise Enable's success path, the same pattern the
// pcnt and ledc stubs use.
var hwEnable = func(timeoutMs uint32) int32 {
	_ = timeoutMs
	return errUnsupported
}

func hwFeed()         {}
func hwDisable()      {}
func hwEnabled() bool { return false }
