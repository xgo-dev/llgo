// Package wakenet runs the ESP-SR WakeNet wake-word engine from a
// bare-metal llgo build. On the hard-float esp32s31 target
// (`esp32s31-f-flash`, build tag esp32s31.f) the engine's PIE kernels run
// on HP core 1 through pkg/esp/core1's work slot; on the esp32s3 (Xtensa
// LX7, no PIE coprocessor) the engine runs directly on core 0.
//
// Init reads the model container ("model" or "srmodels" flash partition,
// srmodels.bin produced by esp-sr's pack_model.py) into a Go buffer (up to
// 1 MiB; on esp32s3 the buffer lands in PSRAM) and hands it to the
// closed-source engine through pkg/esp/internal/espsr. The board must have a
// partition table with that data partition; a direct-boot image without a
// partition table reports ErrNotFound.
//
// The pump shape is deliberately explicit: the caller feeds 16 kHz 16-bit
// mono chunks - one Detect call per chunk (512 samples = 32 ms, ~1.5 ms
// detect) - and checks the returned state. There is no internal task and
// no event queue to drain; the audio loop owns the pacing.
package wakenet

import (
	"github.com/xgo-dev/llgo/pkg/esp/esperr"
	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

// noLightSleep is the wake-word engine's pm.NoLightSleep lock: Init takes it
// before the bring-up (and drops it again when the bring-up fails) and Close
// releases it. Engine calls run on HP core 1 and the audio pump depends on
// the runtime clock, which is frozen while the chip is in light sleep.
var noLightSleep *pm.Lock

// Model names shipped in the board's srmodels partition (esp-sr
// wakenet_model dir, wn9 generation for the s31).
const (
	ModelNihaoXiaozhi = "wn9_nihaoxiaozhi_tts"
	ModelHiLexin      = "wn9_hilexin"
)

// Wakenet state values, mirroring wakenet_state_t.
const (
	StateNoDetect        = int32(0)
	StateDetected        = int32(1)
	StateChannelVerified = int32(-1)
)

var (
	// ErrNotReady reports a call before Init (or after Close).
	ErrNotReady = esperr.New("esp/wakenet: not initialized")

	// ErrBadValue reports a Config the package refuses before anything
	// crosses into C (model name too long).
	ErrBadValue = esperr.New("esp/wakenet: invalid argument")

	// ErrNotFound reports model resolution failure: no model partition, an
	// empty container, or the requested model absent.
	ErrNotFound = esperr.New("esp/wakenet: model not found")

	// ErrMapFailed reports the flash MMU window running out of free
	// entries for the model span.
	ErrMapFailed = esperr.New("esp/wakenet: model mapping failed")

	// ErrEngineFail reports the engine refusing to create.
	ErrEngineFail = esperr.New("esp/wakenet: engine create failed")

	// ErrCore1 reports the core-1 work slot wedging (an engine call did
	// not return within the slot's watchdog).
	ErrCore1 = esperr.New("esp/wakenet: core1 engine call wedged")
)

// Config selects the model and tuning.
type Config struct {
	// Model is the model name to load ("wn9_hilexin"); empty selects the
	// first wn* model in the partition.
	Model string

	// ThresholdMilli overrides the detection threshold in milli-units
	// (500 = 0.50, 550 = 0.55; range 400..9999).
	//
	// Zero - the default - keeps the thresholds from the model metadata
	// (wn10_nihaoxiaozhi carries 0.5831 and 0.5959; the first is the one
	// get_det_threshold reports and the engine compares against). A
	// non-zero value calls the engine's set_det_threshold for word 1
	// only, so for the single-word wake models it replaces the model
	// threshold outright; multi-word models keep the model value on the
	// other words. Lower it when the audio score sits just under the
	// model threshold (the TTS "你好小智" sample peaks at ~0.56: 550
	// wakes, the default does not); raise it to cut false wakes.
	ThresholdMilli int32
}

// wrapCode maps a glue status code onto the package sentinels. The codes
// are the glue's own: they are documented at each llgo_wn_* export.
func wrapCode(code int32) error {
	switch code {
	case 0:
		return nil
	case -1:
		return ErrNotReady
	case -2:
		return ErrCore1
	case -3, -4:
		return ErrMapFailed
	case -5:
		return ErrEngineFail
	case -6, -8, -9:
		return ErrNotFound
	case -7:
		return ErrBadValue
	}
	return esperr.Coded(code, "esp/wakenet: glue failure")
}
