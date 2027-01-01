//go:build llgo && !freestanding && (darwin || linux) && (arm64 || amd64) && !(embedded && sched_none)

package runtime

import "unsafe"

// Lock-free frame-pointer chain fast path for runtime.Callers on Unix
// arm64/amd64 when no active panic unwind or C->Go callback is in progress and
// linked .llgo_pcln metadata is available. Falls back cleanly to
// _Unwind_Backtrace whenever stack bounds are unavailable, an unindexed non-Go
// frame is encountered before a Go goroutine boundary, or a frame link fails
// validation.

const (
	rtCallersFPMaxDelta      = uintptr(16 << 20) // 16 MiB max single-frame stride
	rtCallersCacheSize       = 1024              // power of two
	rtCallersCacheMask       = rtCallersCacheSize - 1
	rtCallersPCMask          = uint64(0x0000FFFFFFFFFFFF)
	rtCallersKindShift       = 48
	rtCallersKindMask        = uint64(3)
	rtCallersKindEmit        = uint64(1)
	rtCallersKindSkip        = uint64(2)
	rtCallersKindCoroStop    = uint64(3)
	rtCallersFlagMain        = uint64(1) << 50
	rtCallersFlagWorker      = uint64(1) << 51
	rtCallersFlagClamp       = uint64(1) << 52
	rtCallersFlagSchedResume = uint64(1) << 53
)

// Lock-free direct-mapped 1-word cache mapping a canonical 48-bit return PC to
// its immutable single-frame classification (emit / skip / coro boundary +
// main / worker boundary flags). Packing key and metadata into a single atomic
// uint64 eliminates torn reads, locks, and repeated PCLN inline-tree decoding
// on hot shallow Callers / Caller / testing.T.Helper paths.
var rtCallersFastCache [rtCallersCacheSize]uint64

//go:noinline
func rtCallersFastFP(skip int, pc []uintptr) (int, bool) {
	mp := gTLS.m
	if mp == nil || mp.id < 0 {
		return 0, false
	}
	if mp.cbStack != nil && (*rtCBStack)(mp.cbStack).depth > 0 {
		return 0, false
	}
	tbl := (*rtPCLNTable)(rtAtomicLoadPtr(&rtPCLNTablePtr))
	if tbl == nil {
		tbl = rtEnsurePCLNTable()
	}
	if tbl == nil || tbl.count == 0 {
		return 0, false
	}
	rtEnsureStepGResumePC()
	const ptrSz = unsafe.Sizeof(uintptr(0))
	fp := uintptr(ehLLVMFrameAddress(0))
	if fp < 4096 || (fp&(ptrSz-1)) != 0 {
		return 0, false
	}
	stackLo, stackHi := mp.stackLo, mp.stackHi
	if stackHi == 0 || fp < stackLo || fp+2*ptrSz > stackHi {
		lo, hi := osThreadStackBounds(fp)
		if hi <= lo || fp < lo || fp+2*ptrSz > hi {
			return 0, false
		}
		stackLo, stackHi = lo, hi
		if mp.stackHi == 0 || hi == mp.stackHi {
			mp.stackLo = lo
			mp.stackHi = hi
		}
	}

	workerEntry := uintptr(rtWorkerEntryPC)
	remSkip := skip
	written := 0
	seenWorkerEntry := false
	skipOutlineParent := ""
	var logical [rtMaxInlineDepth]rtLogicalFrame

	// Single-entry stack-local cache collapses repeated identical return PCs
	// in deep recursive stacks to one register comparison per frame.
	var lastRetPC uintptr
	var lastEmitPC uintptr
	var lastKind uint8 // 0=empty, 1=single-emit, 2=skip, 3=expanded-virt
	var lastMain bool
	var lastWorker bool
	var lastNVPC int
	var lastVPCs [rtMaxInlineDepth]uintptr

	for steps := 0; steps < rtMaxUnwindFrames*2; steps++ {
		if fp == 0 || (fp&(ptrSz-1)) != 0 || fp < stackLo || fp+2*ptrSz > stackHi {
			break
		}
		nextFP := *(*uintptr)(unsafe.Pointer(fp))
		retPC := *(*uintptr)(unsafe.Pointer(fp + ptrSz))
		if GOOS == "darwin" && GOARCH == "arm64" {
			// Clear pointer authentication bits on arm64e system frames if present.
			retPC &= 0x0000FFFFFFFFFFFF
		}
		if retPC == 0 {
			break
		}

		if skipOutlineParent == "" && retPC == lastRetPC && lastKind != 0 {
			if lastWorker {
				seenWorkerEntry = true
			}
			switch lastKind {
			case 1:
				if remSkip > 0 {
					remSkip--
				} else {
					pc[written] = lastEmitPC
					written++
					if written >= len(pc) {
						return written, true
					}
				}
			case 3:
				for k := 0; k < lastNVPC; k++ {
					if remSkip > 0 {
						remSkip--
					} else {
						pc[written] = lastVPCs[k]
						written++
						if written >= len(pc) {
							return written, true
						}
					}
				}
			}
			if lastMain {
				if remSkip > 0 {
					remSkip--
				} else if written < len(pc) {
					pc[written] = rtGoexitVirtPC() + 1
					written++
				}
				return written, true
			}
		} else {
			rpc64 := uint64(retPC)
			canCache := skipOutlineParent == "" && rpc64 <= rtCallersPCMask
			var cacheSlot uintptr
			cacheHit := false
			if canCache {
				cacheSlot = uintptr(((rpc64 * 0x9e3779b97f4a7c15) >> 54) & rtCallersCacheMask)
				ent := rtAtomicLoadRelaxed64(&rtCallersFastCache[cacheSlot])
				if (ent & rtCallersPCMask) == rpc64 {
					cacheHit = true
					k := (ent >> rtCallersKindShift) & rtCallersKindMask
					if k == rtCallersKindCoroStop {
						if (ent & rtCallersFlagSchedResume) != 0 {
							rtAppendResumedGoroutineTail(pc, &remSkip, &written)
						}
						return written, true
					}
					isMain := (ent & rtCallersFlagMain) != 0
					isWorker := (ent & rtCallersFlagWorker) != 0
					if isWorker {
						seenWorkerEntry = true
					}
					lastRetPC = retPC
					lastMain = isMain
					lastWorker = isWorker
					if k == rtCallersKindEmit {
						emitPC := retPC
						if (ent&rtCallersFlagClamp) != 0 && emitPC > 1 {
							emitPC--
						}
						lastKind = 1
						lastEmitPC = emitPC
						if remSkip > 0 {
							remSkip--
						} else {
							pc[written] = emitPC
							written++
							if written >= len(pc) {
								return written, true
							}
						}
					} else {
						lastKind = 2
					}
					if isMain {
						if remSkip > 0 {
							remSkip--
						} else if written < len(pc) {
							pc[written] = rtGoexitVirtPC() + 1
							written++
						}
						return written, true
					}
				}
			}
			if !cacheHit {
				queryPC := retPC
				if queryPC > 1 {
					queryPC--
				}
				pe := rtPCLNBSearch(tbl, queryPC)
				if pe != nil {
					if rtIsCoroBoundaryEntry(pe.fnAddr, pe.flags) {
						if canCache {
							rtAtomicStoreRelaxed64(&rtCallersFastCache[cacheSlot], rpc64|(rtCallersKindCoroStop<<rtCallersKindShift))
						}
						return written, true
					}
					if rtIsSchedResumeEntry(pe.fnAddr) {
						if canCache {
							rtAtomicStoreRelaxed64(&rtCallersFastCache[cacheSlot], rpc64|(rtCallersKindCoroStop<<rtCallersKindShift)|rtCallersFlagSchedResume)
						}
						rtAppendResumedGoroutineTailSkip(pc, &remSkip, &written, skipOutlineParent)
						return written, true
					}
					isOutline := pe.flags&pclnFlagOutline != 0
					if isOutline {
						canCache = false
					}
					isWorker := workerEntry != 0 && pe.fnAddr == workerEntry
					if isWorker {
						seenWorkerEntry = true
					}
					isMain := pe.flags&pclnFlagMainEntry != 0
					var cflags uint64
					if isMain {
						cflags |= rtCallersFlagMain
					}
					if isWorker {
						cflags |= rtCallersFlagWorker
					}
					// Mirror callers.go trailing-noreturn-call clamp so FuncForPC(pc)
					// and CallersFrames(pcs) (pc-1) both resolve inside pe.
					outPC := retPC
					if pe.fnSize >= 2 && outPC >= pe.fnAddr+uintptr(pe.fnSize) {
						outPC = pe.fnAddr + uintptr(pe.fnSize) - 1
					}
					canCacheEmit := canCache
					emitFlags := cflags
					if outPC != retPC {
						if outPC == retPC-1 {
							emitFlags |= rtCallersFlagClamp
						} else {
							canCacheEmit = false
						}
					}

					// Fast path: compact v2 PCLN entry with no inlined calls (hdr & 4 == 0).
					if pe.flags&pclnFlagCompact != 0 && pe.payload != nil && (*(*byte)(pe.payload)&4) == 0 {
						if isOutline || skipOutlineParent != "" {
							lastRetPC = 0
							lastKind = 0
						} else {
							lastRetPC = retPC
							lastEmitPC = outPC
							lastMain = isMain
							lastWorker = isWorker
						}
						if pe.flags&pclnFlagSkip == 0 {
							suppressed := false
							if skipOutlineParent != "" {
								curName := rtPCLNEntryName(pe)
								suppressed = curName == skipOutlineParent
								skipOutlineParent = ""
							}
							if !suppressed {
								if !isOutline && canCacheEmit {
									lastKind = 1
									rtAtomicStoreRelaxed64(&rtCallersFastCache[cacheSlot], rpc64|(rtCallersKindEmit<<rtCallersKindShift)|emitFlags)
								} else if !isOutline && lastRetPC != 0 {
									lastKind = 1
								}
								if remSkip > 0 {
									remSkip--
								} else {
									pc[written] = outPC
									written++
									if written >= len(pc) {
										return written, true
									}
								}
								if isOutline {
									skipOutlineParent = rtPCLNEntryName(pe)
								}
							}
						} else {
							if lastRetPC != 0 {
								lastKind = 2
							}
							if canCache {
								rtAtomicStoreRelaxed64(&rtCallersFastCache[cacheSlot], rpc64|(rtCallersKindSkip<<rtCallersKindShift)|cflags)
							}
						}
						if isMain {
							if remSkip > 0 {
								remSkip--
							} else if written < len(pc) {
								pc[written] = rtGoexitVirtPC() + 1
								written++
							}
							return written, true
						}
					} else {
						nLog := rtPCLNExpandAt(pe, queryPC, &logical)
						if isOutline || skipOutlineParent != "" {
							lastRetPC = 0
							lastKind = 0
						} else {
							lastRetPC = retPC
							lastEmitPC = outPC
							lastMain = isMain
							lastWorker = isWorker
						}
						if nLog > 1 {
							nVPC := 0
							for k := 0; k < nLog; k++ {
								if rtIsSkipLogicalFunc(logical[k].name) {
									continue
								}
								if skipOutlineParent != "" {
									dup := logical[k].name == skipOutlineParent
									skipOutlineParent = ""
									if dup {
										continue
									}
								}
								vPC := rtInternVirtFrame(queryPC, uint32(k), logical[k]) + 1
								lastVPCs[nVPC] = vPC
								nVPC++
							}
							lastNVPC = nVPC
							if lastRetPC != 0 {
								if nVPC > 0 {
									lastKind = 3
								} else {
									lastKind = 2
								}
							}
							for k := 0; k < nVPC; k++ {
								if remSkip > 0 {
									remSkip--
								} else {
									pc[written] = lastVPCs[k]
									written++
									if written >= len(pc) {
										return written, true
									}
								}
							}
							if isOutline && pe.flags&pclnFlagSkip == 0 {
								skipOutlineParent = rtPCLNEntryName(pe)
							}
						} else {
							var name string
							if nLog == 1 {
								name = logical[0].name
							} else {
								name = rtPCLNEntryName(pe)
							}
							if pe.flags&pclnFlagSkip == 0 && !rtIsSkipLogicalFunc(name) {
								suppressed := false
								if skipOutlineParent != "" {
									suppressed = name == skipOutlineParent
									skipOutlineParent = ""
								}
								if !suppressed {
									if lastRetPC != 0 {
										lastKind = 1
									}
									if canCacheEmit {
										rtAtomicStoreRelaxed64(&rtCallersFastCache[cacheSlot], rpc64|(rtCallersKindEmit<<rtCallersKindShift)|emitFlags)
									}
									if remSkip > 0 {
										remSkip--
									} else {
										pc[written] = outPC
										written++
										if written >= len(pc) {
											return written, true
										}
									}
									if isOutline {
										skipOutlineParent = name
									}
								}
							} else {
								if lastRetPC != 0 {
									lastKind = 2
								}
								if canCache {
									rtAtomicStoreRelaxed64(&rtCallersFastCache[cacheSlot], rpc64|(rtCallersKindSkip<<rtCallersKindShift)|cflags)
								}
							}
						}
						if isMain {
							if remSkip > 0 {
								remSkip--
							} else if written < len(pc) {
								pc[written] = rtGoexitVirtPC() + 1
								written++
							}
							return written, true
						}
					}
				} else {
					// Unindexed non-Go frame (reflect trampoline, C/asm leaf, or OS pthread
					// bootstrap frame). Before reaching rtWorkerEntry, fall back to
					// _Unwind_Backtrace so frameless/C/reflect frames unwind via DWARF CFI.
					if !seenWorkerEntry {
						goto fallback
					}
					lastRetPC = 0
					lastKind = 0
					if remSkip > 0 {
						remSkip--
					} else {
						pc[written] = retPC
						written++
						if written >= len(pc) {
							return written, true
						}
					}
				}
			}
		}

		if nextFP == 0 {
			if seenWorkerEntry {
				return written, true
			}
			goto fallback
		}
		if (nextFP&(ptrSz-1)) != 0 || nextFP <= fp || nextFP+2*ptrSz > stackHi || nextFP-fp > rtCallersFPMaxDelta {
			if seenWorkerEntry {
				return written, true
			}
			goto fallback
		}
		fp = nextFP
	}
	if seenWorkerEntry {
		return written, true
	}
fallback:
	for i := 0; i < written; i++ {
		pc[i] = 0
	}
	return 0, false
}
