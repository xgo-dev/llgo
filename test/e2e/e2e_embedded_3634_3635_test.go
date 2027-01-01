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

const cortexM3LD64K = `ENTRY(Reset_Handler)
MEMORY {
  FLASH (rx) : ORIGIN = 0x00000000, LENGTH = 256K
  RAM (rwx)  : ORIGIN = 0x20000000, LENGTH = 64K
}
SECTIONS {
  .isr_vector : { KEEP(*(.isr_vector)) } > FLASH
  .text : { *(.text*) } > FLASH
  .rodata : { *(.rodata*) } > FLASH
  _sidata = LOADADDR(.data);
  .data : { . = ALIGN(4); _sdata = .; *(.data*) . = ALIGN(4); _edata = .; } > RAM AT > FLASH
  .bss : { . = ALIGN(4); _sbss = .; *(.bss*) *(COMMON) . = ALIGN(8); _ebss = .; __heap_start = .; } > RAM
  __heap_end = ORIGIN(RAM) + LENGTH(RAM) - 0x2000;
  _stack_top = ORIGIN(RAM) + LENGTH(RAM);
}
`

const cortexM3StartS = `.syntax unified
.thumb
.section .isr_vector, "a", %progbits
.globl __isr_vector
__isr_vector:
  .long _stack_top
  .long Reset_Handler
  .long Default_Handler
  .long HardFault_Handler
.section .text.Default_Handler, "ax", %progbits
.globl Default_Handler
.thumb_func
Default_Handler:
  b Default_Handler
.section .text.HardFault_Handler, "ax", %progbits
.globl HardFault_Handler
.thumb_func
HardFault_Handler:
  movs r0, #99
  bl semihost_exit
.section .text.Reset_Handler, "ax", %progbits
.globl Reset_Handler
.thumb_func
Reset_Handler:
  ldr r0, =_sdata
  ldr r1, =_edata
  ldr r2, =_sidata
1:
  cmp r0, r1
  bhs 2f
  ldr r3, [r2], #4
  str r3, [r0], #4
  b 1b
2:
  ldr r0, =_sbss
  ldr r1, =_ebss
  movs r3, #0
3:
  cmp r0, r1
  bhs 4f
  str r3, [r0], #4
  b 3b
4:
  bl main
  movs r0, #0
  bl semihost_exit
.section .text.semihost_writec, "ax", %progbits
.globl semihost_writec
.thumb_func
semihost_writec:
  push {r0, lr}
  movs r0, #0x03
  mov r1, sp
  bkpt #0xAB
  pop {r0, pc}
.section .text.semihost_exit, "ax", %progbits
.globl semihost_exit
.thumb_func
semihost_exit:
  sub sp, sp, #8
  ldr r1, =0x20026
  str r1, [sp, #0]
  str r0, [sp, #4]
  movs r0, #0x20
  mov r1, sp
  bkpt #0xAB
1:
  b 1b
`

const cortexM3HooksGo = `package main

import "unsafe"

//go:linkname semihostWriteC C.semihost_writec
func semihostWriteC(ch byte)

//go:linkname semihostExit C.semihost_exit
func semihostExit(code int32)

//go:linkname bmWrite C.llgo_baremetal_write
func bmWrite(fd uintptr, p unsafe.Pointer, n int32) int32 {
	_ = fd
	for i := int32(0); i < n; i++ {
		semihostWriteC(*(*byte)(unsafe.Add(p, uintptr(i))))
	}
	return n
}

//go:linkname bmAbort C.llgo_baremetal_abort
func bmAbort(code int32) {
	semihostExit(code)
}
`

func runQEMUCortexM(t *testing.T, qemuPath, machine, elfPath string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, qemuPath,
		"-machine", machine, "-cpu", "cortex-m3", "-nographic",
		"-semihosting-config", "enable=on,target=native",
		"-kernel", elfPath,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

// TestE2E_EmbeddedWasm_DirectRecover3634 verifies issue #3634: direct
// defer+recover() (plus named-return mutation, nested panic/recover, and
// non-direct helper recover == nil) works cleanly on both WASI and Cortex-M3
// at -O0 and -O2.
func TestE2E_EmbeddedWasm_DirectRecover3634(t *testing.T) {
	t.Parallel()

	const coreSrc = `package main

func directRecover() (recovered bool) {
	defer func() {
		if r := recover(); r != nil {
			recovered = (r == "boom")
		}
	}()
	panic("boom")
}

func indirectHelper() any {
	return recover()
}

func nestedRecover() (sum int) {
	defer func() {
		if r := recover(); r == "outer" {
			sum += 10
		}
	}()
	func() {
		defer func() {
			if indirectHelper() != nil {
				sum = -999
			}
			if r := recover(); r == "inner" {
				sum += 32
			}
		}()
		panic("inner")
	}()
	panic("outer")
}

func main() {
	ok := directRecover()
	sum := nestedRecover()
	println("recovered", ok, sum)
}
`

	// 1. WASI (-O0 and -O2)
	t.Run("wasi", func(t *testing.T) {
		wasmtimePath, _ := exec.LookPath("wasmtime")
		if wasmtimePath == "" {
			t.Skip("wasmtime unavailable")
		}
		_, canWasm := probeClangForTriple(t, "wasm32-unknown-wasi")
		if !canWasm {
			t.Skip("clang lacks wasm32-unknown-wasi backend")
		}
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/rec3634wasi\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", coreSrc)

		for _, opt := range []string{"-O0", "-O2"} {
			t.Run(opt, func(t *testing.T) {
				wasmPath := filepath.Join(dir, "rec"+opt+".wasm")
				llgoBuild(t, buildOpts{
					Dir:    dir,
					Output: wasmPath,
					Opt:    opt,
					Env:    []string{"GOOS=wasip1", "GOARCH=wasm"},
				})
				out, err := exec.Command(wasmtimePath, wasmPath).CombinedOutput()
				if err != nil {
					t.Fatalf("wasmtime %s failed: %v\n%s", opt, err, out)
				}
				if !strings.Contains(string(out), "recovered true 42") {
					t.Fatalf("wasi %s output = %q, want %q", opt, string(out), "recovered true 42")
				}
			})
		}
	})

	// 2. Cortex-M3 thumbv7m-none-eabi (-O0 and -O2)
	t.Run("cortex-m3", func(t *testing.T) {
		_, canThumb := probeClangForTriple(t, "thumbv7m-none-eabi")
		lldPath, _ := exec.LookPath("ld.lld")
		qemuPath, _ := exec.LookPath("qemu-system-arm")
		if !canThumb || lldPath == "" || qemuPath == "" {
			t.Skip("clang(thumbv7m)/ld.lld/qemu-system-arm unavailable")
		}
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/rec3634cm3\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", coreSrc)
		writeTestFile(t, dir, "hooks.go", cortexM3HooksGo)
		writeTestFile(t, dir, "start.S", cortexM3StartS)
		ldPath := writeTestFile(t, dir, "cm3.ld", cortexM3LD64K)

		for _, opt := range []string{"-O0", "-O2"} {
			t.Run(opt, func(t *testing.T) {
				elfPath := filepath.Join(dir, "rec"+opt+".elf")
				llgoBuild(t, buildOpts{
					Dir:          dir,
					Output:       elfPath,
					Target:       "thumbv7m-none-eabi",
					LinkerScript: ldPath,
					Opt:          opt,
					GC:           "none",
					Coro:         "none",
				})
				out, err := runQEMUCortexM(t, qemuPath, "lm3s6965evb", elfPath)
				if err != nil {
					t.Fatalf("qemu cortex-m3 %s failed: %v\n%s", opt, err, out)
				}
				if !strings.Contains(out, "recovered true 42") {
					t.Fatalf("cortex-m3 %s output = %q, want %q", opt, out, "recovered true 42")
				}
			})
		}
	})
}

// TestE2E_Embedded_CooperativeGoroutines3635 verifies issue #3635:
// cooperative goroutines, buffered/unbuffered channels, select, and recover
// inside a goroutine run cleanly on 64 KiB Cortex-M3 (thumbv7m-none-eabi,
// -gc=none -coro=cooperative) and riscv32-none (-gc=none -coro=cooperative),
// while explicit -coro=none cleanly reports the cooperative scheduler requirement
// (the cortex-m-qemu named preset is exercised in chore/ci_compat_targets.sh).
func TestE2E_Embedded_CooperativeGoroutines3635(t *testing.T) {
	t.Parallel()

	const coroSrc = `package main

func worker(ch chan int, v int) {
	ch <- v
}

func recoverInGoroutine(done chan bool) {
	defer func() {
		done <- (recover() == "g-panic")
	}()
	panic("g-panic")
}

func main() {
	buf := make(chan int, 1)
	go worker(buf, 42)
	v1 := <-buf

	unbuf := make(chan int)
	go func() {
		unbuf <- 100
	}()
	var v2 int
	select {
	case v2 = <-unbuf:
	}

	done := make(chan bool, 1)
	go recoverInGoroutine(done)
	recOK := <-done

	println("CORO3635-OK", v1, v2, recOK)
}
`

	t.Run("cortex-m3-nogc-cooperative", func(t *testing.T) {
		_, canThumb := probeClangForTriple(t, "thumbv7m-none-eabi")
		lldPath, _ := exec.LookPath("ld.lld")
		qemuPath, _ := exec.LookPath("qemu-system-arm")
		if !canThumb || lldPath == "" || qemuPath == "" {
			t.Skip("clang(thumbv7m)/ld.lld/qemu-system-arm unavailable")
		}
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/coro3635cm3\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", coroSrc)
		writeTestFile(t, dir, "hooks.go", cortexM3HooksGo)
		writeTestFile(t, dir, "start.S", cortexM3StartS)
		ldPath := writeTestFile(t, dir, "cm3.ld", cortexM3LD64K)

		for _, opt := range []string{"-O0", "-O2"} {
			t.Run(opt, func(t *testing.T) {
				elfPath := filepath.Join(dir, "coro"+opt+".elf")
				llgoBuild(t, buildOpts{
					Dir:          dir,
					Output:       elfPath,
					Target:       "thumbv7m-none-eabi",
					LinkerScript: ldPath,
					Opt:          opt,
					GC:           "none",
					Coro:         "cooperative",
				})
				out, err := runQEMUCortexM(t, qemuPath, "lm3s6965evb", elfPath)
				if err != nil {
					t.Fatalf("qemu cortex-m3 cooperative %s failed: %v\n%s", opt, err, out)
				}
				if !strings.Contains(out, "CORO3635-OK 42 100 true") {
					t.Fatalf("cortex-m3 cooperative %s output = %q, want %q", opt, out, "CORO3635-OK 42 100 true")
				}
			})
		}

		// Negative control: -coro=none reports the cooperative scheduler diagnostic.
		t.Run("sched-none-diagnostic", func(t *testing.T) {
			elfPath := filepath.Join(dir, "coro-none.elf")
			llgoBuild(t, buildOpts{
				Dir:          dir,
				Output:       elfPath,
				Target:       "thumbv7m-none-eabi",
				LinkerScript: ldPath,
				Opt:          "-O2",
				GC:           "none",
				Coro:         "none",
			})
			out, err := runQEMUCortexM(t, qemuPath, "lm3s6965evb", elfPath)
			if err == nil {
				t.Fatalf("expected non-zero exit with -coro=none, got success:\n%s", out)
			}
			if !strings.Contains(out, "goroutines require -scheduler=cooperative") {
				t.Fatalf("expected cooperative scheduler diagnostic, got:\n%s", out)
			}
		})
	})

	t.Run("riscv32-nogc-cooperative", func(t *testing.T) {
		_, canRV32 := probeClangForTriple(t, "riscv32-unknown-none-elf")
		lldPath, _ := exec.LookPath("ld.lld")
		qemuPath, _ := exec.LookPath("qemu-system-riscv32")
		if !canRV32 || lldPath == "" || qemuPath == "" {
			t.Skip("clang(riscv32)/ld.lld/qemu-system-riscv32 unavailable")
		}
		const rv32LD = `ENTRY(_start)
MEMORY { RAM (rwx) : ORIGIN = 0x80000000, LENGTH = 256K }
SECTIONS {
  .text.start : { KEEP(*(.text.start)) } > RAM
  .text : { *(.text*) } > RAM
  .rodata : { *(.rodata*) } > RAM
  .data : { *(.data*) } > RAM
  .bss : { *(.bss*) *(COMMON) . = ALIGN(8); __heap_start = .; } > RAM
  __heap_end = ORIGIN(RAM) + LENGTH(RAM) - 0x4000;
  _stack_top = ORIGIN(RAM) + LENGTH(RAM);
}
`
		const rv32Start = `.section .text.start, "ax"
.globl _start
_start:
  la sp, _stack_top
  call main
  li t0, 0x100000
  li t1, 0x5555
  sw t1, 0(t0)
1:
  j 1b
`
		const rv32Hooks = `package main

import "unsafe"

//go:linkname bmWrite C.llgo_baremetal_write
func bmWrite(fd uintptr, p unsafe.Pointer, n int32) int32 {
	_ = fd
	const uart0 = uintptr(0x10000000)
	for i := int32(0); i < n; i++ {
		*(*byte)(unsafe.Pointer(uart0)) = *(*byte)(unsafe.Add(p, uintptr(i)))
	}
	return n
}

//go:linkname bmAbort C.llgo_baremetal_abort
func bmAbort(code int32) {
	const sifiveTest = uintptr(0x100000)
	if code == 0 {
		*(*uint32)(unsafe.Pointer(sifiveTest)) = 0x5555
	} else {
		*(*uint32)(unsafe.Pointer(sifiveTest)) = (uint32(code) << 16) | 0x3333
	}
	for {
	}
}
`
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/coro3635rv32\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", coroSrc)
		writeTestFile(t, dir, "hooks.go", rv32Hooks)
		writeTestFile(t, dir, "start.S", rv32Start)
		ldPath := writeTestFile(t, dir, "virt.ld", rv32LD)
		elfPath := filepath.Join(dir, "coro_rv32.elf")

		llgoBuild(t, buildOpts{
			Dir:          dir,
			Output:       elfPath,
			Target:       "riscv32-none",
			LinkerScript: ldPath,
			Opt:          "-O2",
			GC:           "none",
			Coro:         "cooperative",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, qemuPath,
			"-machine", "virt", "-nographic", "-bios", "none", "-no-reboot", "-kernel", elfPath,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("qemu-system-riscv32 cooperative failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "CORO3635-OK 42 100 true") {
			t.Fatalf("riscv32 cooperative output = %q, want %q", string(out), "CORO3635-OK 42 100 true")
		}
	})
}
