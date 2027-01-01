//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// vendorCallbackState is the caller-owned storage passed by vendortask.Yield
// and vendortask.Sleep. It holds both the outer callback frame (restored on
// resume so cgocallbackExit sees the original saved state) and the live Go
// state of the callback that is being suspended on the vendor stack.
type vendorCallbackState struct {
	outer cbSavedFrame

	gcFrame      *shadowFrame
	shadowBottom *shadowFrame
	hasOuter     bool
	hasVendor    bool
	suspFrame    unsafe.Pointer
	curG         unsafe.Pointer
	closureCtx   unsafe.Pointer
	activePanic  unsafe.Pointer
	ehSlot       unsafe.Pointer
	ehWrapFence  uint64
	unwindRoot   unsafe.Pointer
	activeLoop   bool
}

// rtVendorCallbackSuspend / rtVendorCallbackResume let a stackful vendor
// task yield to its Go proxy goroutine from inside a C->Go callback. The
// raw context switch bypasses cgocallbackExit, so without restoring the
// callback-saved Go state the proxy goroutine runs with activeLoop=false and
// cannot suspend on time.Sleep (it falls into the non-suspendable wait and
// starves the scheduler loop). The saved frame is copied into caller-owned
// storage on the vendor stack and re-pushed when the vendor stack resumes.
//
// The callback's shadow frames live on the vendor stack. Their prev chain
// leads down to the proxy goroutine's machine-stack shadow frame, which is
// unwound when the proxy suspends. Suspend detaches the chain at the vendor
// stack boundary; resume links it back onto the proxy's current shadow chain
// so the collector sees both the callback and the proxy frames.
//
//go:nosplit
func rtVendorCallbackSuspend(buf unsafe.Pointer, stackLo, stackHi uintptr) int32 {
	mp := gTLS.m
	if mp == nil || buf == nil {
		return 0
	}
	st := (*vendorCallbackState)(buf)
	st.gcFrame = gTLS.gcFrame
	st.shadowBottom = nil
	st.hasOuter = false
	st.hasVendor = false
	st.suspFrame = gTLS.suspFrame
	st.curG = gTLS.curG
	st.closureCtx = gTLS.closureCtx
	st.activePanic = mp.activePanic
	st.ehSlot = mp.ehSlot
	st.ehWrapFence = ehWrapSaveFence(mp)
	st.unwindRoot = mp.cbUnwindRoot
	st.activeLoop = mp.activeLoop

	if frame, ok := cbStackPop(mp); ok {
		st.outer = *frame
		st.hasOuter = true
		gTLS.suspFrame = frame.suspFrame
		gTLS.curG = frame.curG
		gTLS.closureCtx = frame.closureCtx
		mp.cbUnwindRoot = frame.unwindRoot
		ehWrapRestoreFence(mp, frame.ehWrapFence)
		ehRestore(frame.activePanic, frame.ehSlot)
		mp.activePanic = frame.activePanic
		mp.activeLoop = frame.activeLoop
	} else if stackLo == 0 || stackHi <= stackLo {
		return 0
	}

	// The callback's shadow frames live on the vendor stack, while their
	// prev chain leads down to the proxy goroutine's machine-stack shadow
	// frame. That proxy frame is unwound when the proxy suspends, so detach
	// the callback chain at the vendor stack boundary and re-link it to the
	// resumed proxy chain.
	if st.gcFrame != nil {
		b := st.gcFrame
		var bottom *shadowFrame
		for b != nil && uintptr(unsafe.Pointer(b)) >= stackLo && uintptr(unsafe.Pointer(b)) < stackHi {
			bottom = b
			b = b.prev
		}
		if bottom != nil && b != nil {
			st.shadowBottom = bottom
			st.hasVendor = true
			bottom.prev = nil
		}
	}
	return 1
}

//go:nosplit
func rtVendorCallbackResume(buf unsafe.Pointer) {
	mp := gTLS.m
	if mp == nil || buf == nil {
		return
	}
	st := (*vendorCallbackState)(buf)
	if st.hasOuter {
		outer := st.outer
		stk := (*rtCBStack)(mp.cbStack)
		if stk == nil {
			stk = cbStackEnsureForM(mp)
		}
		if slot := cbStackPushSlot(stk); slot != nil {
			*slot = outer
		}
	}
	if st.shadowBottom != nil {
		st.shadowBottom.prev = gTLS.gcFrame
		gTLS.gcFrame = st.gcFrame
	} else if st.hasVendor {
		gTLS.gcFrame = st.gcFrame
	}
	gTLS.suspFrame = st.suspFrame
	gTLS.curG = st.curG
	gTLS.closureCtx = st.closureCtx
	mp.cbUnwindRoot = st.unwindRoot
	ehWrapRestoreFence(mp, st.ehWrapFence)
	ehRestore(st.activePanic, st.ehSlot)
	mp.activePanic = st.activePanic
	mp.activeLoop = st.activeLoop
}
