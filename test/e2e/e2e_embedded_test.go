package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func clangSupportsTarget(clangPath, triple string) (bool, string) {
	probe := exec.Command(clangPath, "-x", "ir", "-target", triple, "-c", "-o", os.DevNull, "-")
	probe.Stdin = strings.NewReader(fmt.Sprintf("target triple = %q\ndefine void @f() { ret void }\n", triple))
	out, err := probe.CombinedOutput()
	if err != nil {
		return false, strings.TrimSpace(string(out))
	}
	return true, ""
}

func requireEmbeddedCrossTools(t *testing.T) (clangPath, lldPath string) {
	t.Helper()
	clangPath = requireClangAnyHost(t)
	// Verify clang supports at least one bare-metal target; individual subtests
	// also probe their specific triple so Apple Xcode Clang skips RISC-V cleanly
	// while still testing Thumb/AArch64.
	if ok, detail := clangSupportsTarget(clangPath, "thumbv6m-none-eabi"); !ok {
		t.Skipf("clang %s lacks bare-metal ARM targets (%s)", clangPath, detail)
	}
	lldPath, _ = exec.LookPath("ld.lld")
	return clangPath, lldPath
}

type embeddedTargetCase struct {
	name         string
	preset       string
	wantTriple   string
	wantWordSize int64
	targetABI    string
	wantELFClass byte // 1=ELF32, 2=ELF64
	wantELFArch  uint16
	linkerScript string
}

var embeddedTargetCases = []embeddedTargetCase{
	{
		name:         "cortex_m0_thumbv6m",
		preset:       "thumbv6m-none-eabi",
		wantTriple:   "thumbv6m-none-eabi",
		wantWordSize: 4,
		wantELFClass: 1,
		wantELFArch:  40, // EM_ARM
		linkerScript: `ENTRY(Reset_Handler)
MEMORY {
  FLASH (rx) : ORIGIN = 0x00000000, LENGTH = 256K
  RAM (rwx)  : ORIGIN = 0x20000000, LENGTH = 64K
}
SECTIONS {
  .isr_vector : { KEEP(*(.isr_vector)) } > FLASH
  .text : { *(.text*) } > FLASH
  .rodata : { *(.rodata*) } > FLASH
  .data : { *(.data*) } > RAM AT > FLASH
  .bss : {
    *(.bss*) *(COMMON)
    . = ALIGN(8);
    __heap_start = .;
  } > RAM
  __heap_end = ORIGIN(RAM) + LENGTH(RAM) - 0x1000;
  _estack = ORIGIN(RAM) + LENGTH(RAM);
}
`,
	},
	{
		name:         "cortex_m4f_thumbv7em",
		preset:       "thumbv7em-none-eabihf",
		wantTriple:   "thumbv7em-none-eabihf",
		wantWordSize: 4,
		wantELFClass: 1,
		wantELFArch:  40, // EM_ARM
		linkerScript: `ENTRY(Reset_Handler)
MEMORY {
  FLASH (rx) : ORIGIN = 0x08000000, LENGTH = 512K
  RAM (rwx)  : ORIGIN = 0x20000000, LENGTH = 128K
}
SECTIONS {
  .isr_vector : { KEEP(*(.isr_vector)) } > FLASH
  .text : { *(.text*) } > FLASH
  .rodata : { *(.rodata*) } > FLASH
  .data : { *(.data*) } > RAM AT > FLASH
  .bss : {
    *(.bss*) *(COMMON)
    . = ALIGN(8);
    __heap_start = .;
  } > RAM
  __heap_end = ORIGIN(RAM) + LENGTH(RAM) - 0x1000;
  _estack = ORIGIN(RAM) + LENGTH(RAM);
}
`,
	},
	{
		name:         "riscv32_none_elf",
		preset:       "riscv32-unknown-none-elf",
		wantTriple:   "riscv32-unknown-none-elf",
		wantWordSize: 4,
		targetABI:    "ilp32",
		wantELFClass: 1,
		wantELFArch:  243, // EM_RISCV
		linkerScript: `ENTRY(Reset_Handler)
MEMORY {
  FLASH (rx) : ORIGIN = 0x80000000, LENGTH = 256K
  RAM (rwx)  : ORIGIN = 0x80040000, LENGTH = 64K
}
SECTIONS {
  .isr_vector : { KEEP(*(.isr_vector)) } > FLASH
  .text : { *(.text*) } > FLASH
  .rodata : { *(.rodata*) } > FLASH
  .data : { *(.data*) } > RAM AT > FLASH
  .bss : {
    *(.bss*) *(COMMON)
    . = ALIGN(8);
    __heap_start = .;
  } > RAM
  __heap_end = ORIGIN(RAM) + LENGTH(RAM) - 0x1000;
  _estack = ORIGIN(RAM) + LENGTH(RAM);
}
`,
	},
	{
		name:         "aarch64_none_elf",
		preset:       "aarch64-unknown-none-elf",
		wantTriple:   "aarch64-unknown-none-elf",
		wantWordSize: 8,
		wantELFClass: 2,
		wantELFArch:  183, // EM_AARCH64
		linkerScript: `ENTRY(Reset_Handler)
MEMORY {
  RAM (rwx) : ORIGIN = 0x40000000, LENGTH = 256K
}
SECTIONS {
  .isr_vector : { KEEP(*(.isr_vector)) } > RAM
  .text : { *(.text*) } > RAM
  .rodata : { *(.rodata*) } > RAM
  .data : { *(.data*) } > RAM
  .bss : {
    *(.bss*) *(COMMON)
    . = ALIGN(16);
    __heap_start = .;
  } > RAM
  __heap_end = ORIGIN(RAM) + LENGTH(RAM) - 0x2000;
  _estack = ORIGIN(RAM) + LENGTH(RAM);
}
`,
	},
}

const embeddedBoardCSrc = `extern void Reset_Handler(void);
extern void Timer_IRQHandler(void);
extern unsigned char _estack;

__attribute__((weak)) void Default_IRQHandler(void) {
  *(volatile unsigned int *)0x40001000u = 0x5Au;
}

__attribute__((section(".isr_vector"), used))
void *const isr_vectors[4] = {
  &_estack,
  (void *)Reset_Handler,
  (void *)Default_IRQHandler,
  (void *)Timer_IRQHandler,
};

unsigned char mmio_load8(volatile unsigned char *p) { return *p; }
void mmio_store8(volatile unsigned char *p, unsigned char v) { *p = v; }
unsigned short mmio_load16(volatile unsigned short *p) { return *p; }
void mmio_store16(volatile unsigned short *p, unsigned short v) { *p = v; }
unsigned int mmio_load32(volatile unsigned int *p) { return *p; }
void mmio_store32(volatile unsigned int *p, unsigned int v) { *p = v; }
unsigned long long mmio_load64(volatile unsigned long long *p) { return *p; }
void mmio_store64(volatile unsigned long long *p, unsigned long long v) { *p = v; }
`

const embeddedFirmwareSrc = `package main

import "unsafe"

//go:linkname resetHandler C.Reset_Handler
func resetHandler() {
	main()
	for {
	}
}

//go:linkname timerIRQ C.Timer_IRQHandler
func timerIRQ() {
	v := mmioRead32(0x40001004)
	mmioWrite32(0x40001008, v+1)
}

//go:linkname volatileLoad32 C.mmio_load32
func volatileLoad32(addr *uint32) uint32

//go:linkname volatileStore32 C.mmio_store32
func volatileStore32(addr *uint32, val uint32)

//go:linkname volatileLoad8 C.mmio_load8
func volatileLoad8(addr *uint8) uint8

//go:linkname volatileStore8 C.mmio_store8
func volatileStore8(addr *uint8, val uint8)

//go:linkname volatileLoad16 C.mmio_load16
func volatileLoad16(addr *uint16) uint16

//go:linkname volatileStore16 C.mmio_store16
func volatileStore16(addr *uint16, val uint16)

//go:linkname volatileLoad64 C.mmio_load64
func volatileLoad64(addr *uint64) uint64

//go:linkname volatileStore64 C.mmio_store64
func volatileStore64(addr *uint64, val uint64)

var mmioStatus uint32

func mmioBlockOp(base uintptr, v uint32) uint32 {
	p := (*uint32)(unsafe.Pointer(base))
	volatileStore32(p, v)
	return volatileLoad32(p)
}

func mmioRead32(addr uintptr) uint32 {
	return volatileLoad32((*uint32)(unsafe.Pointer(addr)))
}

func mmioWrite32(addr uintptr, v uint32) {
	volatileStore32((*uint32)(unsafe.Pointer(addr)), v)
}

func touchAllMMIOWidths(base uintptr) uint64 {
	volatileStore8((*uint8)(unsafe.Pointer(base)), 0x11)
	b := uint64(volatileLoad8((*uint8)(unsafe.Pointer(base))))
	volatileStore16((*uint16)(unsafe.Pointer(base+2)), 0x2233)
	h := uint64(volatileLoad16((*uint16)(unsafe.Pointer(base+2))))
	volatileStore32((*uint32)(unsafe.Pointer(base+4)), 0x44556677)
	w := uint64(volatileLoad32((*uint32)(unsafe.Pointer(base+4))))
	volatileStore64((*uint64)(unsafe.Pointer(base+8)), 0x8899AABBCCDDEEFF)
	d := volatileLoad64((*uint64)(unsafe.Pointer(base+8)))
	mmioStatus = uint32(b + h + w)
	return d + uint64(mmioStatus)
}

//go:linkname boardWrite C.llgo_baremetal_write
func boardWrite(fd uintptr, p unsafe.Pointer, n int32) int32 {
	_ = fd
	for i := int32(0); i < n; i++ {
		volatileStore8((*uint8)(unsafe.Pointer(uintptr(0x4000C000))), *(*byte)(unsafe.Add(p, uintptr(i))))
	}
	return n
}

//go:linkname abiWidthProbe C.llgo_abi_width_probe
func abiWidthProbe(w int, p uintptr) uint32 {
	return uint32(unsafe.Sizeof(w))*256 + uint32(unsafe.Sizeof(p)) + uint32(w) + uint32(p)
}

func main() {
	buf := make([]uint32, 4)
	buf[0] = mmioBlockOp(0x40002000, 0x1234)
	buf[1] = uint32(touchAllMMIOWidths(0x40002010))
	mmioWrite32(0x40002020, buf[0]+buf[1]+abiWidthProbe(1, 2))
	println("boot")
}
`

func TestE2E_EmbeddedBareMetal_CrossObjectAndELFLink(t *testing.T) {
	t.Parallel()
	clangPath, lldPath := requireEmbeddedCrossTools(t)
	nmPath, _ := exec.LookPath("llvm-nm")
	readelfPath, _ := exec.LookPath("llvm-readelf")
	sizePath, _ := exec.LookPath("llvm-size")

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/fw\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", embeddedFirmwareSrc)
	writeTestFile(t, modDir, "board.c", embeddedBoardCSrc)

	forbiddenUndefs := []string{
		"__aeabi_read_tp",
		"malloc", "calloc", "realloc", "free",
		"mmap", "munmap", "mprotect",
		"pthread_", "dlopen", "dlsym",
		"printf", "puts", "fwrite", "fflush", "exit", "abort",
		"_NSGet", "dyld_", "kqueue", "epoll",
	}

	for _, tc := range embeddedTargetCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if ok, detail := clangSupportsTarget(clangPath, tc.wantTriple); !ok {
				if strings.Contains(detail, "No available targets are compatible with triple") ||
					strings.Contains(detail, "unknown target triple") {
					t.Skipf("host clang lacks backend for %s (%s)", tc.wantTriple, detail)
				}
				t.Fatalf("clang target probe for %s failed: %s", tc.wantTriple, detail)
			}

			ldPath := filepath.Join(t.TempDir(), "board.ld")
			if err := os.WriteFile(ldPath, []byte(tc.linkerScript), 0o644); err != nil {
				t.Fatalf("write linker script: %v", err)
			}

			opts := buildOpts{
				Dir:          modDir,
				Target:       tc.preset,
				LinkerScript: ldPath,
				Opt:          "-Os",
				GC:           "none",
				Coro:         "none",
			}

			// 1. Emit LLVM IR via `llgo ir` and compile to a real ELF object via clang.
			irDump := llgoIR(t, opts)
			ir := extractPackageIR(irDump, "example.com/fw")
			if ir == "" {
				ir = extractPackageIR(irDump, "main")
			}
			if ir == "" {
				t.Fatalf("missing main package IR for %s:\n%s", tc.preset, irDump)
			}
			if !strings.Contains(ir, fmt.Sprintf(`target triple = %q`, tc.wantTriple)) {
				t.Fatalf("LLVM IR missing triple %q", tc.wantTriple)
			}
			assertEmbeddedIRWidths(t, ir, tc.preset, tc.wantWordSize)
			for _, want := range []string{
				`@Reset_Handler()`,
				`@Timer_IRQHandler()`,
				`@llgo_baremetal_write(`,
				`@mmio_load8(`, `@mmio_store8(`,
				`@mmio_load16(`, `@mmio_store16(`,
				`@mmio_load32(`, `@mmio_store32(`,
				`@mmio_load64(`, `@mmio_store64(`,
			} {
				if !strings.Contains(ir, want) {
					t.Fatalf("LLVM IR for %s missing %q:\n%s", tc.preset, want, ir)
				}
			}
			if rtIR := extractPackageIR(irDump, "runtime"); rtIR != "" {
				if !strings.Contains(rtIR, `@__heap_start = extern_weak global i8`) {
					t.Fatalf("runtime LLVM IR missing extern_weak @__heap_start:\n%s", rtIR)
				}
				if !strings.Contains(rtIR, `weak i32 @llgo_baremetal_write(`) {
					t.Fatalf("runtime LLVM IR missing weak @llgo_baremetal_write:\n%s", rtIR)
				}
			}
			if strings.Contains(ir, "thread_local") {
				t.Fatalf("bare-metal LLVM IR must not emit thread_local:\n%s", ir)
			}

			objPath := filepath.Join(t.TempDir(), tc.name+".o")
			clangArgs := []string{
				"-x", "ir", "-Os", "-target", tc.wantTriple,
				"-Wno-override-module", "-ffunction-sections", "-fdata-sections", "-fno-PIC",
			}
			if tc.targetABI != "" {
				clangArgs = append(clangArgs, "-mabi="+tc.targetABI)
			}
			clangArgs = append(clangArgs, "-c", "-o", objPath, "-")
			clangCmd := exec.Command(clangPath, clangArgs...)
			clangCmd.Stdin = strings.NewReader(ir)
			if out, err := clangCmd.CombinedOutput(); err != nil {
				t.Fatalf("clang cross-object compile (%s) failed: %v\n%s", tc.wantTriple, err, out)
			}

			obj, err := os.ReadFile(objPath)
			if err != nil {
				t.Fatalf("read obj: %v", err)
			}
			if len(obj) < 20 || string(obj[:4]) != "\x7fELF" {
				t.Fatalf("expected valid ELF object from clang, got %d bytes", len(obj))
			}
			if obj[4] != tc.wantELFClass {
				t.Fatalf("ELF class = %d, want %d", obj[4], tc.wantELFClass)
			}
			eMachine := binary.LittleEndian.Uint16(obj[18:20])
			if eMachine != tc.wantELFArch {
				t.Fatalf("ELF e_machine = %d, want %d", eMachine, tc.wantELFArch)
			}

			if nmPath != "" {
				nmOut, err := exec.Command(nmPath, "-u", objPath).CombinedOutput()
				if err != nil {
					t.Fatalf("llvm-nm -u failed: %v\n%s", err, nmOut)
				}
				nmText := string(nmOut)
				for _, forbid := range forbiddenUndefs {
					if strings.Contains(nmText, forbid) {
						t.Fatalf("object %s contains forbidden undefined symbol %q:\n%s", tc.name, forbid, nmText)
					}
				}
			}

			// 2. Full native build + real ld.lld bare-metal ELF link with linker script!
			if lldPath == "" {
				t.Log("ld.lld not on PATH; skipping full ELF link check")
				return
			}
			elfPath := filepath.Join(t.TempDir(), tc.name+".elf")
			buildCfg := opts
			buildCfg.Output = elfPath
			llgoBuild(t, buildCfg)

			elfBytes, err := os.ReadFile(elfPath)
			if err != nil {
				t.Fatalf("read ELF %s: %v", elfPath, err)
			}
			if len(elfBytes) < 20 || string(elfBytes[:4]) != "\x7fELF" {
				t.Fatalf("linked output is not an ELF binary (%d bytes)", len(elfBytes))
			}

			if readelfPath != "" {
				reOut, err := exec.Command(readelfPath, "-S", elfPath).CombinedOutput()
				if err != nil {
					t.Fatalf("llvm-readelf -S %s failed: %v\n%s", elfPath, err, reOut)
				}
				if !strings.Contains(string(reOut), ".isr_vector") {
					t.Fatalf("linked ELF missing .isr_vector section:\n%s", reOut)
				}
			}
			// Audit linked ELF symbols: ZERO undefined symbols (all runtime + board hooks resolved!).
			if nmPath != "" {
				nmOut, err := exec.Command(nmPath, "-u", elfPath).CombinedOutput()
				if err != nil {
					t.Fatalf("llvm-nm -u %s: %v\n%s", elfPath, err, nmOut)
				}
				if undefs := strings.TrimSpace(string(nmOut)); undefs != "" {
					t.Fatalf("linked bare-metal ELF %s still has undefined symbols:\n%s", tc.name, undefs)
				}
				symOut, err := exec.Command(nmPath, elfPath).CombinedOutput()
				if err != nil {
					t.Fatalf("llvm-nm %s: %v\n%s", elfPath, err, symOut)
				}
				syms := string(symOut)
				for _, wantSym := range []string{"Reset_Handler", "Default_IRQHandler", "Timer_IRQHandler", "__heap_start", "__heap_end", "llgo_baremetal_write"} {
					if !strings.Contains(syms, wantSym) {
						t.Fatalf("linked ELF %s missing symbol %q:\n%s", tc.name, wantSym, syms)
					}
				}
			}
			if sizePath != "" {
				szOut, err := exec.Command(sizePath, elfPath).CombinedOutput()
				if err != nil {
					t.Fatalf("llvm-size %s: %v\n%s", elfPath, err, szOut)
				}
				textB, dataB, bssB := parseLLVMSize(t, string(szOut))
				t.Logf("%s ELF footprint: text=%d B, data=%d B, bss=%d B", tc.name, textB, dataB, bssB)
				if textB == 0 || textB > 32768 {
					t.Fatalf("%s text size out of compact bare-metal bounds: %d B\n%s", tc.name, textB, szOut)
				}
				if bssB > 16384 {
					t.Fatalf("%s bss size too large for bare-metal nogc+none: %d B\n%s", tc.name, bssB, szOut)
				}
			}
		})
	}
}

func assertEmbeddedIRWidths(t *testing.T, ir, preset string, wantBytes int64) {
	t.Helper()
	const prefix = `target datalayout = "`
	idx := strings.Index(ir, prefix)
	if idx < 0 {
		t.Fatalf("LLVM IR for %s missing target datalayout", preset)
	}
	rest := ir[idx+len(prefix):]
	end := strings.IndexByte(rest, '"')
	if end <= 0 {
		t.Fatalf("LLVM IR for %s malformed target datalayout", preset)
	}
	dl := rest[:end]
	// Per LLVM LangRef, address-space-0 pointer size defaults to 64 bits unless
	// an explicit "p:<size>:..." specification overrides it.
	ptrBits := int64(64)
	maxNativeIntBits := int64(0)
	for _, tok := range strings.Split(dl, "-") {
		if strings.HasPrefix(tok, "p:") {
			parts := strings.Split(tok, ":")
			if len(parts) < 2 {
				t.Fatalf("LLVM IR for %s has malformed pointer spec %q in %q", preset, tok, dl)
			}
			bits, err := strconv.ParseInt(parts[1], 10, 64)
			if err != nil {
				t.Fatalf("LLVM IR for %s parse pointer bits %q: %v", preset, tok, err)
			}
			ptrBits = bits
		} else if len(tok) > 1 && tok[0] == 'n' && tok[1] >= '0' && tok[1] <= '9' {
			for _, part := range strings.Split(tok[1:], ":") {
				bits, err := strconv.ParseInt(part, 10, 64)
				if err != nil {
					t.Fatalf("LLVM IR for %s parse native int bits %q: %v", preset, tok, err)
				}
				if bits > maxNativeIntBits {
					maxNativeIntBits = bits
				}
			}
		}
	}
	wantBits := wantBytes * 8
	if ptrBits != wantBits || maxNativeIntBits != wantBits {
		t.Fatalf("LLVM IR datalayout widths for %s: ptr=%db nativeInt=%db (layout=%q), want %db",
			preset, ptrBits, maxNativeIntBits, dl, wantBits)
	}

	intTy := fmt.Sprintf("i%d", wantBits)
	probeRe := regexp.MustCompile(fmt.Sprintf(`define\b[^@]*@llgo_abi_width_probe\(%s\b[^,]*,\s*%s\b[^)]*\)`, intTy, intTy))
	if !probeRe.MatchString(ir) {
		t.Fatalf("LLVM IR for %s missing %s/%s signature for @llgo_abi_width_probe:\n%s", preset, intTy, intTy, ir)
	}
	writeRe := regexp.MustCompile(fmt.Sprintf(`define\b[^@]*@llgo_baremetal_write\(%s\b`, intTy))
	if !writeRe.MatchString(ir) {
		t.Fatalf("LLVM IR for %s missing %s uintptr signature for @llgo_baremetal_write:\n%s", preset, intTy, ir)
	}
}

func parseLLVMSize(t *testing.T, out string) (textB, dataB, bssB int64) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 2 {
		t.Fatalf("unexpected llvm-size output:\n%s", out)
	}
	fields := strings.Fields(lines[1])
	if len(fields) < 3 {
		t.Fatalf("unexpected llvm-size columns:\n%s", out)
	}
	var err error
	if textB, err = strconv.ParseInt(fields[0], 10, 64); err != nil {
		t.Fatalf("parse text size %q: %v", fields[0], err)
	}
	if dataB, err = strconv.ParseInt(fields[1], 10, 64); err != nil {
		t.Fatalf("parse data size %q: %v", fields[1], err)
	}
	if bssB, err = strconv.ParseInt(fields[2], 10, 64); err != nil {
		t.Fatalf("parse bss size %q: %v", fields[2], err)
	}
	return textB, dataB, bssB
}

// TestE2E_EmbeddedBareMetal_QEMURISCV32 builds a real freestanding RISC-V 32
// firmware image in pure Go (startup _start setting sp, writing UART0 at
// 0x10000000 via volatile MMIO + bump heap allocation, exiting via QEMU virt
// SiFive test finisher at 0x100000) and executes it under qemu-system-riscv32
// when available locally.
func TestE2E_EmbeddedBareMetal_QEMURISCV32(t *testing.T) {
	t.Parallel()
	clangPath, lldPath := requireEmbeddedCrossTools(t)
	if ok, detail := clangSupportsTarget(clangPath, "riscv32-unknown-none-elf"); !ok {
		t.Skipf("host clang lacks backend for riscv32-unknown-none-elf (%s)", detail)
	}
	qemuPath, err := exec.LookPath("qemu-system-riscv32")
	if err != nil || lldPath == "" {
		t.Skip("qemu-system-riscv32 or ld.lld not installed; skipping real QEMU bare-metal execution")
	}

	const rv32Script = `ENTRY(_start)
MEMORY {
  RAM (rwx) : ORIGIN = 0x80000000, LENGTH = 256K
}
SECTIONS {
  .text.start : { KEEP(*(.text.start)) } > RAM
  .text : { *(.text*) } > RAM
  .rodata : { *(.rodata*) } > RAM
  .data : { *(.data*) } > RAM
  .bss : {
    *(.bss*) *(COMMON)
    . = ALIGN(8);
    __heap_start = .;
  } > RAM
  __heap_end = ORIGIN(RAM) + LENGTH(RAM) - 0x4000;
  _stack_top = ORIGIN(RAM) + LENGTH(RAM);
}
`

	const rv32StartAsm = `
.section .text.start, "ax"
.globl _start
_start:
  la sp, _stack_top
  call main
1:
  j 1b
`

	const rv32MMIOCSrc = `void vstore8(volatile unsigned char *p, unsigned char v) { *p = v; }
void vstore32(volatile unsigned int *p, unsigned int v) { *p = v; }
`

	const rv32GoSrc = `package main

import "unsafe"

//go:linkname vstore8 C.vstore8
func vstore8(addr *uint8, val uint8)

//go:linkname vstore32 C.vstore32
func vstore32(addr *uint32, val uint32)

//go:linkname bmWrite C.llgo_baremetal_write
func bmWrite(fd uintptr, p unsafe.Pointer, n int32) int32 {
	_ = fd
	const uart0 = uintptr(0x10000000)
	for i := int32(0); i < n; i++ {
		vstore8((*uint8)(unsafe.Pointer(uart0)), *(*byte)(unsafe.Add(p, uintptr(i))))
	}
	return n
}

//go:linkname bmAbort C.llgo_baremetal_abort
func bmAbort(code int32) {
	const sifiveTest = uintptr(0x100000)
	if code == 0 {
		vstore32((*uint32)(unsafe.Pointer(sifiveTest)), 0x5555)
	} else {
		vstore32((*uint32)(unsafe.Pointer(sifiveTest)), (uint32(code)<<16)|0x3333)
	}
	for {
	}
}

func main() {
	// Exercise bump allocator + single-goroutine buffered channel/select + volatile UART0 output!
	ch := make(chan int32, 1)
	var defHit bool
	select {
	case <-ch:
		bmAbort(1)
	default:
		defHit = true
	}
	if !defHit {
		bmAbort(2)
	}
	select {
	case ch <- 42:
	default:
		bmAbort(3)
	}
	var got int32
	select {
	case v := <-ch:
		got = v
	default:
		bmAbort(4)
	}
	if got != 42 {
		bmAbort(5)
	}
	// Exercise word-at-a-time aligned/unaligned/overlapping memmove + memset + randomized select.
	buf := make([]byte, 32)
	for i := range buf {
		buf[i] = byte(i + 1)
	}
	copy(buf[3:], buf[0:20]) // overlapping backward memmove (misaligned)
	if buf[3] != 1 || buf[22] != 20 {
		bmAbort(6)
	}
	copy(buf[4:], buf[0:16]) // overlapping backward memmove (4-byte aligned)
	if buf[4] != 1 || buf[7] != 1 {
		bmAbort(7)
	}
	msg := make([]byte, 0, 32)
	msg = append(msg, "LLGO-RV32-OK\n"...)
	bmWrite(1, unsafe.Pointer(&msg[0]), int32(len(msg)))
	bmAbort(0)
}
`

	workDir := t.TempDir()
	writeTestFile(t, workDir, "go.mod", "module example.com/rv32qemu\n\ngo 1.24\n")
	writeTestFile(t, workDir, "main.go", rv32GoSrc)
	writeTestFile(t, workDir, "mmio.c", rv32MMIOCSrc)
	ldPath := writeTestFile(t, workDir, "virt.ld", rv32Script)
	writeTestFile(t, workDir, "start.S", rv32StartAsm)

	elfPath := filepath.Join(workDir, "firmware.elf")
	llgoBuild(t, buildOpts{
		Dir:          workDir,
		Output:       elfPath,
		Target:       "riscv32-none",
		LinkerScript: ldPath,
		Opt:          "-Os",
		GC:           "none",
		Coro:         "none",
	})

	qctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qcmd := exec.CommandContext(qctx, qemuPath,
		"-machine", "virt",
		"-nographic",
		"-bios", "none",
		"-no-reboot",
		"-kernel", elfPath,
	)
	var stdout, stderr bytes.Buffer
	qcmd.Stdout = &stdout
	qcmd.Stderr = &stderr
	if err := qcmd.Run(); err != nil {
		t.Fatalf("qemu-system-riscv32 failed: %v\nstdout: %q\nstderr: %q", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "LLGO-RV32-OK") {
		t.Fatalf("unexpected QEMU UART0 output: got %q, want substring %q (stderr=%q)", stdout.String(), "LLGO-RV32-OK", stderr.String())
	}
	t.Logf("QEMU RISC-V 32 bare-metal boot succeeded! UART0 output: %q", strings.TrimSpace(stdout.String()))
}
