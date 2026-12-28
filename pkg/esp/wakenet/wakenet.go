// Package wakenet runs the ESP-SR WakeNet wake-word engine on the S31's
// PIE coprocessor (core 1) from a bare-metal llgo build.
//
// The model partition ("model", srmodels.bin produced by esp-sr's
// pack_model.py) is mapped into the flash MMU window in place - no copy -
// and the closed-source engine resolves its coefficients through esp-sr's
// own container parser (compiled into pkg/esp/internal/espsr). Engine
// calls (create/detect/destroy) execute on core 1 through pkg/esp/core1's
// work slot; the Go side posts the job and waits for the acknowledgement.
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

	// ThresholdMilli overrides the model's detection threshold in
	// milli-units (500 = 0.5; range 400..9999). Zero keeps the model's
	// own value.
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
