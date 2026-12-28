//go:build llgo && !freestanding && windows && amd64

package runtime

import "unsafe"

// Win64 PE32+ UNWIND_INFO and x64 epilogue validator for CPU profile stack
// unwinding. Probes every stack and frame-register address via
// ReadProcessMemory before RtlVirtualUnwind touches memory.

const (
	winUnwFlagChainInfo byte = 0x04
	winUnwOpPushNonvol  byte = 0
	winUnwOpAllocLarge  byte = 1
	winUnwOpAllocSmall  byte = 2
	winUnwOpSetFPReg    byte = 3
	winUnwOpSaveNonvol  byte = 4
	winUnwOpSaveNVFar   byte = 5
	winUnwOpEpilog      byte = 6
	winUnwOpSaveXMM128  byte = 8
	winUnwOpSaveXMMFar  byte = 9
	winUnwOpPushMachFrm byte = 10
	winUnwMaxChainDepth      = 8
)

//go:nosplit
func winProfCtxIntReg(ctx *winContext, reg byte) (uintptr, bool) {
	switch reg {
	case 0:
		return uintptr(ctx.rax), true
	case 1:
		return uintptr(ctx.rcx), true
	case 2:
		return uintptr(ctx.rdx), true
	case 3:
		return uintptr(ctx.rbx), true
	case 4:
		return uintptr(ctx.rsp), true
	case 5:
		return uintptr(ctx.rbp), true
	case 6:
		return uintptr(ctx.rsi), true
	case 7:
		return uintptr(ctx.rdi), true
	case 8:
		return uintptr(ctx.r8), true
	case 9:
		return uintptr(ctx.r9), true
	case 10:
		return uintptr(ctx.r10), true
	case 11:
		return uintptr(ctx.r11), true
	case 12:
		return uintptr(ctx.r12), true
	case 13:
		return uintptr(ctx.r13), true
	case 14:
		return uintptr(ctx.r14), true
	case 15:
		return uintptr(ctx.r15), true
	default:
		return 0, false
	}
}

//go:nosplit
func winProfUnwindCodeSlots(op, info byte) int {
	switch op {
	case winUnwOpPushNonvol, winUnwOpAllocSmall, winUnwOpSetFPReg, winUnwOpEpilog, winUnwOpPushMachFrm:
		return 1
	case winUnwOpAllocLarge:
		if info == 0 {
			return 2
		}
		if info == 1 {
			return 3
		}
		return 0
	case winUnwOpSaveNonvol, winUnwOpSaveXMM128:
		return 2
	case winUnwOpSaveNVFar, winUnwOpSaveXMMFar:
		return 3
	default:
		return 0
	}
}

//go:nosplit
func winProfReadLE32(b *[32]byte, off int) uint32 {
	return uint32(b[off]) | uint32(b[off+1])<<8 | uint32(b[off+2])<<16 | uint32(b[off+3])<<24
}

// winProfValidateEpilog recognizes canonical Win64 x64 epilogues starting at
// curPC (optional add/lea/mov rsp, zero or more pops, and terminating ret or
// tail-call jmp) and validates ONLY the remaining stack/return reads performed
// by RtlVirtualUnwind, so a sample at `ret` after `add rsp, N` does not demand
// unmapped bytes beyond the popped frame.
//
//go:nosplit
func winProfValidateEpilog(proc, curPC, fnStart, fnEnd uintptr, ctx *winContext) (isEpilog, valid bool) {
	if curPC < fnStart || (fnEnd > fnStart && curPC >= fnEnd) {
		return false, false
	}
	avail := 32
	if fnEnd > curPC && fnEnd-curPC < uintptr(avail) {
		avail = int(fnEnd - curPC)
	}
	var ins [32]byte
	if avail <= 0 || !winProfReadBytes(proc, curPC, unsafe.Pointer(&ins[0]), uintptr(avail)) {
		return false, false
	}

	origRSP := uintptr(ctx.rsp)
	simRSP := origRSP
	allOK := true
	pos := 0

	// Optional initial stack deallocation instruction.
	if avail >= 4 && ins[0] == 0x48 && ins[1] == 0x83 && ins[2] == 0xC4 {
		// add rsp, imm8
		imm := int64(int8(ins[3]))
		if imm < 0 || uintptr(imm) > winProfMaxFPStride || simRSP+uintptr(imm) < simRSP {
			return false, false
		}
		simRSP += uintptr(imm)
		pos = 4
	} else if avail >= 7 && ins[0] == 0x48 && ins[1] == 0x81 && ins[2] == 0xC4 {
		// add rsp, imm32
		imm := int64(int32(winProfReadLE32(&ins, 3)))
		if imm < 0 || uintptr(imm) > winProfMaxFPStride || simRSP+uintptr(imm) < simRSP {
			return false, false
		}
		simRSP += uintptr(imm)
		pos = 7
	} else if avail >= 5 && ins[0] == 0x48 && ins[1] == 0x8D && ins[2] == 0x64 && ins[3] == 0x24 {
		// lea rsp, [rsp+disp8]
		imm := int64(int8(ins[4]))
		if imm < 0 || uintptr(imm) > winProfMaxFPStride || simRSP+uintptr(imm) < simRSP {
			return false, false
		}
		simRSP += uintptr(imm)
		pos = 5
	} else if avail >= 8 && ins[0] == 0x48 && ins[1] == 0x8D && ins[2] == 0xA4 && ins[3] == 0x24 {
		// lea rsp, [rsp+disp32]
		imm := int64(int32(winProfReadLE32(&ins, 4)))
		if imm < 0 || uintptr(imm) > winProfMaxFPStride || simRSP+uintptr(imm) < simRSP {
			return false, false
		}
		simRSP += uintptr(imm)
		pos = 8
	} else if avail >= 3 && ins[0] == 0x48 && ((ins[1] == 0x89 && ins[2] == 0xEC) || (ins[1] == 0x8B && ins[2] == 0xE5)) {
		// mov rsp, rbp
		newRSP := uintptr(ctx.rbp)
		if (newRSP&7) != 0 || newRSP < origRSP || newRSP-origRSP > winProfMaxFPStride {
			allOK = false
		} else {
			simRSP = newRSP
		}
		pos = 3
	} else if avail >= 3 && (ins[0] == 0x48 || ins[0] == 0x49) && ins[1] == 0x8D {
		// lea rsp, [frameReg + disp0/disp8/disp32]
		modrm := ins[2]
		mod := modrm >> 6
		regField := (modrm >> 3) & 7
		rm := modrm & 7
		if regField == 4 && rm != 4 && mod <= 2 && !(mod == 0 && rm == 5) {
			srcReg := rm | ((ins[0] & 1) << 3)
			base, ok := winProfCtxIntReg(ctx, srcReg)
			var disp int64
			step := 3
			if mod == 1 {
				if avail < 4 {
					return false, false
				}
				disp = int64(int8(ins[3]))
				step = 4
			} else if mod == 2 {
				if avail < 7 {
					return false, false
				}
				disp = int64(int32(winProfReadLE32(&ins, 3)))
				step = 7
			}
			newRSP := uintptr(int64(base) + disp)
			if !ok || (newRSP&7) != 0 || newRSP < origRSP || newRSP-origRSP > winProfMaxFPStride {
				allOK = false
			} else {
				simRSP = newRSP
			}
			pos = step
		}
	}

	// Zero or more pop reg instructions.
	for pos < avail {
		b := ins[pos]
		if b >= 0x58 && b <= 0x5F {
			if !winProfValidateRange(proc, simRSP, 8) {
				allOK = false
			}
			if simRSP+8 < simRSP || (simRSP+8)-origRSP > winProfMaxFPStride {
				allOK = false
			} else {
				simRSP += 8
			}
			pos++
			continue
		}
		if b == 0x41 && pos+1 < avail && ins[pos+1] >= 0x58 && ins[pos+1] <= 0x5F {
			if !winProfValidateRange(proc, simRSP, 8) {
				allOK = false
			}
			if simRSP+8 < simRSP || (simRSP+8)-origRSP > winProfMaxFPStride {
				allOK = false
			} else {
				simRSP += 8
			}
			pos += 2
			continue
		}
		break
	}
	if pos >= avail {
		return false, false
	}

	terminated := false
	switch ins[pos] {
	case 0xC3: // ret
		terminated = true
	case 0xF3: // rep ret
		if pos+1 < avail && ins[pos+1] == 0xC3 {
			terminated = true
		}
	case 0xC2: // ret imm16
		if pos+3 <= avail {
			terminated = true
		}
	case 0xEB: // jmp rel8 (tail call if outside function bounds)
		if pos+2 <= avail {
			tgt := curPC + uintptr(pos+2) + uintptr(int64(int8(ins[pos+1])))
			if fnEnd > fnStart && (tgt < fnStart || tgt >= fnEnd) {
				terminated = true
			}
		}
	case 0xE9: // jmp rel32 (tail call if outside function bounds)
		if pos+5 <= avail {
			tgt := curPC + uintptr(pos+5) + uintptr(int64(int32(winProfReadLE32(&ins, pos+1))))
			if fnEnd > fnStart && (tgt < fnStart || tgt >= fnEnd) {
				terminated = true
			}
		}
	case 0xFF: // jmp [rip+disp32]
		if pos+6 <= avail && ins[pos+1] == 0x25 {
			terminated = true
		}
	case 0x48: // REX.W jmp [rip+disp32]
		if pos+7 <= avail && ins[pos+1] == 0xFF && ins[pos+2] == 0x25 {
			terminated = true
		}
	}
	if !terminated {
		return false, false
	}
	if !allOK || simRSP < origRSP || simRSP-origRSP > winProfMaxFPStride {
		return true, false
	}
	return true, winProfValidateRange(proc, simRSP, 8)
}

type winProfChainBlock struct {
	uinfo     uintptr
	prologOff uintptr
	count     int
	frameReg  byte
	frameOff  uintptr
	flags     byte
}

// winProfValidateUnwindFrame parses fn's PE32+ UNWIND_INFO (including chained
// RUNTIME_FUNCTION blocks and x64 epilogues) via ReadProcessMemory and probes
// every stack and frame-register slot that RtlVirtualUnwind can dereference so
// a corrupted or partially unmapped non-leaf frame never faults the sampler.
//
// Pass 1 collects the child->parent UNW_FLAG_CHAININFO chain (up to
// winUnwMaxChainDepth blocks, stack-allocated) and resolves any inherited
// establisher frame base from the parent/primary record before Pass 2 validates
// child SAVE_NONVOL/SAVE_XMM128 offsets against that establisher base.
//
//go:nosplit
func winProfValidateUnwindFrame(proc, imageBase, curPC uintptr, fn *winRuntimeFunction, ctx *winContext) bool {
	if imageBase == 0 || fn == nil || ctx == nil {
		return false
	}
	origRSP := uintptr(ctx.rsp)
	if origRSP == 0 || (origRSP&7) != 0 {
		return false
	}
	var curFn winRuntimeFunction
	if !winProfReadBytes(proc, uintptr(unsafe.Pointer(fn)), unsafe.Pointer(&curFn), unsafe.Sizeof(curFn)) {
		return false
	}
	primaryStart := imageBase + uintptr(curFn.beginAddress)
	primaryEnd := imageBase + uintptr(curFn.endAddress)
	if isEpi, ok := winProfValidateEpilog(proc, curPC, primaryStart, primaryEnd, ctx); isEpi {
		return ok
	}

	var chain [winUnwMaxChainDepth]winProfChainBlock
	var codes [256]uint16
	nBlocks := 0
	hasFPBase := false
	establisherBase := origRSP
	chainDone := false

	// Pass 1: walk child -> parent chain and resolve effective establisher base.
	for depth := 0; depth < winUnwMaxChainDepth; depth++ {
		hops := 0
		for (curFn.unwindData & 1) != 0 {
			if hops >= winUnwMaxChainDepth {
				return false
			}
			hops++
			nextAddr := imageBase + uintptr(curFn.unwindData&^uint32(1))
			if !winProfReadBytes(proc, nextAddr, unsafe.Pointer(&curFn), unsafe.Sizeof(curFn)) {
				return false
			}
		}
		if curFn.unwindData == 0 {
			return false
		}
		uinfo := imageBase + uintptr(curFn.unwindData)
		var hdr [4]byte
		if !winProfReadBytes(proc, uinfo, unsafe.Pointer(&hdr[0]), 4) {
			return false
		}
		ver := hdr[0] & 0x07
		flags := hdr[0] >> 3
		if ver != 1 && ver != 2 {
			return false
		}
		prologSize := uintptr(hdr[1])
		count := int(hdr[2])
		frameReg := hdr[3] & 0x0F
		frameOff := uintptr(hdr[3]>>4) * 16

		prologOff := ^uintptr(0)
		if depth == 0 {
			fnStart := imageBase + uintptr(curFn.beginAddress)
			if curPC < fnStart {
				return false
			}
			if curPC < fnStart+prologSize {
				prologOff = curPC - fnStart
			}
		}
		chain[nBlocks] = winProfChainBlock{
			uinfo:     uinfo,
			prologOff: prologOff,
			count:     count,
			frameReg:  frameReg,
			frameOff:  frameOff,
			flags:     flags,
		}
		nBlocks++

		if frameReg != 0 && !hasFPBase {
			if count > 0 {
				if !winProfReadBytes(proc, uinfo+4, unsafe.Pointer(&codes[0]), uintptr(count)*2) {
					return false
				}
			}
			setFPActive := false
			for i := 0; i < count; {
				c := codes[i]
				cOff := uintptr(byte(c))
				op := byte(c>>8) & 0x0F
				info := byte(c>>12) & 0x0F
				step := winProfUnwindCodeSlots(op, info)
				if step == 0 || i+step > count {
					return false
				}
				if op == winUnwOpSetFPReg && prologOff >= cOff {
					setFPActive = true
					break
				}
				i += step
			}
			if setFPActive || (depth > 0 && prologOff == ^uintptr(0)) {
				fpVal, ok := winProfCtxIntReg(ctx, frameReg)
				if !ok || fpVal < frameOff {
					return false
				}
				fpBase := fpVal - frameOff
				if (fpBase&7) != 0 || fpBase < origRSP || fpBase-origRSP > winProfMaxFPStride {
					return false
				}
				hasFPBase = true
				establisherBase = fpBase
			}
		}

		if (flags & winUnwFlagChainInfo) == 0 {
			chainDone = true
			break
		}
		alignedCodes := (count + 1) &^ 1
		chainAddr := uinfo + 4 + uintptr(alignedCodes)*2
		if !winProfReadBytes(proc, chainAddr, unsafe.Pointer(&curFn), unsafe.Sizeof(curFn)) {
			return false
		}
	}
	if !chainDone || nBlocks == 0 {
		return false
	}

	// Pass 2: validate every unwind-accessed stack/frame slot child -> parent.
	simRSP := origRSP
	machFrame := false
	for bi := 0; bi < nBlocks; bi++ {
		blk := chain[bi]
		if blk.count > 0 {
			if !winProfReadBytes(proc, blk.uinfo+4, unsafe.Pointer(&codes[0]), uintptr(blk.count)*2) {
				return false
			}
		}
		saveBase := simRSP
		if hasFPBase {
			saveBase = establisherBase
		}
		for i := 0; i < blk.count; {
			c := codes[i]
			cOff := uintptr(byte(c))
			op := byte(c>>8) & 0x0F
			info := byte(c>>12) & 0x0F
			step := winProfUnwindCodeSlots(op, info)
			if step == 0 || i+step > blk.count {
				return false
			}
			if blk.prologOff < cOff {
				i += step
				continue
			}
			switch op {
			case winUnwOpPushNonvol:
				if !winProfValidateRange(proc, simRSP, 8) {
					return false
				}
				if simRSP+8 < simRSP || (simRSP+8)-origRSP > winProfMaxFPStride {
					return false
				}
				simRSP += 8
			case winUnwOpAllocLarge:
				var sz uintptr
				if info == 0 {
					sz = uintptr(codes[i+1]) * 8
				} else {
					sz = uintptr(uint32(codes[i+1]) | (uint32(codes[i+2]) << 16))
				}
				if sz > winProfMaxFPStride || simRSP+sz < simRSP || (simRSP+sz)-origRSP > winProfMaxFPStride {
					return false
				}
				simRSP += sz
			case winUnwOpAllocSmall:
				sz := uintptr(info)*8 + 8
				if simRSP+sz < simRSP || (simRSP+sz)-origRSP > winProfMaxFPStride {
					return false
				}
				simRSP += sz
			case winUnwOpSetFPReg:
				if blk.frameReg == 0 {
					return false
				}
				fpVal, ok := winProfCtxIntReg(ctx, blk.frameReg)
				if !ok || fpVal < blk.frameOff {
					return false
				}
				fpBase := fpVal - blk.frameOff
				if (fpBase&7) != 0 || fpBase < origRSP || fpBase-origRSP > winProfMaxFPStride {
					return false
				}
				hasFPBase = true
				establisherBase = fpBase
				simRSP = fpBase
				saveBase = fpBase
			case winUnwOpSaveNonvol:
				off := uintptr(codes[i+1]) * 8
				if saveBase+off < saveBase || !winProfValidateRange(proc, saveBase+off, 8) {
					return false
				}
			case winUnwOpSaveNVFar:
				off := uintptr(uint32(codes[i+1]) | (uint32(codes[i+2]) << 16))
				if off > winProfMaxFPStride || saveBase+off < saveBase || !winProfValidateRange(proc, saveBase+off, 8) {
					return false
				}
			case winUnwOpEpilog:
			case winUnwOpSaveXMM128:
				off := uintptr(codes[i+1]) * 16
				if saveBase+off < saveBase || !winProfValidateRange(proc, saveBase+off, 16) {
					return false
				}
			case winUnwOpSaveXMMFar:
				off := uintptr(uint32(codes[i+1]) | (uint32(codes[i+2]) << 16))
				if off > winProfMaxFPStride || saveBase+off < saveBase || !winProfValidateRange(proc, saveBase+off, 16) {
					return false
				}
			case winUnwOpPushMachFrm:
				nWords := uintptr(5)
				if info != 0 {
					nWords = 6
				}
				sz := nWords * 8
				if !winProfValidateRange(proc, simRSP, sz) {
					return false
				}
				if simRSP+sz < simRSP || (simRSP+sz)-origRSP > winProfMaxFPStride {
					return false
				}
				simRSP += sz
				machFrame = true
			default:
				return false
			}
			i += step
		}
	}
	if !machFrame {
		return winProfValidateRange(proc, simRSP, 8)
	}
	return true
}
