//go:build wasm

package runtime

// Sample records survive the allocating goroutine, so their synthetic PCs
// refer to process-wide frame metadata instead of the goroutine's caller cache.
var memProfileFrames callerLocationStore
var memProfileFramesLock memProfileLock

func CaptureMemProfileFrames(pcs []uintptr) int {
	if !wasmCallerHasG() {
		return 0
	}
	store := callerLocationStoreCurrent
	if store == nil || len(store.stack) == 0 {
		return 0
	}
	memProfileFramesLock.lock()
	n := len(store.stack)
	if len(pcs) < n {
		n = len(pcs)
	}
	for i := 0; i < n; i++ {
		frame := store.stack[len(store.stack)-1-i]
		index := memProfileFrames.internSyntheticFrame(frame)
		pcs[i] = memProfileFrames.synthetic[index].PC | callersPCValue
	}
	memProfileFramesLock.unlock()
	return n
}

func memProfileFrameForPC(pc uintptr) (CallerFrame, bool) {
	if MemProfileStackCapture == nil {
		return CallerFrame{}, false
	}
	memProfileFramesLock.lock()
	index, ok := memProfileFrames.syntheticFrameIndex(pc)
	if !ok {
		memProfileFramesLock.unlock()
		return CallerFrame{}, false
	}
	frame := memProfileFrames.synthetic[index]
	memProfileFramesLock.unlock()
	frame = resolveCallerFrame(frame)
	frame.PC = pc
	return frame, true
}
