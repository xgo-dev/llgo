//go:build !llgo

// Host build (go build / go vet / gopls): the codec exists only in firmware
// builds - an ESP-IDF link resolves the bindings against the project-side
// glue (opus_idf.go), a baremetal llgo build against the vendored sources
// (opus_baremetal.go) - so every binding here reports the family's
// unsupported sentinel. Nothing here talks to a codec; the Go layer turns
// the sentinel into ErrUnsupported exactly as it does for a firmware built
// without the codec component, and the closed-handle guards fire before
// any binding would run.
package opus

const errUnsupported = 0x7F00

// The bindings are package-level variables so host tests can substitute a
// scripted codec and exercise the state machine in opus.go. The default
// bodies are the honest stub: errUnsupported, never a fake codec.
var (
	encOpen = func(sampleRate, channels, application int32, out *int32) int32 {
		_, _, _, _ = sampleRate, channels, application, out
		return errUnsupported
	}
	encEncode = func(h int32, pcm *int16, frameSize int32, out *uint8, cap int32, outLen *int32) int32 {
		_, _, _, _, _, _ = h, pcm, frameSize, out, cap, outLen
		return errUnsupported
	}
	encSetBitrate    = func(h, bps int32) int32 { _, _ = h, bps; return errUnsupported }
	encSetComplexity = func(h, c int32) int32 { _, _ = h, c; return errUnsupported }
	encLookahead     = func(h int32) int32 { _ = h; return 0 }
	encClose         = func(h int32) int32 { _ = h; return errUnsupported }
	encSize          = func(channels int32) int32 { _ = channels; return 0 }

	decOpen = func(sampleRate, channels int32, out *int32) int32 {
		_, _, _ = sampleRate, channels, out
		return errUnsupported
	}
	decDecode = func(h int32, data *uint8, n int32, pcm *int16, frameCap int32, outSamples *int32) int32 {
		_, _, _, _, _, _ = h, data, n, pcm, frameCap, outSamples
		return errUnsupported
	}
	decClose = func(h int32) int32 { _ = h; return errUnsupported }
	decSize  = func(channels int32) int32 { _ = channels; return 0 }
)
