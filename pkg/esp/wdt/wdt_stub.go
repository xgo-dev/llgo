//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package wdt

func hwEnable(timeoutMs uint32) int32 {
	_ = timeoutMs
	return errUnsupported
}

func hwFeed()         {}
func hwDisable()      {}
func hwEnabled() bool { return false }
