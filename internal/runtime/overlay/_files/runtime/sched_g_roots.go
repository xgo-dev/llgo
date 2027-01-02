//go:build llgo && !(embedded && sched_none)

package runtime

import "unsafe"

// Centralized per-goroutine GC root scanning and demand stack-object collection
// across all execution models (stackless g.coro/g.inlineLeaf, direct-thread,
// and future stackful stacks).
//
// All GC root scanners (gc_mark.go, gc_stw.go, gc_stackobj.go, cgo_ext_thread.go,
// os_js.go, and sched_g_roots.go) route goroutine root traversal through this
// single boundary so adding a new execution model touches one file while
// preserving read-only -tags=llgo_gc_checkmark verification automatically via
// the low-level gcShade / gcShadeRangeWords / gcScanShadowStack /
// gcScanCoroFrameChain intercept hooks.

// rtScanGInlineLeafRoots scans an active stackless inline leaf frame and its
// inline channel element buffer on gp.
//
//go:nosplit
//go:nowritebarrierrec
func rtScanGInlineLeafRoots(gp *g) {
	if gp.hasFlag(gFlagInlineLeaf) {
		if gp.inlineLeaf.frame.sg != nil {
			gcShade(unsafe.Pointer(gp.inlineLeaf.frame.sg))
		}
		if gp.hasFlag(gFlagInlineSudog) {
			gcShadeRangeWords(unsafe.Pointer(&gp.inlineLeaf.buf[0]), unsafe.Sizeof(gp.inlineLeaf.buf))
		}
	}
}

// rtScanGCoroRoots scans stackless-specific coroutine state owned by gp: the
// suspended frame chain in gp.coro and any active inline leaf frame in
// gp.inlineLeaf.
//
//go:nosplit
//go:nowritebarrierrec
func rtScanGCoroRoots(gp *g) {
	if root := (&gp.coro).rootFrame; root != nil {
		gcScanCoroFrameChain(root)
	}
	rtScanGInlineLeafRoots(gp)
}

// rtScanGAuxRoots shades execution-model-independent auxiliary pointers and
// inline waiter structs on gp (fn/cachedSelect, profLabels, timer, coroOwner,
// inlineWait).
//
//go:nosplit
//go:nowritebarrierrec
func rtScanGAuxRoots(gp *g) {
	if gp.fn != nil {
		gcShade(gp.fn)
	}
	if gp.profLabels != nil {
		gcShade(gp.profLabels)
	}
	if gp.timer != nil {
		gcShade(unsafe.Pointer(gp.timer))
	}
	if gp.isCoro && gp.role == gRoleNormal {
		if c := (*rtGAlloc)(unsafe.Pointer(gp)).coroOwner; c != nil {
			gcShade(unsafe.Pointer(c))
		}
	}
	if gp.hasFlag(gFlagInlineSudog) {
		sg := &gp.inlineWait
		gcShade(sg.elem)
		gcShade(unsafe.Pointer(sg.ch))
		gcShade(unsafe.Pointer(sg.next))
		gcShade(unsafe.Pointer(sg.prev))
	} else if gp.hasFlag(gFlagInlineSema) {
		w := (*semaWaiter)(unsafe.Pointer(&gp.inlineWait))
		if w.addr != nil {
			gcShade(unsafe.Pointer(w.addr))
		}
		if w.next != nil {
			gcShade(unsafe.Pointer(w.next))
		}
	} else if gp.hasFlag(gFlagInlineNotify) {
		gcScanInlineNotify(gp)
	} else if gp.hasFlag(gFlagHasArg) && gp.inlineWait.elem != nil {
		gcShade(gp.inlineWait.elem)
	}
}

// rtScanGRoots is the single centralized GC root-scanning boundary for a
// goroutine gp. It shades gp itself (when heap-allocated), scans its
// execution-model stack and frame roots (shadow stack, g.coro/g.inlineLeaf,
// per-G dstack, and future stackful stacks), and shades its auxiliary roots.
//
//go:nosplit
//go:nowritebarrierrec
func rtScanGRoots(gp *g) {
	if gp == nil {
		return
	}
	if gp.role == gRoleNormal {
		gcShade(unsafe.Pointer(gp))
	}
	if gp.status == gDead || gp.status == gIdle {
		return
	}
	if gp.gcFrame != nil {
		gcScanShadowStack(gp.gcFrame)
	}
	rtScanGCoroRoots(gp)
	if ch := rtGDStackGet(gp); ch != nil && ch.top != nil {
		gcScanDStackFrames(ch.top)
	}
	rtScanGAuxRoots(gp)
}

// rtScanActiveGExecRoots scans execution-model stack and frame roots for a
// goroutine bound to an active M or saved callback frame whose live TLS shadow
// stack activeShadow has already been walked by the caller.
//
//go:nosplit
//go:nowritebarrierrec
func rtScanActiveGExecRoots(curG unsafe.Pointer, activeShadow *shadowFrame) {
	if curG == nil {
		return
	}
	gp := (*g)(curG)
	if gp.gcFrame != nil && gp.gcFrame != activeShadow {
		gcScanShadowStack(gp.gcFrame)
	}
	if root := (&gp.coro).rootFrame; root != nil {
		gcScanCoroFrameChain(root)
	}
}

// rtScanActiveGAuxRoots finishes scanning an active non-sched goroutine (such
// as an external thread's extG) whose shadow stack and coro chain were already
// walked by gcScanOneM via rtScanActiveGExecRoots.
//
//go:nosplit
//go:nowritebarrierrec
func rtScanActiveGAuxRoots(gp *g) {
	if gp == nil {
		return
	}
	rtScanGInlineLeafRoots(gp)
	if ch := rtGDStackGet(gp); ch != nil && ch.top != nil {
		gcScanDStackFrames(ch.top)
	}
	rtScanGAuxRoots(gp)
}

// rtCollectActiveGStackObjs registers demand-tagged stack objects on curG's
// saved shadow stack when distinct from activeShadow.
//
//go:nosplit
//go:nowritebarrierrec
func rtCollectActiveGStackObjs(curG unsafe.Pointer, activeShadow *shadowFrame) {
	if curG == nil {
		return
	}
	gp := (*g)(curG)
	if gp.gcFrame != nil && gp.gcFrame != activeShadow {
		gcCollectShadowStackObjs(gp.gcFrame)
	}
}

// gcCollectSchedStackObjs trims dead Gs and registers stack objects before STW mark.
//
//go:nosplit
func gcCollectSchedStackObjs() {
	rtTrimGPoolSTW()
	if rtSched.mainInited && rtSched.mainG.status != gDead && rtSched.mainG.status != gIdle && rtSched.mainG.gcFrame != nil {
		gcCollectShadowStackObjs(rtSched.mainG.gcFrame)
	}
	for i := uint32(0); i < rtAllGLen; i++ {
		gp := rtAllGAt(i)
		if gp != nil && gp.status != gDead && gp.status != gIdle && gp.gcFrame != nil {
			gcCollectShadowStackObjs(gp.gcFrame)
		}
	}
	for mp := (*mState)(rtAtomicLoadPtr(&rtAllM)); mp != nil; mp = mp.allNext {
		var activeGC *shadowFrame
		var activeCurG unsafe.Pointer
		if t := mp.tls; t != nil {
			activeGC = t.gcFrame
			activeCurG = t.curG
		}
		var extGPtr unsafe.Pointer
		if mp.extNode != nil {
			node := (*gcExtThreadNode)(mp.extNode)
			extGPtr = unsafe.Pointer(&node.extG)
			if node.extG.status != gIdle && activeCurG != extGPtr && node.extG.gcFrame != nil {
				gcCollectShadowStackObjs(node.extG.gcFrame)
			}
		}
		if mp.cbStack == nil {
			continue
		}
		st := (*rtCBStack)(mp.cbStack)
		if st.depth == 0 {
			continue
		}
		walkedShadow := activeGC != nil
		lastCurG := activeCurG
		for i := st.depth; i > 0; i-- {
			f := cbStackAt(st, i-1)
			if !walkedShadow && f.shadowTop != nil {
				gcCollectShadowStackObjs(f.shadowTop)
				walkedShadow = true
			}
			if f.curG != nil && f.curG != activeCurG && f.curG != lastCurG && f.curG != extGPtr {
				rtCollectActiveGStackObjs(f.curG, activeGC)
				lastCurG = f.curG
			}
		}
	}
}

// gcScanSchedRoots scans all scheduler-owned goroutines via rtScanGRoots.
//
//go:nosplit
func gcScanSchedRoots() {
	if rtSched.mainInited {
		rtScanGRoots(&rtSched.mainG)
	}
	for i := uint32(0); i < rtAllGLen; i++ {
		rtScanGRoots(rtAllGAt(i))
	}
	gcScanSelectRoots()
}
