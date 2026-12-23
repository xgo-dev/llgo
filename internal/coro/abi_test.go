package coro

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unsafe"

	"github.com/xgo-dev/llgo/internal/runtime/gc"
)

// TestCoroGCFrameHeaderABI verifies that Stage 5 coroutine frame generation and
// internal/runtime/gc root scanning agree byte-for-byte across all three LLGo
// target data models (ILP32, Wasm32 W32/J32 with 64-bit Go word storage & 32-bit
// physical addresses, and LP64/J64), on the host architecture's actual
// unsafe.Sizeof/Offsetof (including W32, J32, J64 memory64, and linux/386),
// and on PtrBitmap bit 0 marking the Child pointer root at word 0.
func TestCoroGCFrameHeaderABI(t *testing.T) {
	// 1. Verify host CoroFrameHeader matches HostCoroFrameABI() on 32-bit, W32/J32, J64, and 64-bit hosts.
	var hdr gc.CoroFrameHeader
	hostABI := gc.HostCoroFrameABI()
	wantWordSize := int64(unsafe.Sizeof(unsafe.Pointer(nil)))
	if hostABI.WordSize != wantWordSize || hostABI.AddrSize != expectedHostAddrSize {
		t.Fatalf("host ABI = %+v, want WordSize=%d AddrSize=%d", hostABI, wantWordSize, expectedHostAddrSize)
	}
	hostFL := NewFrameLayout(hostABI.WordSize, hostABI.AddrSize)
	if hostFL.ABI != hostABI {
		t.Fatalf("NewFrameLayout(host) ABI = %+v, want %+v", hostFL.ABI, hostABI)
	}
	if got := int64(unsafe.Sizeof(hdr)); got != hostABI.HeaderSize {
		t.Fatalf("sizeof(gc.CoroFrameHeader) = %d, want %d (wordSize=%d)", got, hostABI.HeaderSize, hostABI.WordSize)
	}
	if got := int64(unsafe.Offsetof(hdr.Child)); got != hostABI.ChildOffset {
		t.Fatalf("offsetof(Child) = %d, want %d", got, hostABI.ChildOffset)
	}
	if got := int64(unsafe.Offsetof(hdr.Resume)); got != hostABI.ResumeOffset {
		t.Fatalf("offsetof(Resume) = %d, want %d", got, hostABI.ResumeOffset)
	}
	if got := int64(unsafe.Offsetof(hdr.State)); got != hostABI.StateOffset {
		t.Fatalf("offsetof(State) = %d, want %d", got, hostABI.StateOffset)
	}
	if got := int64(unsafe.Offsetof(hdr.Flags)); got != hostABI.FlagsOffset {
		t.Fatalf("offsetof(Flags) = %d, want %d", got, hostABI.FlagsOffset)
	}

	// 2. Verify all three target data models explicitly:
	//    - 32bit_ilp32 (386, Cortex-M, riscv32): WordSize=4, AddrSize=4 -> 16B header, Resume@4, State@8, Flags@12
	//    - wasm32_w32_j32 (wasip1/wasm, js/wasm): WordSize=8, AddrSize=4 -> 24B header, Resume@8, State@16, Flags@20
	//    - 64bit_lp64_j64 (amd64, arm64, J64):    WordSize=8, AddrSize=8 -> 24B header, Resume@8, State@16, Flags@20
	cases := []struct {
		name         string
		wordSize     int64
		addrSize     int64
		headerSize   int64
		resumeOffset int64
		stateOffset  int64
		flagsOffset  int64
	}{
		{"32bit_ilp32", 4, 4, 16, 4, 8, 12},
		{"wasm32_w32_j32", 8, 4, 24, 8, 16, 20},
		{"64bit_lp64_j64", 8, 8, 24, 8, 16, 20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fl := NewFrameLayout(tc.wordSize, tc.addrSize)
			if fl.HeaderBytes != tc.headerSize || fl.Size != tc.headerSize || fl.Align != tc.wordSize {
				t.Fatalf("got HeaderBytes=%d Size=%d Align=%d, want %d/%d/%d",
					fl.HeaderBytes, fl.Size, fl.Align, tc.headerSize, tc.headerSize, tc.wordSize)
			}
			if fl.ABI.WordSize != tc.wordSize || fl.ABI.AddrSize != tc.addrSize {
				t.Fatalf("got WordSize=%d AddrSize=%d, want %d/%d",
					fl.ABI.WordSize, fl.ABI.AddrSize, tc.wordSize, tc.addrSize)
			}
			if fl.ABI.ChildOffset != 0 || fl.ABI.ResumeOffset != tc.resumeOffset ||
				fl.ABI.StateOffset != tc.stateOffset || fl.ABI.FlagsOffset != tc.flagsOffset {
				t.Fatalf("unexpected ABI offsets: %+v", fl.ABI)
			}
			if !fl.HasPointers() || fl.PtrData != tc.wordSize {
				t.Fatalf("PtrData = %d, want %d (Child ptr storage width)", fl.PtrData, tc.wordSize)
			}
			if len(fl.PtrBitmap) == 0 || !fl.HasPtrAtWord(0) {
				t.Fatalf("PtrBitmap %v must set bit 0 for Child pointer root", fl.PtrBitmap)
			}
			if fl.HasPtrAtWord(1) {
				t.Fatalf("PtrBitmap %v must NOT mark Resume word 1 as a GC pointer", fl.PtrBitmap)
			}
		})
	}
}

// TestHostCoroFrameABIBuildTagSelection verifies that Go build constraints select
// the exact physical-address width file for W32 (wasip1/wasm), J32 (js/wasm),
// J64 (js/wasm + llgo.wasm.emscripten.memory64), and ILP32 (linux/386).
func TestHostCoroFrameABIBuildTagSelection(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("go list unavailable inside wasm guest")
	}
	cases := []struct {
		name     string
		goos     string
		goarch   string
		tags     string
		wantFile string
		forbid   string
	}{
		{"w32_wasip1", "wasip1", "wasm", "", "abi_wasm.go", "abi_default.go"},
		{"j32_emscripten", "js", "wasm", "llgo.wasm.emscripten", "abi_wasm.go", "abi_default.go"},
		{"j64_memory64", "js", "wasm", "llgo.wasm.emscripten,llgo.wasm.emscripten.memory64", "abi_default.go", "abi_wasm.go"},
		{"ilp32_linux_386", "linux", "386", "", "abi_default.go", "abi_wasm.go"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"list", "-f", "{{range .GoFiles}}{{.}} {{end}}"}
			if tc.tags != "" {
				args = append(args, "-tags="+tc.tags)
			}
			args = append(args, "../runtime/gc")
			cmd := exec.Command("go", args...)
			cmd.Env = append(os.Environ(), "GOOS="+tc.goos, "GOARCH="+tc.goarch)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("go list %v failed: %v\n%s", args, err, out)
			}
			files := strings.Fields(string(out))
			if !slices.Contains(files, tc.wantFile) || slices.Contains(files, tc.forbid) {
				t.Fatalf("selected GoFiles=%v, want %q and not %q", files, tc.wantFile, tc.forbid)
			}
		})
	}
}
