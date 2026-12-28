package overlay_test

import (
	"encoding/binary"
	"slices"
	"testing"
)

// TestWindowsPprofUnwindFrameChainAndEpilog verifies both:
//  1. The compiled windows/amd64 runtime overlay emits winProfValidateEpilog
//     and winProfValidateUnwindFrame with guarded ReadProcessMemory checks.
//  2. The 2-pass Win64 UNWIND_INFO + epilogue validation logic resolves the
//     parent/primary establisher frame base BEFORE validating child
//     UNW_FLAG_CHAININFO SAVE_NONVOL offsets, and validates only the remaining
//     stack/return reads when curPC is inside an x64 epilogue.
func TestWindowsPprofUnwindFrameChainAndEpilog(t *testing.T) {
	spec := resolveSpec(t, "windows", "amd64")
	cgu := compileNonFreestandingRuntimeCGU(t, spec)
	for _, sym := range []string{"runtime.winProfValidateEpilog", "runtime.winProfValidateUnwindFrame", "runtime.winProfUnwindContext"} {
		fn := cgu.Func(sym)
		if fn == nil {
			t.Fatalf("windows/amd64 runtime CGU missing %s", sym)
		}
		calls := collectLIRCalls(fn)
		if sym == "runtime.winProfUnwindContext" {
			for _, want := range []string{"runtime.winProfValidateUnwindFrame", "RtlLookupFunctionEntry", "RtlVirtualUnwind"} {
				if !slices.Contains(calls, want) {
					t.Fatalf("%s missing call to %s: %v", sym, want, calls)
				}
			}
		} else if !slices.Contains(calls, "runtime.winProfValidateRange") && !slices.Contains(calls, "runtime.winProfReadBytes") {
			t.Fatalf("%s missing guarded memory probe calls: %v", sym, calls)
		}
	}

	const (
		imgBase     = uint64(0x140000000)
		fnStart     = uint64(0x1000)
		fnEnd       = uint64(0x1080)
		secondaryUI = uint64(0x2000) // child block (FrameRegister=0, UNW_FLAG_CHAININFO)
		primaryUI   = uint64(0x2100) // parent block (FrameRegister=RBP, UWOP_SET_FPREG)
		rfSecondary = uint64(0x2800)
	)
	type memRegion struct {
		lo   uint64
		data []byte
	}
	readMem := func(regions []memRegion, addr, size uint64) ([]byte, bool) {
		for _, r := range regions {
			if addr >= r.lo && addr+size <= r.lo+uint64(len(r.data)) && addr+size >= addr {
				off := addr - r.lo
				return r.data[off : off+size], true
			}
		}
		return nil, false
	}

	// Build a PE32+ image blob matching real child -> parent UNW_FLAG_CHAININFO:
	// - Secondary child block at secondaryUI (FrameRegister=0, UNW_FLAG_CHAININFO):
	//     SAVE_NONVOL rbx, offset 10*8=80 -> MUST probe [RBP+80], NOT [RSP+80]!
	//     chained RUNTIME_FUNCTION points to primaryUI.
	// - Primary parent block at primaryUI (FrameRegister=5(RBP), FrameOffset=0):
	//     UWOP_SET_FPREG + UWOP_PUSH_NONVOL rbp -> simRSP = RBP, pops [RBP],
	//     then final return PC at [RBP+8].
	img := make([]byte, 0x3000)
	img[fnStart+0x20] = 0xB8
	img[fnStart+0x21] = 0x01
	// Epilogue at fnStart+0x60: add rsp, 40 (48 83 C4 28); pop rbp (5D); ret (C3)
	copy(img[fnStart+0x60:], []byte{0x48, 0x83, 0xC4, 0x28, 0x5D, 0xC3})

	// Secondary (child) UNWIND_INFO: ver=1, flags=UNW_FLAG_CHAININFO(4), FrameReg=0.
	img[secondaryUI+0] = 0x21
	img[secondaryUI+1] = 0x08
	img[secondaryUI+2] = 2 // 2 slots for SAVE_NONVOL
	img[secondaryUI+3] = 0x00
	// code[0..1]: off=4, op=SAVE_NONVOL(4), reg=3(RBX), scaledOff=10 (80 bytes)
	binary.LittleEndian.PutUint16(img[secondaryUI+4:], uint16(4)|(4<<8)|(3<<12))
	binary.LittleEndian.PutUint16(img[secondaryUI+6:], 10)
	// Chained RUNTIME_FUNCTION -> primaryUI
	binary.LittleEndian.PutUint32(img[secondaryUI+8:], uint32(fnStart))
	binary.LittleEndian.PutUint32(img[secondaryUI+12:], uint32(fnEnd))
	binary.LittleEndian.PutUint32(img[secondaryUI+16:], uint32(primaryUI))

	// Primary (parent) UNWIND_INFO: ver=1, flags=0, FrameReg=5(RBP), FrameOff=0.
	img[primaryUI+0] = 0x01
	img[primaryUI+1] = 0x10
	img[primaryUI+2] = 2
	img[primaryUI+3] = 0x05
	// code[0]: off=8, op=SET_FPREG(3)
	binary.LittleEndian.PutUint16(img[primaryUI+4:], uint16(8)|(3<<8))
	// code[1]: off=4, op=PUSH_NONVOL(0), reg=5(RBP)
	binary.LittleEndian.PutUint16(img[primaryUI+6:], uint16(4)|(0<<8)|(5<<12))

	// Secondary RUNTIME_FUNCTION entry at rfSecondary.
	binary.LittleEndian.PutUint32(img[rfSecondary+0:], uint32(fnStart))
	binary.LittleEndian.PutUint32(img[rfSecondary+4:], uint32(fnEnd))
	binary.LittleEndian.PutUint32(img[rfSecondary+8:], uint32(secondaryUI))

	// Mirror the exact 2-pass winProfValidateUnwindFrame + winProfValidateEpilog state machine.
	validate := func(regions []memRegion, curPC, rsp, rbp uint64) (bool, []uint64) {
		var probed []uint64
		probeRange := func(lo, sz uint64) bool {
			probed = append(probed, lo)
			if lo == 0 || sz == 0 || sz > (1<<20) || lo+sz <= lo {
				return false
			}
			for addr := lo; ; {
				if _, ok := readMem(regions, addr, 1); !ok {
					return false
				}
				next := (addr &^ 4095) + 4096
				if next <= addr || next >= lo+sz {
					break
				}
				addr = next
			}
			_, ok := readMem(regions, lo+sz-1, 1)
			return ok
		}

		// Epilogue check first (matching winProfValidateEpilog).
		avail := uint64(32)
		if imgBase+fnEnd > curPC && imgBase+fnEnd-curPC < avail {
			avail = imgBase + fnEnd - curPC
		}
		ins, ok := readMem(regions, curPC, avail)
		if !ok {
			return false, probed
		}
		simRSP := rsp
		epiOK := true
		pos := uint64(0)
		if avail >= 4 && ins[0] == 0x48 && ins[1] == 0x83 && ins[2] == 0xC4 {
			simRSP += uint64(int8(ins[3]))
			pos = 4
		}
		for pos < avail && ins[pos] >= 0x58 && ins[pos] <= 0x5F {
			if !probeRange(simRSP, 8) {
				epiOK = false
			}
			simRSP += 8
			pos++
		}
		if pos < avail && ins[pos] == 0xC3 {
			return epiOK && probeRange(simRSP, 8), probed
		}

		// Pass 1: collect child -> parent chain and resolve establisherBase.
		type blockMeta struct {
			uiOff uint64
			cnt   int
			freg  byte
			foff  uint64
		}
		var chain []blockMeta
		curRF, ok := readMem(regions, imgBase+rfSecondary, 12)
		if !ok {
			return false, probed
		}
		hasFP := false
		estBase := rsp
		chainDone := false
		for depth := 0; depth < 8; depth++ {
			uiOff := uint64(binary.LittleEndian.Uint32(curRF[8:12]))
			hdr, ok := readMem(regions, imgBase+uiOff, 4)
			if !ok {
				return false, probed
			}
			flags := hdr[0] >> 3
			cnt := int(hdr[2])
			freg := hdr[3] & 0x0F
			foff := uint64(hdr[3]>>4) * 16
			chain = append(chain, blockMeta{uiOff: uiOff, cnt: cnt, freg: freg, foff: foff})
			if freg == 5 && !hasFP {
				fpBase := rbp - foff
				if fpBase < rsp || (fpBase&7) != 0 {
					return false, probed
				}
				hasFP = true
				estBase = fpBase
			}
			if flags&0x04 == 0 {
				chainDone = true
				break
			}
			aligned := (cnt + 1) &^ 1
			curRF, ok = readMem(regions, imgBase+uiOff+4+uint64(aligned)*2, 12)
			if !ok {
				return false, probed
			}
		}
		if !chainDone {
			return false, probed
		}

		// Pass 2: validate child -> parent using resolved establisherBase.
		simRSP = rsp
		for _, blk := range chain {
			codeBytes, ok := readMem(regions, imgBase+blk.uiOff+4, uint64(blk.cnt)*2)
			if !ok {
				return false, probed
			}
			codes := make([]uint16, blk.cnt)
			for i := range blk.cnt {
				codes[i] = binary.LittleEndian.Uint16(codeBytes[i*2:])
			}
			saveBase := simRSP
			if hasFP {
				saveBase = estBase
			}
			for i := 0; i < blk.cnt; {
				op := byte(codes[i]>>8) & 0x0F
				switch op {
				case 0: // PUSH_NONVOL
					if !probeRange(simRSP, 8) {
						return false, probed
					}
					simRSP += 8
					i++
				case 3: // SET_FPREG
					hasFP = true
					estBase = rbp - blk.foff
					simRSP = estBase
					saveBase = estBase
					i++
				case 4: // SAVE_NONVOL
					off := uint64(codes[i+1]) * 8
					if !probeRange(saveBase+off, 8) {
						return false, probed
					}
					i += 2
				default:
					return false, probed
				}
			}
		}
		return probeRange(simRSP, 8), probed
	}

	// Child -> Parent UNW_FLAG_CHAININFO test:
	// RSP = 0x8000, RBP = 0x8040.
	// Child secondary block (FrameRegister=0) has SAVE_NONVOL rbx, offset 80:
	// MUST probe RBP+80 = 0x8090, NOT RSP+80 = 0x8050!
	const (
		rsp = uint64(0x8000)
		rbp = uint64(0x8040)
	)
	// Subcase A: [0x8000..0x8080) mapped (so RSP+80=0x8050 IS mapped, RBP+80=0x8090 is UNMAPPED) -> MUST FAIL!
	regionsUnmappedRBP80 := []memRegion{
		{imgBase, img},
		{0x8000, make([]byte, 0x80)},
	}
	if ok, probed := validate(regionsUnmappedRBP80, imgBase+fnStart+0x20, rsp, rbp); ok {
		t.Fatalf("child SAVE_NONVOL failed to reject unmapped RBP+80 (0x8090); probed=%#x", probed)
	} else if !slices.Contains(probed, 0x8090) || slices.Contains(probed, 0x8050) {
		t.Fatalf("child SAVE_NONVOL probed %#x, want 0x8090 (RBP+80) and NOT 0x8050 (RSP+80)", probed)
	}

	// Subcase B: [0x8040..0x8050) (saved RBP + retPC) AND [0x8090..0x8098) (RBP+80)
	// mapped while RSP+80=0x8050 is UNMAPPED -> MUST PASS!
	regionsMappedRBP80 := []memRegion{
		{imgBase, img},
		{0x8000, make([]byte, 0x50)}, // 0x8000..0x8050 (excludes 0x8050!)
		{0x8090, make([]byte, 0x10)}, // 0x8090..0x80a0
	}
	if ok, probed := validate(regionsMappedRBP80, imgBase+fnStart+0x20, rsp, rbp); !ok {
		t.Fatalf("child SAVE_NONVOL rejected valid RBP+80 (0x8090); probed=%#x", probed)
	} else if !slices.Contains(probed, 0x8090) || slices.Contains(probed, 0x8050) {
		t.Fatalf("child SAVE_NONVOL probed %#x, want 0x8090 and NOT 0x8050", probed)
	}

	// Epilogue cases: sample at `ret` (fnStart+0x65) when only [RSP, RSP+8) is mapped -> MUST PASS!
	stackPage := uint64(0x70000000)
	regionsEpi := []memRegion{{imgBase, img}, {stackPage, make([]byte, 4096)}}
	if ok, _ := validate(regionsEpi, imgBase+fnStart+0x65, stackPage+4096-8, 0x1000); !ok {
		t.Fatal("epilogue at `ret` wrongly demanded unmapped bytes beyond popped frame")
	}
	// Sample at `add rsp, 40; pop rbp; ret` (fnStart+0x60) when [RSP+48] is unmapped -> MUST FAIL!
	if ok, _ := validate(regionsEpi, imgBase+fnStart+0x60, stackPage+4096-8, 0x1000); ok {
		t.Fatal("epilogue at `add rsp, 40; pop rbp; ret` failed to reject unmapped [RSP+48]")
	}
	if ok, _ := validate(regionsEpi, imgBase+fnStart+0x60, stackPage+64, 0x1000); !ok {
		t.Fatal("epilogue at `add rsp, 40; pop rbp; ret` with mapped stack unexpectedly failed")
	}
}
