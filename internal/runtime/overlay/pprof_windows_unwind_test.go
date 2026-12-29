package overlay_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/runtime/overlay"
)

// TestWindowsPprofUnwindFrameChainAndEpilog verifies both:
//  1. The compiled windows/amd64 runtime overlay emits winProfValidateEpilog,
//     winProfTargetIsTailCall, and winProfValidateUnwindFrame with guarded
//     ReadProcessMemory probes.
//  2. The REAL production _files/runtime/pprof_unwind_windows_amd64.go source
//     passes host-executed unit tests for UNW_FLAG_CHAININFO consistency,
//     inherited FP establisher base, metadata-before-epilogue ordering,
//     frameReg-gated lea/mov rsp, v2 UWOP_EPILOG, chained-fragment vs tail-call
//     jumps, and REX.W/register indirect tail calls.
func TestWindowsPprofUnwindFrameChainAndEpilog(t *testing.T) {
	spec := resolveSpec(t, "windows", "amd64")
	cgu := compileNonFreestandingRuntimeCGU(t, spec)
	for _, sym := range []string{
		"runtime.winProfValidateEpilog",
		"runtime.winProfClassifyJumpTarget",
		"runtime.winProfValidateUnwindFrame",
		"runtime.winProfUnwindContext",
	} {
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
		} else if !slices.Contains(calls, "runtime.winProfValidateRange") && !slices.Contains(calls, "runtime.winProfReadBytes") && !slices.Contains(calls, "ReadProcessMemory") {
			t.Fatalf("%s missing guarded memory probe calls: %v", sym, calls)
		}
	}

	prodSrcBytes, err := os.ReadFile(filepath.Join("_files", "runtime", "pprof_unwind_windows_amd64.go"))
	if err != nil {
		t.Fatalf("read production unwind source: %v", err)
	}
	prodSrcLF := stripGoBuildAndNoSplit(string(prodSrcBytes))
	prodSrcCRLF := stripGoBuildAndNoSplit(strings.ReplaceAll(strings.ReplaceAll(string(prodSrcBytes), "\r\n", "\n"), "\n", "\r\n"))
	if prodSrcLF != prodSrcCRLF {
		t.Fatal("stripGoBuildAndNoSplit must normalize CRLF and LF identically")
	}
	if strings.Contains(prodSrcLF, "//go:build") || strings.Contains(prodSrcLF, "//go:nosplit") {
		t.Fatal("stripGoBuildAndNoSplit left build or nosplit directive behind")
	}
	prodSrc := prodSrcLF

	tmpDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module winunwindtest\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "pprof_unwind_prod.go"), []byte(prodSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "unwind_real_test.go"), []byte(winProfRealUnwindHarnessSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", ".")
	cmd.Dir = tmpDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real production pprof_unwind_windows_amd64.go tests failed: %v\n%s", err, out)
	}
}

func stripGoBuildAndNoSplit(src string) string {
	norm := strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(norm, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "//go:build") || strings.HasPrefix(trim, "// +build") || trim == "//go:nosplit" {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

const winProfRealUnwindHarnessSrc = `package runtime

import (
	"encoding/binary"
	"slices"
	"testing"
	"unsafe"
)

const winProfMaxFPStride = uintptr(1 << 20)

type winRuntimeFunction struct {
	beginAddress uint32
	endAddress   uint32
	unwindData   uint32
}

type winContext struct {
	rax uint64
	rcx uint64
	rdx uint64
	rbx uint64
	rsp uint64
	rbp uint64
	rsi uint64
	rdi uint64
	r8  uint64
	r9  uint64
	r10 uint64
	r11 uint64
	r12 uint64
	r13 uint64
	r14 uint64
	r15 uint64
	rip uint64
}

type mockMemRegion struct {
	lo   uintptr
	data []byte
}

type mockFnEntry struct {
	begin uintptr
	end   uintptr
	rf    *winRuntimeFunction
}

var (
	mockRegions []mockMemRegion
	mockImageLo uintptr
	mockFns     []mockFnEntry
	mockProbed  []uintptr
)

func winProfReadBytes(_ uintptr, addr uintptr, dst unsafe.Pointer, size uintptr) bool {
	if addr == 0 || dst == nil || size == 0 {
		return false
	}
	for _, r := range mockRegions {
		if addr >= r.lo && addr+size >= addr && addr+size <= r.lo+uintptr(len(r.data)) {
			off := addr - r.lo
			copy(unsafe.Slice((*byte)(dst), size), r.data[off:off+size])
			return true
		}
	}
	return false
}

func winProfValidateRange(proc, lo, size uintptr) bool {
	mockProbed = append(mockProbed, lo)
	if lo == 0 || size == 0 || size > winProfMaxFPStride {
		return false
	}
	hi := lo + size
	if hi <= lo {
		return false
	}
	var b byte
	addr := lo
	for {
		if !winProfReadBytes(proc, addr, unsafe.Pointer(&b), 1) {
			return false
		}
		next := (addr &^ uintptr(4095)) + 4096
		if next <= addr || next >= hi {
			break
		}
		addr = next
	}
	return winProfReadBytes(proc, hi-1, unsafe.Pointer(&b), 1)
}

func winProfLookupFn(pc uintptr, imageBase *uintptr) *winRuntimeFunction {
	for _, e := range mockFns {
		if pc >= e.begin && pc < e.end {
			*imageBase = mockImageLo
			return e.rf
		}
	}
	return nil
}

func putRF(img []byte, off, begin, end, udata uint32) *winRuntimeFunction {
	binary.LittleEndian.PutUint32(img[off+0:], begin)
	binary.LittleEndian.PutUint32(img[off+4:], end)
	binary.LittleEndian.PutUint32(img[off+8:], udata)
	return (*winRuntimeFunction)(unsafe.Pointer(&img[off]))
}

func TestRealProductionWinProfValidateUnwindFrame(t *testing.T) {
	img := make([]byte, 0x6000)
	imgBase := uintptr(unsafe.Pointer(&img[0]))
	mockImageLo = imgBase

	const (
		// Primary function (FrameRegister=RBP, FrameOffset=0, AllocLarge 0x200 + PUSH RBP + SET_FPREG)
		primStart = uint32(0x1000)
		primEnd   = uint32(0x10c0)
		primUI    = uint32(0x3000)
		primRFOff = uint32(0x4000)

		// Consistent chained child (FrameRegister=RBP, FrameOffset=0, SAVE_NONVOL rbx @ 80)
		childStart = uint32(0x1200)
		childEnd   = uint32(0x1280)
		childUI    = uint32(0x3100)
		childRFOff = uint32(0x4020)

		// Inconsistent chained child (FrameRegister=0 -> MUST BE REJECTED)
		badChildStart = uint32(0x1300)
		badChildEnd   = uint32(0x1340)
		badChildUI    = uint32(0x3200)
		badChildRFOff = uint32(0x4040)

		// Inconsistent chained child (FrameRegister=RBP, FrameOffset=16 != 0 -> MUST BE REJECTED)
		badOffStart = uint32(0x1380)
		badOffEnd   = uint32(0x13c0)
		badOffUI    = uint32(0x3280)
		badOffRFOff = uint32(0x4060)

		// Unrelated target function for genuine tail calls
		otherStart = uint32(0x1500)
		otherEnd   = uint32(0x1540)
		otherUI    = uint32(0x3300)
		otherRFOff = uint32(0x4080)

		// Non-FP function (FrameRegister=0, AllocLarge 0x200)
		noFPStart = uint32(0x1600)
		noFPEnd   = uint32(0x1680)
		noFPUI    = uint32(0x3400)
		noFPRFOff = uint32(0x40a0)

		// Invalid UNWIND_INFO version=3 at ret
		badVerStart = uint32(0x1700)
		badVerEnd   = uint32(0x1720)
		badVerUI    = uint32(0x3500)
		badVerRFOff = uint32(0x40c0)

		// v2 UNWIND_INFO with UWOP_EPILOG only at [v2End-6, v2End)
		v2Start = uint32(0x1800)
		v2End   = uint32(0x1860)
		v2UI    = uint32(0x3600)
		v2RFOff = uint32(0x40e0)

		// FrameReg=RBX function with SAVE_NONVOL @ RBX+0x80 to test mov rsp, rbx rejection vs lea rsp, [rbx+0]
		rbxFPStart = uint32(0x1900)
		rbxFPEnd   = uint32(0x1960)
		rbxFPUI    = uint32(0x3700)
		rbxFPRFOff = uint32(0x4100)

		// Jump target with unreadable/corrupt UNWIND_INFO (ver=3) -> winProfJumpUnknown
		badTgtStart = uint32(0x1a00)
		badTgtEnd   = uint32(0x1a40)
		badTgtUI    = uint32(0x3800)
		badTgtRFOff = uint32(0x4120)

		// v2 UNWIND_INFO with UWOP_EPILOG declaring add rsp, 0x200; jmp rax (FF E0)
		v2TailStart = uint32(0x1b00)
		v2TailEnd   = uint32(0x1b40)
		v2TailUI    = uint32(0x3900)
		v2TailRFOff = uint32(0x4140)

		// Dedicated v2 UNWIND_INFO with 40-byte UWOP_ALLOC_SMALL + exact 7-byte epilogue add rsp, 40; jmp r8 (41 FF E0)
		v2TailR8Start = uint32(0x1c00)
		v2TailR8End   = uint32(0x1c40)
		v2TailR8UI    = uint32(0x3a00)
		v2TailR8RFOff = uint32(0x4160)

		// v2 UNWIND_INFO with nonterminal UWOP_EPILOG (end=0, offFromEnd=0x20, size=7)
		v2NonTermStart = uint32(0x1d00)
		v2NonTermEnd   = uint32(0x1d40)
		v2NonTermUI    = uint32(0x3b00)
		v2NonTermRFOff = uint32(0x4180)
	)

	// Primary body + epilogues + jumps:
	img[primStart+0x20] = 0x90 // nop (body)
	// +0x30: jmp rel32 -> childStart (chained cold fragment of same primary)
	img[primStart+0x30] = 0xE9
	binary.LittleEndian.PutUint32(img[primStart+0x31:], uint32(int32(childStart)-int32(primStart+0x35)))
	// +0x40: jmp rel32 -> otherStart (real tail call to another function)
	img[primStart+0x40] = 0xE9
	binary.LittleEndian.PutUint32(img[primStart+0x41:], uint32(int32(otherStart)-int32(primStart+0x45)))
	// +0x48: jmp rel32 -> badTgtStart (target has corrupt UNWIND_INFO -> MUST stop sample!)
	img[primStart+0x48] = 0xE9
	binary.LittleEndian.PutUint32(img[primStart+0x49:], uint32(int32(badTgtStart)-int32(primStart+0x4d)))
	// +0x50: 48 FF E0 (REX.W jmp rax -> valid Win64 v1 tail call)
	copy(img[primStart+0x50:], []byte{0x48, 0xFF, 0xE0})
	// +0x58: FF E0 (bare jmp rax -> NOT a Win64 v1 tail call!)
	copy(img[primStart+0x58:], []byte{0xFF, 0xE0})
	// +0x60: 41 FF E0 (REX.B-only jmp r8 -> NOT a Win64 v1 tail call!)
	copy(img[primStart+0x60:], []byte{0x41, 0xFF, 0xE0})
	// +0x64: 49 FF E0 (REX.WB jmp r8 -> valid Win64 v1 tail call)
	copy(img[primStart+0x64:], []byte{0x49, 0xFF, 0xE0})
	// +0x68: 48 FF 25 00 00 00 00 (REX.W jmp [rip+0] -> valid Win64 v1 tail call)
	copy(img[primStart+0x68:], []byte{0x48, 0xFF, 0x25, 0x00, 0x00, 0x00, 0x00})
	// +0x70: FF 25 00 00 00 00 (jmp [rip+0] -> valid IAT tail call)
	copy(img[primStart+0x70:], []byte{0xFF, 0x25, 0x00, 0x00, 0x00, 0x00})
	// +0x80: lea rsp, [rbp+0]; pop rbp; ret (valid for FrameReg=5)
	copy(img[primStart+0x80:], []byte{0x48, 0x8D, 0x65, 0x00, 0x5D, 0xC3})
	// +0x90: lea rsp, [rbx+0]; pop rbp; ret (wrong reg rbx != rbp)
	copy(img[primStart+0x90:], []byte{0x48, 0x8D, 0x63, 0x00, 0x5D, 0xC3})
	// +0xa0: add rsp, 40; pop rbp; ret
	copy(img[primStart+0xa0:], []byte{0x48, 0x83, 0xC4, 0x28, 0x5D, 0xC3})

	// Primary UNWIND_INFO: ver=1, flags=0, prologSize=0x10, count=4, FrameReg=5(RBP), FrameOff=0
	img[primUI+0] = 0x01
	img[primUI+1] = 0x10
	img[primUI+2] = 4
	img[primUI+3] = 0x05
	binary.LittleEndian.PutUint16(img[primUI+4:], uint16(12)|(1<<8)|(0<<12)) // ALLOC_LARGE (64*8=0x200)
	binary.LittleEndian.PutUint16(img[primUI+6:], 64)
	binary.LittleEndian.PutUint16(img[primUI+8:], uint16(8)|(3<<8))           // SET_FPREG
	binary.LittleEndian.PutUint16(img[primUI+10:], uint16(4)|(0<<8)|(5<<12))  // PUSH_NONVOL rbp

	// Consistent child UNWIND_INFO: ver=1, flags=CHAININFO(4), FrameReg=5(RBP), FrameOff=0
	img[childStart+0x20] = 0x90
	img[childUI+0] = 0x21
	img[childUI+1] = 0x08
	img[childUI+2] = 2
	img[childUI+3] = 0x05
	binary.LittleEndian.PutUint16(img[childUI+4:], uint16(4)|(4<<8)|(3<<12)) // SAVE_NONVOL rbx @ 10*8=80
	binary.LittleEndian.PutUint16(img[childUI+6:], 10)
	binary.LittleEndian.PutUint32(img[childUI+8:], primStart)
	binary.LittleEndian.PutUint32(img[childUI+12:], primEnd)
	binary.LittleEndian.PutUint32(img[childUI+16:], primUI)

	// Inconsistent child UNWIND_INFO: FrameReg=0 chained to FrameReg=5 primary
	img[badChildStart+0x20] = 0x90
	img[badChildUI+0] = 0x21
	img[badChildUI+1] = 0x08
	img[badChildUI+2] = 2
	img[badChildUI+3] = 0x00
	binary.LittleEndian.PutUint16(img[badChildUI+4:], uint16(4)|(4<<8)|(3<<12))
	binary.LittleEndian.PutUint16(img[badChildUI+6:], 10)
	binary.LittleEndian.PutUint32(img[badChildUI+8:], primStart)
	binary.LittleEndian.PutUint32(img[badChildUI+12:], primEnd)
	binary.LittleEndian.PutUint32(img[badChildUI+16:], primUI)

	// Inconsistent child UNWIND_INFO: FrameReg=5, FrameOff=16 chained to FrameOff=0 primary
	img[badOffStart+0x20] = 0x90
	img[badOffUI+0] = 0x21
	img[badOffUI+1] = 0x08
	img[badOffUI+2] = 2
	img[badOffUI+3] = 0x15
	binary.LittleEndian.PutUint16(img[badOffUI+4:], uint16(4)|(4<<8)|(3<<12))
	binary.LittleEndian.PutUint16(img[badOffUI+6:], 10)
	binary.LittleEndian.PutUint32(img[badOffUI+8:], primStart)
	binary.LittleEndian.PutUint32(img[badOffUI+12:], primEnd)
	binary.LittleEndian.PutUint32(img[badOffUI+16:], primUI)

	// Unrelated target function UNWIND_INFO
	img[otherUI+0] = 0x01
	img[otherUI+1] = 0x04
	img[otherUI+2] = 1
	img[otherUI+3] = 0x00
	binary.LittleEndian.PutUint16(img[otherUI+4:], uint16(4)|(2<<8)|(4<<12)) // ALLOC_SMALL 40

	// Non-FP function with lea rsp, [rbp+0]; pop rbp; ret (must NOT match epilogue since FrameReg=0)
	copy(img[noFPStart+0x20:], []byte{0x48, 0x8D, 0x65, 0x00, 0x5D, 0xC3})
	img[noFPUI+0] = 0x01
	img[noFPUI+1] = 0x08
	img[noFPUI+2] = 2
	img[noFPUI+3] = 0x00
	binary.LittleEndian.PutUint16(img[noFPUI+4:], uint16(4)|(1<<8)|(0<<12)) // ALLOC_LARGE 0x200
	binary.LittleEndian.PutUint16(img[noFPUI+6:], 64)

	// Invalid UNWIND_INFO version=3 at ret (metadata MUST fail before epilogue fast path)
	img[badVerStart+0x10] = 0xC3
	img[badVerUI+0] = 0x03 // version 3 (invalid)
	img[badVerUI+1] = 0x00
	img[badVerUI+2] = 0
	img[badVerUI+3] = 0

	// v2 UNWIND_INFO with UWOP_EPILOG declaring ONLY [v2End-6, v2End)
	img[v2Start+0x20] = 0xC3 // bare ret OUTSIDE declared v2 epilogue
	copy(img[v2End-6:], []byte{0x48, 0x83, 0xC4, 0x28, 0x5D, 0xC3})
	img[v2UI+0] = 0x02 // ver=2
	img[v2UI+1] = 0x08
	img[v2UI+2] = 3 // 1 UWOP_EPILOG + 2 ALLOC_LARGE
	img[v2UI+3] = 0x00
	binary.LittleEndian.PutUint16(img[v2UI+4:], uint16(6)|(6<<8)|(1<<12))   // UWOP_EPILOG size=6, end=1
	binary.LittleEndian.PutUint16(img[v2UI+6:], uint16(4)|(1<<8)|(0<<12))   // ALLOC_LARGE 0x200
	binary.LittleEndian.PutUint16(img[v2UI+8:], 64)

	// FrameReg=RBX function: +0x20 has mov rsp, rbx; pop rbx; ret (MUST NOT match v1 epilogue!),
	// +0x30 has lea rsp, [rbx+0]; pop rbx; ret (MUST match v1 epilogue!).
	copy(img[rbxFPStart+0x20:], []byte{0x48, 0x89, 0xDC, 0x5B, 0xC3})
	copy(img[rbxFPStart+0x30:], []byte{0x48, 0x8D, 0x63, 0x00, 0x5B, 0xC3})
	img[rbxFPUI+0] = 0x01
	img[rbxFPUI+1] = 0x10
	img[rbxFPUI+2] = 4
	img[rbxFPUI+3] = 0x03 // FrameReg=3(RBX), FrameOff=0
	binary.LittleEndian.PutUint16(img[rbxFPUI+4:], uint16(12)|(4<<8)|(7<<12)) // SAVE_NONVOL rdi @ 16*8=0x80
	binary.LittleEndian.PutUint16(img[rbxFPUI+6:], 16)
	binary.LittleEndian.PutUint16(img[rbxFPUI+8:], uint16(8)|(3<<8))          // SET_FPREG
	binary.LittleEndian.PutUint16(img[rbxFPUI+10:], uint16(4)|(0<<8)|(3<<12)) // PUSH_NONVOL rbx

	// Corrupt jump target UNWIND_INFO (ver=3)
	img[badTgtUI+0] = 0x03

	// v2 UNWIND_INFO with declared 9-byte UWOP_EPILOG matching ALLOC_LARGE 0x200:
	// [v2TailEnd-9, v2TailEnd): add rsp, 0x200 (48 81 C4 00 02 00 00); jmp rax (FF E0)
	copy(img[v2TailEnd-9:], []byte{0x48, 0x81, 0xC4, 0x00, 0x02, 0x00, 0x00, 0xFF, 0xE0})
	img[v2TailUI+0] = 0x02 // ver=2
	img[v2TailUI+1] = 0x08
	img[v2TailUI+2] = 3 // 1 UWOP_EPILOG + 2 ALLOC_LARGE
	img[v2TailUI+3] = 0x00
	binary.LittleEndian.PutUint16(img[v2TailUI+4:], uint16(9)|(6<<8)|(1<<12)) // UWOP_EPILOG size=9, end=1
	binary.LittleEndian.PutUint16(img[v2TailUI+6:], uint16(4)|(1<<8)|(0<<12)) // ALLOC_LARGE 0x200
	binary.LittleEndian.PutUint16(img[v2TailUI+8:], 64)

	// Dedicated v2 UNWIND_INFO with 40-byte ALLOC_SMALL and exact 7-byte epilogue:
	// [v2TailR8End-7, v2TailR8End): add rsp, 40 (48 83 C4 28); jmp r8 (41 FF E0)
	copy(img[v2TailR8End-7:], []byte{0x48, 0x83, 0xC4, 0x28, 0x41, 0xFF, 0xE0})
	img[v2TailR8UI+0] = 0x02 // ver=2
	img[v2TailR8UI+1] = 0x04
	img[v2TailR8UI+2] = 2 // 1 UWOP_EPILOG + 1 ALLOC_SMALL
	img[v2TailR8UI+3] = 0x00
	binary.LittleEndian.PutUint16(img[v2TailR8UI+4:], uint16(7)|(6<<8)|(1<<12)) // UWOP_EPILOG size=7, end=1
	binary.LittleEndian.PutUint16(img[v2TailR8UI+6:], uint16(4)|(2<<8)|(4<<12)) // ALLOC_SMALL (4*8+8 = 40)

	// Dedicated v2 UNWIND_INFO with nonterminal UWOP_EPILOG (end=0, offFromEnd=0x20, size=7):
	// [v2NonTermEnd-0x20, v2NonTermEnd-0x20+7): add rsp, 40 (48 83 C4 28); jmp r8 (41 FF E0)
	// Also place 41 FF E0 at [v2NonTermEnd-3, v2NonTermEnd) to verify end=0 does NOT accept function end.
	copy(img[v2NonTermEnd-0x20:], []byte{0x48, 0x83, 0xC4, 0x28, 0x41, 0xFF, 0xE0})
	copy(img[v2NonTermEnd-3:], []byte{0x41, 0xFF, 0xE0})
	img[v2NonTermUI+0] = 0x02 // ver=2
	img[v2NonTermUI+1] = 0x04
	img[v2NonTermUI+2] = 3 // 2 UWOP_EPILOG + 1 ALLOC_SMALL
	img[v2NonTermUI+3] = 0x00
	binary.LittleEndian.PutUint16(img[v2NonTermUI+4:], uint16(7)|(6<<8)|(0<<12))    // UWOP_EPILOG size=7, end=0
	binary.LittleEndian.PutUint16(img[v2NonTermUI+6:], uint16(0x20)|(6<<8)|(0<<12)) // UWOP_EPILOG offFromEnd=0x20
	binary.LittleEndian.PutUint16(img[v2NonTermUI+8:], uint16(4)|(2<<8)|(4<<12))    // ALLOC_SMALL 40

	primRF := putRF(img, primRFOff, primStart, primEnd, primUI)
	childRF := putRF(img, childRFOff, childStart, childEnd, childUI)
	badChildRF := putRF(img, badChildRFOff, badChildStart, badChildEnd, badChildUI)
	badOffRF := putRF(img, badOffRFOff, badOffStart, badOffEnd, badOffUI)
	otherRF := putRF(img, otherRFOff, otherStart, otherEnd, otherUI)
	noFPRF := putRF(img, noFPRFOff, noFPStart, noFPEnd, noFPUI)
	badVerRF := putRF(img, badVerRFOff, badVerStart, badVerEnd, badVerUI)
	v2RF := putRF(img, v2RFOff, v2Start, v2End, v2UI)
	rbxFPRF := putRF(img, rbxFPRFOff, rbxFPStart, rbxFPEnd, rbxFPUI)
	badTgtRF := putRF(img, badTgtRFOff, badTgtStart, badTgtEnd, badTgtUI)
	v2TailRF := putRF(img, v2TailRFOff, v2TailStart, v2TailEnd, v2TailUI)
	v2TailR8RF := putRF(img, v2TailR8RFOff, v2TailR8Start, v2TailR8End, v2TailR8UI)
	v2NonTermRF := putRF(img, v2NonTermRFOff, v2NonTermStart, v2NonTermEnd, v2NonTermUI)

	mockFns = []mockFnEntry{
		{imgBase + uintptr(primStart), imgBase + uintptr(primEnd), primRF},
		{imgBase + uintptr(childStart), imgBase + uintptr(childEnd), childRF},
		{imgBase + uintptr(badChildStart), imgBase + uintptr(badChildEnd), badChildRF},
		{imgBase + uintptr(badOffStart), imgBase + uintptr(badOffEnd), badOffRF},
		{imgBase + uintptr(otherStart), imgBase + uintptr(otherEnd), otherRF},
		{imgBase + uintptr(noFPStart), imgBase + uintptr(noFPEnd), noFPRF},
		{imgBase + uintptr(badVerStart), imgBase + uintptr(badVerEnd), badVerRF},
		{imgBase + uintptr(v2Start), imgBase + uintptr(v2End), v2RF},
		{imgBase + uintptr(rbxFPStart), imgBase + uintptr(rbxFPEnd), rbxFPRF},
		{imgBase + uintptr(badTgtStart), imgBase + uintptr(badTgtEnd), badTgtRF},
		{imgBase + uintptr(v2TailStart), imgBase + uintptr(v2TailEnd), v2TailRF},
		{imgBase + uintptr(v2TailR8Start), imgBase + uintptr(v2TailR8End), v2TailR8RF},
		{imgBase + uintptr(v2NonTermStart), imgBase + uintptr(v2NonTermEnd), v2NonTermRF},
	}

	run := func(regions []mockMemRegion, pc uintptr, rf *winRuntimeFunction, ctx winContext) (bool, []uintptr) {
		mockRegions = append([]mockMemRegion{{lo: imgBase, data: img}}, regions...)
		mockProbed = nil
		ok := winProfValidateUnwindFrame(1, imgBase, pc, rf, &ctx)
		out := append([]uintptr(nil), mockProbed...)
		return ok, out
	}

	// 1. Consistent UNW_FLAG_CHAININFO: child SAVE_NONVOL rbx@80 MUST probe RBP+80 (0x8090), NOT RSP+80 (0x8050).
	ctxChain := winContext{rsp: 0x8000, rbp: 0x8040}
	if ok, probed := run([]mockMemRegion{{0x8000, make([]byte, 0x80)}}, imgBase+uintptr(childStart+0x20), childRF, ctxChain); ok {
		t.Fatalf("consistent chain failed to reject unmapped RBP+80 (0x8090); probed=%#x", probed)
	} else if !slices.Contains(probed, 0x8090) || slices.Contains(probed, 0x8050) {
		t.Fatalf("consistent chain probed %#x, want 0x8090 and NOT 0x8050", probed)
	}
	if ok, probed := run([]mockMemRegion{{0x8000, make([]byte, 0x50)}, {0x8090, make([]byte, 0x10)}}, imgBase+uintptr(childStart+0x20), childRF, ctxChain); !ok {
		t.Fatalf("consistent chain rejected valid RBP+80 (0x8090); probed=%#x", probed)
	} else if !slices.Contains(probed, 0x8090) || slices.Contains(probed, 0x8050) {
		t.Fatalf("consistent chain probed %#x, want 0x8090 and NOT 0x8050", probed)
	}

	// 2. Inconsistent UNW_FLAG_CHAININFO (child FrameReg=0 or mismatched FrameOff) MUST BE REJECTED.
	fullStack := []mockMemRegion{{0x8000, make([]byte, 0x400)}}
	if ok, _ := run(fullStack, imgBase+uintptr(badChildStart+0x20), badChildRF, ctxChain); ok {
		t.Fatal("inconsistent chain (child FrameReg=0, parent FrameReg=RBP) must be rejected")
	}
	if ok, _ := run(fullStack, imgBase+uintptr(badOffStart+0x20), badOffRF, ctxChain); ok {
		t.Fatal("inconsistent chain (child FrameOff=16, parent FrameOff=0) must be rejected")
	}

	// 3. Invalid UNWIND_INFO version MUST fail BEFORE epilogue fast path.
	tinyStack := []mockMemRegion{{0x70000000, make([]byte, 4096)}}
	ctxTop := winContext{rsp: 0x70000ff8, rbp: 0x1000}
	if ok, _ := run(tinyStack, imgBase+uintptr(badVerStart+0x10), badVerRF, ctxTop); ok {
		t.Fatal("invalid UNWIND_INFO version=3 must fail before epilogue fast path")
	}

	// 4. lea rsp, [reg+0] only accepted when FrameReg != 0 && reg == FrameReg.
	ctxFP := winContext{rsp: 0x70000fe0, rbp: 0x70000ff0, rbx: 0x70000ff0}
	if ok, _ := run(tinyStack, imgBase+uintptr(primStart+0x80), primRF, ctxFP); !ok {
		t.Fatal("lea rsp, [rbp+0]; pop rbp; ret with FrameReg=RBP must be accepted")
	}
	// With rbp unmapped (0x1000) and rbx mapped (0x70000ff0), lea rsp, [rbx+0]
	// would wrongly succeed if accepted as an epilogue; rejecting it falls back
	// to Pass 2 prologue unwinding which checks rbp and returns false.
	ctxBadReg := winContext{rsp: 0x70000fe0, rbp: 0x1000, rbx: 0x70000ff0}
	if ok, _ := run(tinyStack, imgBase+uintptr(primStart+0x90), primRF, ctxBadReg); ok {
		t.Fatal("lea rsp, [rbx+0]; pop rbp; ret with FrameReg=RBP must NOT be accepted as epilogue")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(noFPStart+0x20), noFPRF, ctxFP); ok {
		t.Fatal("lea rsp, [rbp+0]; pop rbp; ret with FrameReg=0 must NOT be accepted as epilogue")
	}

	// 4b. mov rsp, rbx; pop rbx; ret MUST NOT be accepted as Win64 v1 epilogue
	// (only lea rsp, [rbx+0]; pop rbx; ret is accepted). With [RBX, RBX+16)
	// mapped and [RBX+0x80] unmapped, lea takes the epilogue shortcut (-> true),
	// whereas mov falls back to Pass 2 prologue SAVE_NONVOL @ RBX+0x80 (-> false).
	ctxRBX := winContext{rsp: 0x70000fe0, rbx: 0x70000ff0}
	if ok, _ := run(tinyStack, imgBase+uintptr(rbxFPStart+0x30), rbxFPRF, ctxRBX); !ok {
		t.Fatal("lea rsp, [rbx+0]; pop rbx; ret with FrameReg=RBX must be accepted")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(rbxFPStart+0x20), rbxFPRF, ctxRBX); ok {
		t.Fatal("mov rsp, rbx; pop rbx; ret must NOT be accepted as Win64 v1 epilogue")
	}

	// 5. v2 UWOP_EPILOG: ret inside declared [v2End-6, v2End) passes; bare ret outside fails with tiny stack.
	if ok, _ := run(tinyStack, imgBase+uintptr(v2End-1), v2RF, ctxTop); !ok {
		t.Fatal("v2 UWOP_EPILOG ret inside declared epilogue must succeed")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(v2Start+0x20), v2RF, ctxTop); ok {
		t.Fatal("v2 bare ret outside declared UWOP_EPILOG must NOT take epilogue fast path")
	}
	// v2 declared UWOP_EPILOG accepts bare FF E0 (add rsp, 0x200; jmp rax) and
	// 41 FF E0 (add rsp, 40; jmp r8) without requiring v1 REX.W prefixes.
	if ok, _ := run(tinyStack, imgBase+uintptr(v2TailEnd-9), v2TailRF, winContext{rsp: 0x70000100}); !ok {
		t.Fatal("v2 declared UWOP_EPILOG add rsp, 0x200; jmp rax (FF E0) must be accepted")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(v2TailEnd-2), v2TailRF, ctxTop); !ok {
		t.Fatal("v2 declared UWOP_EPILOG at jmp rax (FF E0) with only [RSP, RSP+8) mapped must succeed")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(v2TailR8End-7), v2TailR8RF, winContext{rsp: 0x70000100}); !ok {
		t.Fatal("v2 declared UWOP_EPILOG add rsp, 40; jmp r8 (41 FF E0) must succeed")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(v2TailR8End-3), v2TailR8RF, ctxTop); !ok {
		t.Fatal("v2 declared UWOP_EPILOG at 41 FF E0 (jmp r8) with only [RSP, RSP+8) mapped must succeed")
	}
	// Nonterminal v2 UWOP_EPILOG (end=0, offFromEnd=0x20, size=7):
	if ok, _ := run(tinyStack, imgBase+uintptr(v2NonTermEnd-0x20), v2NonTermRF, winContext{rsp: 0x70000100}); !ok {
		t.Fatal("v2 nonterminal UWOP_EPILOG add rsp, 40; jmp r8 must succeed")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(v2NonTermEnd-0x20+4), v2NonTermRF, ctxTop); !ok {
		t.Fatal("v2 nonterminal UWOP_EPILOG at 41 FF E0 with only [RSP, RSP+8) mapped must succeed")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(v2NonTermEnd-3), v2NonTermRF, ctxTop); ok {
		t.Fatal("v2 nonterminal UWOP_EPILOG (end=0) must NOT treat function-end 41 FF E0 as epilogue")
	}

	// 6. Chained-fragment jmp rel32 vs genuine tail-call jmp rel32 vs unknown/corrupt target.
	if ok, _ := run(tinyStack, imgBase+uintptr(primStart+0x30), primRF, ctxTop); ok {
		t.Fatal("jmp rel32 to chained cold fragment of same primary must NOT be treated as tail call")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(primStart+0x40), primRF, ctxTop); !ok {
		t.Fatal("jmp rel32 to distinct function must be treated as valid tail-call epilogue")
	}
	// Even with a fully mapped stack (where Pass 2 body unwind WOULD succeed),
	// jumping to a target with corrupt/unreadable UNWIND_INFO MUST stop the sample.
	if ok, _ := run(fullStack, imgBase+uintptr(primStart+0x48), primRF, ctxChain); ok {
		t.Fatal("jmp rel32 to target with corrupt UNWIND_INFO must stop sample immediately (not fall back to Pass 2)")
	}

	// 7. Indirect tail-call encodings: REX.W-marked (48 FF E0, 49 FF E0, 48 FF 25)
	// and IAT (FF 25) are accepted; bare FF E0 and REX.B-only 41 FF E0 are rejected.
	for _, tc := range []struct {
		name string
		off  uint32
		want bool
	}{
		{"rex_w_jmp_rax", 0x50, true},
		{"bare_jmp_rax_rejected", 0x58, false},
		{"rex_b_only_jmp_r8_rejected", 0x60, false},
		{"rex_wb_jmp_r8", 0x64, true},
		{"rex_w_jmp_rip_ind", 0x68, true},
		{"iat_jmp_rip_ind", 0x70, true},
	} {
		if ok, _ := run(tinyStack, imgBase+uintptr(primStart+tc.off), primRF, ctxTop); ok != tc.want {
			t.Fatalf("indirect jump %s = %v, want %v", tc.name, ok, tc.want)
		}
	}

	// 8. Classic add rsp, 40; pop rbp; ret vs ret at page end.
	if ok, _ := run(tinyStack, imgBase+uintptr(primStart+0xa5), primRF, ctxTop); !ok {
		t.Fatal("epilogue at ret with mapped [RSP, RSP+8) must succeed even with caller RBP=0x1000")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(primStart+0xa0), primRF, ctxTop); ok {
		t.Fatal("epilogue at add rsp, 40; pop rbp; ret with unmapped [RSP+48] must fail")
	}
	if ok, _ := run(tinyStack, imgBase+uintptr(primStart+0xa0), primRF, winContext{rsp: 0x70000040, rbp: 0x1000}); !ok {
		t.Fatal("epilogue at add rsp, 40; pop rbp; ret with mapped stack must succeed")
	}
}
`

// TestWindowsPprofSamplerNoWriteBarrierOrAlloc verifies that the dedicated
// Win64 CPU profiler sampler thread (which runs with gTLS.m == nil) and its
// sample recorder never emit GC write barriers, Go heap allocations, or
// runtime mutex locks in the compiled windows/amd64 runtime CGU.
func TestWindowsPprofSamplerNoWriteBarrierOrAlloc(t *testing.T) {
	spec := resolveSpec(t, "windows", "amd64")
	idx := parseRuntimeOverlayAST(t, overlay.Config{Target: spec, GoMinor: 27, Freestanding: false})
	for _, fnName := range []string{"rtProfRecordSample", "osSignalNanotime"} {
		info := idx.byName[fnName]
		if info == nil || info.decl.Body == nil {
			t.Fatalf("windows/amd64 runtime overlay missing %s", fnName)
		}
		if !info.noSplit {
			t.Errorf("windows/amd64 %s (%s) must carry //go:nosplit", fnName, info.file)
		}
		if !info.noWBRec {
			t.Errorf("windows/amd64 %s (%s) must carry //go:nowritebarrierrec", fnName, info.file)
		}
	}

	art := getSharedRuntimeIR(t, spec, fullOpenWorldConfig(backend.OptO2), backend.OptO2)
	cgu := art.pipe.cgu
	ir := art.ir
	forbidden := map[string]bool{
		"runtime.gcWriteBarrier":            true,
		"runtime.gcWriteBarrierRange":       true,
		"__llgo.inline.gcWriteBarrier":      true,
		"__llgo.inline.gcWriteBarrierRange": true,
		"__llgo.pm.gcWriteBarrier":          true,
		"__llgo.pm.gcWriteBarrierRange":     true,
		"runtime.rtAtomicStorePtrWB":        true,
		"runtime.rtAtomicStoreRelaxedPtrWB": true,
		"runtime.gcAlloc":                   true,
		"runtime.gcAllocNoScan":             true,
		"runtime.gcAllocObject":             true,
		"runtime.gcAllocObjectSlow":         true,
		"runtime.rtAllocZeroed":             true,
		"(*runtime.rtMutex).lock":           true,
		"(*runtime.rtMutex).lockSlow":       true,
	}
	forbiddenLLVMSubstrs := []string{
		`@"runtime.gcWriteBarrier"(`,
		`@"runtime.gcWriteBarrierRange"(`,
		`@"__llgo.inline.gcWriteBarrier"(`,
		`@"__llgo.inline.gcWriteBarrierRange"(`,
		`@"__llgo.pm.gcWriteBarrier"(`,
		`@"__llgo.pm.gcWriteBarrierRange"(`,
		`@"runtime.rtAtomicStorePtrWB"(`,
		`@"runtime.rtAtomicStoreRelaxedPtrWB"(`,
		`@"runtime.gcAlloc"(`,
		`@"runtime.gcAllocNoScan"(`,
		`@"runtime.gcAllocObject"(`,
		`@"runtime.gcAllocObjectSlow"(`,
		`@"runtime.rtAllocZeroed"(`,
		`@"(*runtime.rtMutex).lock"(`,
		`@"(*runtime.rtMutex).lockSlow"(`,
	}
	for _, root := range []string{
		"runtime.winProfThreadEntry",
		"runtime.winProfUnwindContext",
		"runtime.rtProfRecordSample",
		"runtime.osSignalNanotime",
	} {
		if cgu.Func(root) == nil {
			t.Fatalf("windows/amd64 runtime CGU missing %s", root)
		}
		visited := map[string]bool{root: true}
		queue := []string{root}
		for head := 0; head < len(queue); head++ {
			cur := queue[head]
			fn := cgu.Func(cur)
			if fn == nil {
				continue
			}
			for _, callee := range collectLIRCalls(fn) {
				// Skip cold LIR bounds/divide trap stubs eliminated by LLVM O2.
				if strings.HasPrefix(callee, "runtime.panic") {
					continue
				}
				if forbidden[callee] {
					t.Errorf("windows/amd64 LIR %s transitively calls forbidden sampler helper %s (via %s)",
						root, callee, cur)
				}
				if !visited[callee] && cgu.Func(callee) != nil {
					visited[callee] = true
					queue = append(queue, callee)
				}
			}
		}
		body := extractLLVMFuncBody(ir, `@"`+root+`"`)
		if body == "" {
			t.Errorf("windows/amd64 missing post-O2 LLVM IR definition for %s", root)
			continue
		}
		for _, bad := range forbiddenLLVMSubstrs {
			if strings.Contains(body, bad) {
				t.Errorf("windows/amd64 LLVM IR %s calls forbidden sampler helper %s", root, bad)
			}
		}
	}
}
