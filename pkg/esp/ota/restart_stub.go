//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3.flash))

package ota

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// Restart is only implemented on the targets that support OTA; elsewhere it
// returns ErrUnsupported.
func Restart() error {
	return esperr.Wrap("esp/ota: restart", ErrUnsupported)
}
