//go:build llgo && (darwin || linux)

package runtime

import "unsafe"

// ARM64 normal-context leaf vs framed hardware fault classification.
// Executed at the entry of rtPanicFault (never inside the async signal
// handler) so the signal handler never reads lr-4 or fault-time Xn registers.

//go:nosplit
func rtArm64IsFrameStoreInsn(w uint32) bool {
	// Match 64-bit `stp x29, x30, [Rn, #imm]` / `[sp, #imm]!` prologue store.
	return (w & 0xff407c1f) == 0xa900781d
}

//go:nosplit
func rtArm64IsFuncEndInsn(w uint32) bool {
	// Match non-fallthrough function terminators: `ret`, `brk #imm`, `br Xn`,
	// or unconditional `b imm26` (tail call or non-fallthrough block end).
	return w == 0xd65f03c0 ||
		(w&0xffe0001f) == 0xd4200000 ||
		(w&0xfffffc1f) == 0xd61f0000 ||
		(w&0xfc000000) == 0x14000000
}

// rtArm64BranchTarget decodes the PC-relative target of any ARM64 direct
// branch (`b`, `b.cond`, `cbz`, `cbnz`, `tbz`, `tbnz`), reporting whether it
// is conditional (which is strictly intra-function and never a tail call).
//
//go:nosplit
func rtArm64BranchTarget(pc uintptr, w uint32) (target uintptr, isCond, ok bool) {
	if (w & 0xfc000000) == 0x14000000 { // b imm26
		imm := int32(w & 0x03ffffff)
		if (imm & 0x02000000) != 0 {
			imm |= ^int32(0x03ffffff)
		}
		return uintptr(int64(pc) + int64(imm)*4), false, true
	}
	if (w&0xff000010) == 0x54000000 || (w&0x7e000000) == 0x34000000 { // b.cond / cbz / cbnz imm19
		imm := int32((w >> 5) & 0x7ffff)
		if (imm & 0x40000) != 0 {
			imm |= ^int32(0x7ffff)
		}
		return uintptr(int64(pc) + int64(imm)*4), true, true
	}
	if (w & 0x7e000000) == 0x36000000 { // tbz / tbnz imm14
		imm := int32((w >> 5) & 0x3fff)
		if (imm & 0x2000) != 0 {
			imm |= ^int32(0x3fff)
		}
		return uintptr(int64(pc) + int64(imm)*4), true, true
	}
	return 0, false, false
}

// rtArm64HasBranchPastSep reports whether any intra-function branch in
// [groupStart, sepPC) targets past sepPC into faultPC's function, proving
// sepPC is an intra-function early return/branch rather than the end of an
// earlier coalesced function in Apple ld64's __unwind_info table.
//
//go:nosplit
func rtArm64HasBranchPastSep(groupStart, sepPC, faultPC uintptr) bool {
	maxCondTarget := faultPC + ehMaxLeafFuncScanBytes
	for pc := groupStart; pc < sepPC; pc += 4 {
		w := *(*uint32)(unsafe.Pointer(pc))
		tgt, isCond, ok := rtArm64BranchTarget(pc, w)
		if !ok || tgt <= sepPC {
			continue
		}
		if tgt <= faultPC || (isCond && tgt < maxCondTarget) {
			return true
		}
	}
	return false
}

// rtArm64PatchFaultLR runs in normal execution context at the entry of
// rtPanicFault on arm64. The signal handler leaves x30 (lr) untouched so
// rtPanicFault's frame stores [myFP+8] == origLR. When faultPC executed inside
// a framed function, this patches [myFP+8] = faultPC+4 so DWARF/compact unwind
// steps cleanly through the faulting frame; for a frameless leaf it leaves
// [myFP+8] == origLR intact so unwind resumes at the leaf's caller.
//
//go:noinline
//go:nosplit
func rtArm64PatchFaultLR(faultPC, myFP uintptr) {
	if faultPC < ehMinValidAddr || (faultPC&3) != 0 || myFP < ehMinValidAddr || (myFP&7) != 0 {
		return
	}
	// 1. Exact single-function start when available:
	//    - .llgo_pcln (never coalesces functions, Darwin & Linux)
	//    - Linux libgcc_s _Unwind_FindEnclosingFunction (1-to-1 ELF .eh_frame FDEs)
	exactTarget := rtPCLNEntryAddrNoAlloc(faultPC)
	if exactTarget == 0 && GOOS == "linux" {
		// Query faultPC+1 so libgcc_s (_Unwind_Find_FDE(pc-1)) matches even when
		// faultPC is the very first instruction of the function.
		exactTarget = uintptr(unwindFindEnclosingFunction(unsafe.Pointer(faultPC + 1)))
	}
	if exactTarget >= ehMinValidAddr && exactTarget <= faultPC && faultPC-exactTarget < ehMaxLeafFuncScanBytes {
		for pc := exactTarget; pc < faultPC; pc += 4 {
			if rtArm64IsFrameStoreInsn(*(*uint32)(unsafe.Pointer(pc))) {
				*(*uintptr)(unsafe.Pointer(myFP + 8)) = faultPC + 4
				return
			}
		}
		return
	}

	// 2. Stripped Darwin -pclntab=none (or no-FDE fallback):
	//    (a) If the faulting function already saved origLR into [callerFP+8],
	//        it is framed (covers framed functions before any call).
	callerFP := *(*uintptr)(unsafe.Pointer(myFP))
	origLR := *(*uintptr)(unsafe.Pointer(myFP + 8))
	if callerFP > myFP && callerFP-myFP < ehMaxLeafFPDelta && (callerFP&7) == 0 &&
		*(*uintptr)(unsafe.Pointer(callerFP + 8)) == origLR {
		*(*uintptr)(unsafe.Pointer(myFP + 8)) = faultPC + 4
		return
	}

	//    (b) On Darwin, Apple ld64 coalesces adjacent identical compact-unwind
	//        entries in __unwind_info, so _Unwind_FindEnclosingFunction returns
	//        the coalesced group start rather than faultPC's exact entry. Scan
	//        backward from faultPC-4 to groupStart, stopping at any previous
	//        function terminator unless an intra-function branch jumps past it.
	groupStart := uintptr(unwindFindEnclosingFunction(unsafe.Pointer(faultPC + 1)))
	if groupStart < ehMinValidAddr || groupStart > faultPC {
		return
	}
	if faultPC-groupStart >= ehMaxLeafFuncScanBytes {
		groupStart = faultPC - ehMaxLeafFuncScanBytes
	}
	for pc := faultPC; pc > groupStart; {
		pc -= 4
		w := *(*uint32)(unsafe.Pointer(pc))
		if rtArm64IsFrameStoreInsn(w) {
			*(*uintptr)(unsafe.Pointer(myFP + 8)) = faultPC + 4
			return
		}
		if rtArm64IsFuncEndInsn(w) && !rtArm64HasBranchPastSep(groupStart, pc, faultPC) {
			return
		}
	}
}
