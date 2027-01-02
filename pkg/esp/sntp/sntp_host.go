//go:build !(llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3))

package sntp

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// errUnsupported reports that this host build has no lwIP UDP layer
// (matching pkg/esp/net's host stub tag).
var errUnsupported = esperr.New("sntp: unsupported on this platform")

// exchange is the platform request/reply hook. Host builds have no socket
// layer; host tests replace this function with a scripted peer.
var exchange = func(server string, timeoutMs int32, req []byte) ([]byte, error) {
	_, _, _ = server, timeoutMs, req
	return nil, errUnsupported
}
