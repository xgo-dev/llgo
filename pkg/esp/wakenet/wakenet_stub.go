//go:build !(llgo && baremetal && ((esp32s31 && esp32s31.f) || esp32s3))

package wakenet

import "github.com/xgo-dev/llgo/pkg/esp/esperr"

// Host / unsupported-target stubs: no engine exists, every entry point
// reports it. The probes never see these (they build for esp32s31 only);
// they keep go vet and host test builds honest.
var errUnsupported = esperr.New("esp/wakenet: unsupported on this target")

func Init(cfg Config) error             { return errUnsupported }
func ModelName() string                 { return "" }
func ChunkSamples() int32               { return 0 }
func SampleRate() int32                 { return 0 }
func Detect(pcm []int16) (int32, error) { return 0, errUnsupported }
func Close() error                      { return errUnsupported }
