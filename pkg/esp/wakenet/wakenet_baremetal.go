//go:build llgo && baremetal && ((esp32s31 && esp32s31.f) || esp32s3)

package wakenet

import (
	"unsafe"

	"github.com/xgo-dev/llgo/pkg/esp/internal/espsr"
	"github.com/xgo-dev/llgo/pkg/esp/internal/flash"
	"github.com/xgo-dev/llgo/pkg/esp/pm"
)

// #cgo llgo CFLAGS: -Os -I${SRCDIR}/../internal/espsr/_inc
import "C"

var _ = espsr.EnsureLinked

//go:linkname psramHeapStart C.llgo_psram_heap_start
func psramHeapStart() uintptr

//go:linkname psramHeapEnd C.llgo_psram_heap_end
func psramHeapEnd() uintptr

//go:linkname cModelInit C.llgo_wn_model_init
func cModelInit(root *byte, name *uint8, nameLen int32) int32

//go:linkname cModelName C.llgo_wn_model_name
func cModelName(out *uint8, cap int32) int32

//go:linkname cEngineOpen C.llgo_wn_engine_open
func cEngineOpen(thresholdMilli int32) int32

//go:linkname cModelDeinit C.llgo_wn_model_deinit
func cModelDeinit()

//go:linkname cChunkSamples C.llgo_wn_chunk_samples
func cChunkSamples() int32

//go:linkname cSampleRate C.llgo_wn_sample_rate
func cSampleRate() int32

//go:linkname cDetectPCM C.llgo_wn_detect_pcm
func cDetectPCM(pcm *int16)

//go:linkname cDetectState C.llgo_wn_detect_state
func cDetectState() int32

// The three engine calls run through the target's job dispatch: on the
// esp32s31 the engine's PIE kernels and AI state live on HP core 1 (core1.Run
// hands each job body over), on the esp32s3 they run directly on core 0.
//
//go:linkname cJobCreate C.llgo_wn_job_create
func cJobCreate()

//go:linkname cJobDetect C.llgo_wn_job_detect
func cJobDetect()

//go:linkname cJobDestroy C.llgo_wn_job_destroy
func cJobDestroy()

var (
	opened   bool
	chunkN   int32
	rateHz   int32
	model    string
	modelBuf []byte // the srmodels container the engine reads from
)

// Init reads the srmodels.bin container out of the "model" (or "srmodels")
// partition into RAM, loads it, and creates the wake-word engine on the
// target's engine core. On success ChunkSamples/SampleRate/ModelName
// describe the feed contract.
func Init(cfg Config) error {
	if opened {
		return ErrNotReady
	}
	if len(cfg.Model) > 31 {
		return ErrBadValue
	}
	// The lock is held before the bring-up: the flash read and the core-1
	// engine creation must not be interrupted by an idle light sleep.
	if err := pm.HoldNoLightSleep(&noLightSleep, "wakenet"); err != nil {
		return err
	}
	if err := bringUp(cfg); err != nil {
		// Release what the failed bring-up loaded so a retry starts clean.
		cModelDeinit()
		modelBuf = nil
		pm.ReleaseNoLightSleep(&noLightSleep)
		return err
	}
	opened = true
	return nil
}

func bringUp(cfg Config) error {
	// the model partition: label "model", any data subtype (esp-sr's
	// boards use 0x82; the lookup is label-driven)
	part, ok, err := flash.FindPartition(flash.Default(), flash.PartTypeData, 0xff, "model")
	if err != nil {
		return err
	}
	if !ok {
		// ESP-SR boards also label the container partition "srmodels".
		part, ok, err = flash.FindPartition(flash.Default(), flash.PartTypeData, 0xff, "srmodels")
		if err != nil {
			return err
		}
	}
	if !ok {
		return ErrNotFound
	}

	// the container span: 1 MiB covers two wn9 models (~580 KiB) with
	// headroom; the runtime parks blocks this large in the PSRAM segment,
	// so the engine reads its coefficients over the data cache
	span := uint32(1 << 20)
	if part.Size < span {
		span = part.Size
	}
	// The model container is ~580 KiB, larger than the internal SRAM heap on
	// both targets.  Keep it in the PSRAM window brought up by the board C
	// glue (0/0 when PSRAM is absent or failed); fall back to the Go heap for
	// builds without PSRAM.
	var buf []byte
	if start := psramHeapStart(); start != 0 {
		if end := psramHeapEnd(); end > start && end-start >= uintptr(span) {
			buf = unsafe.Slice((*byte)(unsafe.Pointer(start)), span)
		}
	}
	if buf == nil {
		buf = make([]byte, span)
	}
	if err := flash.Default().Read(part.Offset, buf); err != nil {
		return err
	}

	var nameBuf [32]byte
	n := copy(nameBuf[:], cfg.Model)
	if code := cModelInit((*byte)(unsafe.Pointer(&buf[0])), &nameBuf[0], int32(n)); code != 0 {
		return wrapCode(code)
	}
	// keep the container reachable for the engine's lifetime
	modelBuf = buf

	// Bring core 1 up after PSRAM is mapped: the wake-word engine's PSRAM
	// pools are accessed by the core-1 job, and the boot sequence mirrors
	// the IDF PMA setup that assumes external memory is already configured.
	if !ensureCore() {
		return ErrCore1
	}
	if !runCreate() {
		return ErrCore1
	}
	if code := cEngineOpen(cfg.ThresholdMilli); code != 0 {
		return wrapCode(code)
	}

	chunkN = cChunkSamples()
	rateHz = cSampleRate()
	var out [48]byte
	ln := cModelName(&out[0], int32(len(out)))
	if ln > 0 && ln < int32(len(out)) {
		model = string(out[:ln])
	}
	return nil
}

// ModelName is the model the engine loaded.
func ModelName() string { return model }

// ChunkSamples is the engine's feed size (512 for wn9 = 32 ms @ 16 kHz).
func ChunkSamples() int32 { return chunkN }

// SampleRate is the engine's input rate in Hz (16000).
func SampleRate() int32 { return rateHz }

// Detect feeds one chunk and reports the engine state (StateNoDetect,
// StateDetected, StateChannelVerified). pcm must carry ChunkSamples
// samples; the only negative failure is the core-1 wedge (ErrCore1).
func Detect(pcm []int16) (int32, error) {
	if !opened {
		return 0, ErrNotReady
	}
	if len(pcm) < int(chunkN) {
		return 0, ErrBadValue
	}
	cDetectPCM((*int16)(unsafe.Pointer(&pcm[0])))
	if !runDetect() {
		return 0, ErrCore1
	}
	code := cDetectState()
	if code < StateChannelVerified {
		return 0, wrapCode(code)
	}
	return code, nil
}

// Close destroys the engine (on core 1). The model mapping stays: the
// flash content is unchanged and a rebuilt mapping is identical, so
// teardown does not fiddle with MMU entries or the cache.
func Close() error {
	if !opened {
		return ErrNotReady
	}
	if !runDestroy() {
		return ErrCore1
	}
	opened = false
	chunkN, rateHz, model, modelBuf = 0, 0, "", nil
	pm.ReleaseNoLightSleep(&noLightSleep)
	return nil
}
