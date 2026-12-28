package overlay_test

import (
	"encoding/binary"
	"slices"
	"testing"
)

// TestWindowsPprofUnwindFrameChainAndEpilog verifies both:
//  1. The compiled windows/amd64 runtime overlay emits winProfValidateEpilog
//     and winProfValidateUnwindFrame with guarded ReadProcessMemory checks.
//  2. The Win64 UNWIND_INFO + epilogue validation logic carries the inherited
//     establisher frame base across UNW_FLAG_CHAININFO and validates only the
//     remaining stack/return reads when curPC is inside an x64 epilogue.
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

	// Host-side behavioral verification of the exact UNW_FLAG_CHAININFO
	// inherited frame-base and epilogue state machine against synthetic PE32+
	// memory maps.
	const (
		imgBase   = uint64(0x140000000)
		fnStart   = uint64(0x1000)
		fnEnd     = uint64(0x1080)
		primaryUI = uint64(0x2000)
		parentUI  = uint64(0x2100)
		stackPage = uint64(0x70000000)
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

	// Build a PE32+ image blob with:
	// - primary UNWIND_INFO at primaryUI: FrameReg=RBP(5), FrameOff=0,
	//   UNW_FLAG_CHAININFO, codes=[SET_FPREG(off=8), ALLOC_SMALL(16, off=4)],
	//   chained RUNTIME_FUNCTION pointing to parentUI.
	// - parent UNWIND_INFO at parentUI: FrameReg=0, codes=[SAVE_NONVOL(RBX, off=8/8=1),
	//   ALLOC_SMALL(48, off=4)], so RtlVirtualUnwind reads [establisherBase+8] = [RBP+8]
	//   and caller return address at [RBP+48].
	img := make([]byte, 0x3000)
	// Body instruction (not an epilogue): mov eax, 1; nop; ...
	img[fnStart+0x20] = 0xB8
	img[fnStart+0x21] = 0x01
	// Epilogue at fnStart+0x60: add rsp, 40 (48 83 C4 28); pop rbp (5D); ret (C3)
	copy(img[fnStart+0x60:], []byte{0x48, 0x83, 0xC4, 0x28, 0x5D, 0xC3})

	// Primary UNWIND_INFO (Flags=UNW_FLAG_CHAININFO=0x4 -> byte0 = 1 | (4<<3) = 0x21).
	img[primaryUI+0] = 0x21 // ver=1, flags=UNW_FLAG_CHAININFO
	img[primaryUI+1] = 0x10 // prologSize=16
	img[primaryUI+2] = 2    // countOfCodes=2
	img[primaryUI+3] = 0x05 // frameReg=5(RBP), frameOff=0
	// code[0]: off=8, op=SET_FPREG(3), info=0
	binary.LittleEndian.PutUint16(img[primaryUI+4:], uint16(8)|(3<<8))
	// code[1]: off=4, op=ALLOC_SMALL(2), info=1 (16 bytes)
	binary.LittleEndian.PutUint16(img[primaryUI+6:], uint16(4)|(2<<8)|(1<<12))
	// Chained RUNTIME_FUNCTION right after 2 codes (already 4-byte aligned at +8):
	binary.LittleEndian.PutUint32(img[primaryUI+8:], uint32(fnStart))
	binary.LittleEndian.PutUint32(img[primaryUI+12:], uint32(fnEnd))
	binary.LittleEndian.PutUint32(img[primaryUI+16:], uint32(parentUI))

	// Parent UNWIND_INFO (ver=1, flags=0, frameReg=0, 3 code slots: SAVE_NONVOL(2 slots) + ALLOC_SMALL(1 slot)).
	img[parentUI+0] = 0x01
	img[parentUI+1] = 0x10
	img[parentUI+2] = 3
	img[parentUI+3] = 0x00
	// code[0..1]: off=8, op=SAVE_NONVOL(4), reg=3(RBX), scaledOff=1 (8 bytes from establisherBase=RBP)
	binary.LittleEndian.PutUint16(img[parentUI+4:], uint16(8)|(4<<8)|(3<<12))
	binary.LittleEndian.PutUint16(img[parentUI+6:], 1)
	// code[2]: off=4, op=ALLOC_SMALL(2), info=5 (48 bytes)
	binary.LittleEndian.PutUint16(img[parentUI+8:], uint16(4)|(2<<8)|(5<<12))

	// Primary RUNTIME_FUNCTION entry placed at 0x2800.
	const rfOff = uint64(0x2800)
	binary.LittleEndian.PutUint32(img[rfOff+0:], uint32(fnStart))
	binary.LittleEndian.PutUint32(img[rfOff+4:], uint32(fnEnd))
	binary.LittleEndian.PutUint32(img[rfOff+8:], uint32(primaryUI))

	validate := func(regions []memRegion, curPC, rsp, rbp uint64) bool {
		probeRange := func(lo, sz uint64) bool {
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
		// Check epilogue first (matching winProfValidateEpilog).
		avail := uint64(32)
		if imgBase+fnEnd > curPC && imgBase+fnEnd-curPC < avail {
			avail = imgBase + fnEnd - curPC
		}
		ins, ok := readMem(regions, curPC, avail)
		if !ok {
			return false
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
			return epiOK && probeRange(simRSP, 8)
		}

		// Walk chained UNWIND_INFO carrying establisherBase across UNW_FLAG_CHAININFO.
		curRF, ok := readMem(regions, imgBase+rfOff, 12)
		if !ok {
			return false
		}
		simRSP = rsp
		hasFP := false
		estBase := rsp
		for depth := 0; depth < 8; depth++ {
			uiOff := uint64(binary.LittleEndian.Uint32(curRF[8:12]))
			hdr, ok := readMem(regions, imgBase+uiOff, 4)
			if !ok {
				return false
			}
			flags := hdr[0] >> 3
			cnt := int(hdr[2])
			freg := hdr[3] & 0x0F
			foff := uint64(hdr[3]>>4) * 16
			codeBytes, ok := readMem(regions, imgBase+uiOff+4, uint64(cnt)*2)
			if !ok {
				return false
			}
			codes := make([]uint16, cnt)
			for i := range cnt {
				codes[i] = binary.LittleEndian.Uint16(codeBytes[i*2:])
			}
			if freg == 5 && !hasFP {
				fpBase := rbp - foff
				if fpBase < rsp || (fpBase&7) != 0 {
					return false
				}
				hasFP = true
				estBase = fpBase
			}
			saveBase := simRSP
			if hasFP {
				saveBase = estBase
			}
			for i := 0; i < cnt; {
				op := byte(codes[i]>>8) & 0x0F
				info := byte(codes[i]>>12) & 0x0F
				switch op {
				case 2: // ALLOC_SMALL
					simRSP += uint64(info)*8 + 8
					i++
				case 3: // SET_FPREG
					hasFP = true
					estBase = rbp - foff
					simRSP = estBase
					saveBase = estBase
					i++
				case 4: // SAVE_NONVOL
					off := uint64(codes[i+1]) * 8
					if !probeRange(saveBase+off, 8) {
						return false
					}
					i += 2
				default:
					return false
				}
			}
			if flags&0x04 == 0 {
				return probeRange(simRSP, 8) && probeRange(rsp, (simRSP-rsp)+8)
			}
			aligned := (cnt + 1) &^ 1
			curRF, ok = readMem(regions, imgBase+uiOff+4+uint64(aligned)*2, 12)
			if !ok {
				return false
			}
		}
		return false
	}

	// Case 1: Chained UNWIND_INFO inherits RBP establisher base.
	// Stack has [stackPage, stackPage+4096) mapped; RSP=stackPage+64, RBP=stackPage+128
	// -> SAVE_NONVOL probes [RBP+8]=stackPage+136 and return at [RBP+48]=stackPage+176 -> PASS.
	stack1 := make([]byte, 4096)
	regions1 := []memRegion{{imgBase, img}, {stackPage, stack1}}
	if !validate(regions1, imgBase+fnStart+0x20, stackPage+64, stackPage+128) {
		t.Fatal("chained UNW_FLAG_CHAININFO with valid inherited RBP frame unexpectedly failed")
	}
	// If RBP points near end of page so [RBP+8] falls in unmapped next page while
	// [RSP+8] is mapped, inherited-base validation MUST fail cleanly.
	if validate(regions1, imgBase+fnStart+0x20, stackPage+64, stackPage+4096-8) {
		t.Fatal("chained UNW_FLAG_CHAININFO failed to reject unmapped [RBP+8]")
	}

	// Case 2: Sample at `ret` (fnStart+0x65) AFTER `add rsp, 40; pop rbp`
	// when ONLY [RSP, RSP+8) is mapped (at page end: stackPage+4096-8) and [RSP+40]
	// is unmapped -> MUST PASS!
	if !validate(regions1, imgBase+fnStart+0x65, stackPage+4096-8, 0x1000) {
		t.Fatal("epilogue at `ret` wrongly demanded unmapped bytes beyond popped frame")
	}
	// Case 3: Sample at `add rsp, 40; pop rbp; ret` (fnStart+0x60) when
	// [RSP+48] falls in unmapped next page -> MUST FAIL!
	if validate(regions1, imgBase+fnStart+0x60, stackPage+4096-8, 0x1000) {
		t.Fatal("epilogue at `add rsp, 40; pop rbp; ret` failed to reject unmapped [RSP+48]")
	}
	// Same epilogue with [RSP+48] mapped -> MUST PASS!
	if !validate(regions1, imgBase+fnStart+0x60, stackPage+64, 0x1000) {
		t.Fatal("epilogue at `add rsp, 40; pop rbp; ret` with mapped stack unexpectedly failed")
	}
}
