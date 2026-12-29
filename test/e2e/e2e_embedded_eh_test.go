package e2e

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const bareMetalEHBody = `
//go:noinline
func basicRecover() (got any) {
	defer func() { got = recover() }()
	panic("bm-ok")
}

//go:noinline
func multiDeferLIFO() (seq int32, ok bool) {
	defer func() {
		seq = seq*10 + 1
		ok = recover() == "lifo"
	}()
	defer func() { seq = seq*10 + 2 }()
	defer func() { seq = seq*10 + 3 }()
	panic("lifo")
}

//go:noinline
func repanicInner() {
	defer func() {
		if r := recover(); r == "first" {
			panic("second")
		}
	}()
	panic("first")
}

//go:noinline
func repanicOuter() (got any) {
	defer func() { got = recover() }()
	repanicInner()
	return nil
}

//go:noinline
func replaceInDefer() (got any) {
	defer func() { got = recover() }()
	defer func() { panic("new-val") }()
	panic("old-val")
}

//go:noinline
func sliceBoundsRecover(s []int32, idx int) (caught bool) {
	defer func() { caught = recover() != nil }()
	_ = s[idx]
	return false
}

//go:noinline
func nilDerefRecover(p *int32) (caught bool) {
	defer func() { caught = recover() != nil }()
	_ = *p
	return false
}

//go:noinline
func indirectHelper() any { return recover() }

//go:noinline
func indirectInner(ind *any) {
	defer func() { *ind = indirectHelper() }()
	panic("indirect-miss")
}

//go:noinline
func indirectOuter() (ind any, out any) {
	defer func() { out = recover() }()
	indirectInner(&ind)
	return
}

//go:noinline
func namedRetRecover() (res int32) {
	res = 40
	defer func() {
		if recover() != nil {
			res += 2
		}
	}()
	panic("named")
}

func runEHChecks() int32 {
	if basicRecover() != "bm-ok" { return 1 }
	if seq, ok := multiDeferLIFO(); seq != 321 || !ok { return 2 }
	if repanicOuter() != "second" { return 3 }
	if replaceInDefer() != "new-val" { return 4 }
	if !sliceBoundsRecover([]int32{1, 2}, 9) { return 5 }
	if !nilDerefRecover(nil) { return 6 }
	if ind, out := indirectOuter(); ind != nil || out != "indirect-miss" { return 7 }
	if namedRetRecover() != 42 { return 8 }
	for i := 0; i < 50; i++ {
		if basicRecover() != "bm-ok" { return 9 }
	}
	return 0
}
`

// TestE2E_EmbeddedBareMetal_QEMURISCV32_PanicRecover verifies freestanding
// panic + defer + recover() on bare-metal riscv32-none (-gc=none -coro=none)
// under real qemu-system-riscv32 execution.
func TestE2E_EmbeddedBareMetal_QEMURISCV32_PanicRecover(t *testing.T) {
	t.Parallel()
	clangPath, lldPath := requireEmbeddedCrossTools(t)
	if ok, detail := clangSupportsTarget(clangPath, "riscv32-unknown-none-elf"); !ok {
		t.Skipf("host clang lacks riscv32-unknown-none-elf (%s)", detail)
	}
	qemuPath, err := exec.LookPath("qemu-system-riscv32")
	if err != nil || lldPath == "" {
		t.Skip("qemu-system-riscv32 or ld.lld unavailable")
	}

	const rv32LD = `ENTRY(_start)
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
	const rv32Start = `
.section .text.start, "ax"
.globl _start
_start:
  la sp, _stack_top
  call main
1:
  j 1b
`
	const rv32MMIO = `void vstore8(volatile unsigned char *p, unsigned char v) { *p = v; }
void vstore32(volatile unsigned int *p, unsigned int v) { *p = v; }
`
	rv32Go := `package main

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
` + bareMetalEHBody + `
func main() {
	if code := runEHChecks(); code != 0 {
		bmAbort(code)
	}
	msg := "RV32-EH-ALL-PASS\n"
	bmWrite(1, unsafe.Pointer(unsafe.StringData(msg)), int32(len(msg)))
	bmAbort(0)
}
`

	workDir := t.TempDir()
	writeTestFile(t, workDir, "go.mod", "module example.com/rv32eh\n\ngo 1.24\n")
	writeTestFile(t, workDir, "main.go", rv32Go)
	writeTestFile(t, workDir, "mmio.c", rv32MMIO)
	ldPath := writeTestFile(t, workDir, "virt.ld", rv32LD)
	writeTestFile(t, workDir, "start.S", rv32Start)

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

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qcmd := exec.CommandContext(ctx, qemuPath,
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
		t.Fatalf("qemu-system-riscv32 EH failed: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "RV32-EH-ALL-PASS") {
		t.Fatalf("unexpected RV32 UART0 output: got %q, want RV32-EH-ALL-PASS", stdout.String())
	}
	t.Logf("QEMU RISC-V 32 EH PASS: %q", strings.TrimSpace(stdout.String()))
}

// TestE2E_EmbeddedBareMetal_QEMUCortexM3_PanicRecover verifies freestanding
// panic + defer + recover() on bare-metal Cortex-M3 (64 KiB RAM lm3s6965evb,
// -gc=none -coro=none) under real qemu-system-arm execution.
func TestE2E_EmbeddedBareMetal_QEMUCortexM3_PanicRecover(t *testing.T) {
	t.Parallel()
	clangPath, lldPath := requireEmbeddedCrossTools(t)
	if ok, detail := clangSupportsTarget(clangPath, "thumbv7m-unknown-unknown-eabi"); !ok {
		t.Skipf("host clang lacks thumbv7m-unknown-unknown-eabi (%s)", detail)
	}
	qemuPath, err := exec.LookPath("qemu-system-arm")
	if err != nil || lldPath == "" {
		t.Skip("qemu-system-arm or ld.lld unavailable")
	}

	const cm3LD = `ENTRY(Reset_Handler)
MEMORY {
  FLASH (rx)  : ORIGIN = 0x00000000, LENGTH = 256K
  RAM   (rwx) : ORIGIN = 0x20000000, LENGTH = 64K
}
SECTIONS {
  .isr_vector : { KEEP(*(.isr_vector)) } > FLASH
  .text : { *(.text*) } > FLASH
  .rodata : { *(.rodata*) } > FLASH
  _sidata = LOADADDR(.data);
  .data : {
    _sdata = .;
    *(.data*)
    _edata = .;
  } > RAM AT > FLASH
  .bss : {
    _sbss = .;
    *(.bss*) *(COMMON)
    . = ALIGN(8);
    _ebss = .;
    __heap_start = .;
  } > RAM
  __heap_end = ORIGIN(RAM) + LENGTH(RAM) - 0x2000;
  _stack_top = ORIGIN(RAM) + LENGTH(RAM);
}
`
	const cm3Start = `
.syntax unified
.thumb

.section .isr_vector, "a", %progbits
.globl __isr_vector
__isr_vector:
  .long _stack_top
  .long Reset_Handler
  .long Default_Handler
  .long Default_Handler

.section .text.Reset_Handler, "ax", %progbits
.globl Reset_Handler
.thumb_func
Reset_Handler:
  ldr r0, =_sdata
  ldr r1, =_edata
  ldr r2, =_sidata
1:
  cmp r0, r1
  bge 2f
  ldr r3, [r2], #4
  str r3, [r0], #4
  b 1b
2:
  ldr r0, =_sbss
  ldr r1, =_ebss
  movs r2, #0
3:
  cmp r0, r1
  bge 4f
  str r2, [r0], #4
  b 3b
4:
  bl main
  movs r0, #0
  bl bm_exit
5:
  b 5b

.section .text.Default_Handler, "ax", %progbits
.globl Default_Handler
.thumb_func
Default_Handler:
  movs r0, #99
  bl bm_exit
1:
  b 1b

.section .text.bm_exit, "ax", %progbits
.globl bm_exit
.thumb_func
bm_exit:
  sub sp, sp, #8
  ldr r1, =0x20026
  str r1, [sp, #0]
  str r0, [sp, #4]
  movs r0, #0x20
  mov r1, sp
  bkpt #0xab
1:
  b 1b
`
	const cm3MMIO = `void vstore8(volatile unsigned char *p, unsigned char v) { *p = v; }
`
	cm3Go := `package main

import "unsafe"

//go:linkname vstore8 C.vstore8
func vstore8(addr *uint8, val uint8)

//go:linkname bmExit C.bm_exit
func bmExit(code int32)

//go:linkname bmWrite C.llgo_baremetal_write
func bmWrite(fd uintptr, p unsafe.Pointer, n int32) int32 {
	_ = fd
	const uart0 = uintptr(0x4000C000)
	for i := int32(0); i < n; i++ {
		vstore8((*uint8)(unsafe.Pointer(uart0)), *(*byte)(unsafe.Add(p, uintptr(i))))
	}
	return n
}

//go:linkname bmAbort C.llgo_baremetal_abort
func bmAbort(code int32) { bmExit(code) }
` + bareMetalEHBody + `
func main() {
	if code := runEHChecks(); code != 0 {
		bmAbort(code)
	}
	msg := "CM3-EH-ALL-PASS\n"
	bmWrite(1, unsafe.Pointer(unsafe.StringData(msg)), int32(len(msg)))
	bmAbort(0)
}
`

	workDir := t.TempDir()
	writeTestFile(t, workDir, "go.mod", "module example.com/cm3eh\n\ngo 1.24\n")
	writeTestFile(t, workDir, "main.go", cm3Go)
	writeTestFile(t, workDir, "mmio.c", cm3MMIO)
	ldPath := writeTestFile(t, workDir, "lm3s.ld", cm3LD)
	writeTestFile(t, workDir, "start.S", cm3Start)

	elfPath := filepath.Join(workDir, "firmware.elf")
	llgoBuild(t, buildOpts{
		Dir:          workDir,
		Output:       elfPath,
		Target:       "cortex-m3",
		LinkerScript: ldPath,
		Opt:          "-Os",
		GC:           "none",
		Coro:         "none",
	})

	if sizeTool, err := exec.LookPath("llvm-size"); err == nil {
		out, serr := exec.Command(sizeTool, elfPath).CombinedOutput()
		if serr == nil {
			textB, dataB, bssB := parseLLVMSize(t, string(out))
			if dataB+bssB > 16384 {
				t.Fatalf("Cortex-M3 EH RAM footprint too large: data=%d bss=%d (text=%d)", dataB, bssB, textB)
			}
			t.Logf("Cortex-M3 EH size: text=%d data=%d bss=%d", textB, dataB, bssB)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qcmd := exec.CommandContext(ctx, qemuPath,
		"-machine", "lm3s6965evb",
		"-semihosting",
		"-nographic",
		"-kernel", elfPath,
	)
	var stdout, stderr bytes.Buffer
	qcmd.Stdout = &stdout
	qcmd.Stderr = &stderr
	if err := qcmd.Run(); err != nil {
		t.Fatalf("qemu-system-arm Cortex-M3 EH failed: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "CM3-EH-ALL-PASS") {
		t.Fatalf("unexpected Cortex-M3 UART0 output: got %q, want CM3-EH-ALL-PASS", stdout.String())
	}
	t.Logf("QEMU Cortex-M3 EH PASS: %q", strings.TrimSpace(stdout.String()))
}

// TestE2E_EmbeddedBareMetal_AVR_PanicRecover verifies that AVR atmega328p
// compiles panic + defer + recover() cleanly within its 2 KiB SRAM budget.
func TestE2E_EmbeddedBareMetal_AVR_PanicRecover(t *testing.T) {
	t.Parallel()
	clangPath, lldPath := requireEmbeddedCrossTools(t)
	if ok, detail := clangSupportsTarget(clangPath, "avr-unknown-unknown"); !ok {
		t.Skipf("host clang lacks avr-unknown-unknown (%s)", detail)
	}
	if lldPath == "" {
		t.Skip("ld.lld unavailable")
	}

	workDir := t.TempDir()
	writeTestFile(t, workDir, "go.mod", "module example.com/avreh\n\ngo 1.24\n")
	writeTestFile(t, workDir, "main.go", `package main

//go:noinline
func safeOp() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = true
		}
	}()
	panic("avr-ok")
}

func main() {
	if !safeOp() {
		for {
		}
	}
}
`)

	elfPath := filepath.Join(workDir, "firmware.elf")
	llgoBuild(t, buildOpts{
		Dir:    workDir,
		Output: elfPath,
		Target: "atmega328p",
		Opt:    "-Oz",
		GC:     "none",
		Coro:   "none",
	})

	if sizeTool, err := exec.LookPath("llvm-size"); err == nil {
		out, serr := exec.Command(sizeTool, elfPath).CombinedOutput()
		if serr == nil {
			textB, dataB, bssB := parseLLVMSize(t, string(out))
			if dataB+bssB > 2048 {
				t.Fatalf("AVR atmega328p EH exceeds 2 KiB SRAM: data=%d bss=%d (text=%d)", dataB, bssB, textB)
			}
			t.Logf("AVR atmega328p EH size: text=%d data=%d bss=%d (total SRAM=%d <= 2048)", textB, dataB, bssB, dataB+bssB)
		}
	}
}
