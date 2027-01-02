//go:build llgo && baremetal && (esp32c3 || esp32s31 || esp32s3)

package opus

// The bare-metal llgo build: bodyless externs resolved at the final link by
// the prebuilt fixed-point codec (pkg/esp/internal/opus) plus this package's
// sibling opus_glue.c handle table. Every binding exchanges only integers,
// handles and pointers.

// #cgo llgo CFLAGS: -DLLGO_OPUS=1 -Os -I${SRCDIR}/../internal/opus/_inc
import "C"

import (
	"github.com/xgo-dev/llgo/pkg/esp/internal/opus"
	_ "unsafe"
)

var _ = opus.EnsureLinked

//go:linkname encOpen C.llgo_opus_enc_open
func encOpen(sampleRate, channels, application int32, out *int32) int32

//go:linkname encEncode C.llgo_opus_enc_encode
func encEncode(h int32, pcm *int16, frameSize int32, out *uint8, cap int32, outLen *int32) int32

//go:linkname encSetBitrate C.llgo_opus_enc_set_bitrate
func encSetBitrate(h, bps int32) int32

//go:linkname encSetComplexity C.llgo_opus_enc_set_complexity
func encSetComplexity(h, c int32) int32

//go:linkname encLookahead C.llgo_opus_enc_lookahead
func encLookahead(h int32) int32

//go:linkname encClose C.llgo_opus_enc_close
func encClose(h int32) int32

//go:linkname encSize C.llgo_opus_enc_size
func encSize(channels int32) int32

//go:linkname decOpen C.llgo_opus_dec_open
func decOpen(sampleRate, channels int32, out *int32) int32

//go:linkname decDecode C.llgo_opus_dec_decode
func decDecode(h int32, data *uint8, n int32, pcm *int16, frameCap int32, outSamples *int32) int32

//go:linkname decClose C.llgo_opus_dec_close
func decClose(h int32) int32

//go:linkname decSize C.llgo_opus_dec_size
func decSize(channels int32) int32
