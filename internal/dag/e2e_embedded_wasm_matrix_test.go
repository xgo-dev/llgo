package dag_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func newPureIRDriver(t *testing.T) (*llvm.Backend, *dag.Driver) {
	t.Helper()
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })
	drv := newTestDriver(t, be, sharedE2ECache(t))
	t.Cleanup(func() { _ = drv.Close() })
	return be, drv
}

func probeClangForTriple(t *testing.T, be *llvm.Backend, triple string) bool {
	t.Helper()
	if runtime.GOARCH == "wasm" || be == nil || be.ClangPath() == "" {
		return false
	}
	ok, _ := clangSupportsTarget(be.ClangPath(), triple)
	return ok
}

func assertNoHostOSLeaksInIR(t *testing.T, label, ir string) {
	t.Helper()
	for _, forbid := range []string{
		"thread_local", `asm sideeffect "syscall"`, `asm sideeffect "svc #0"`,
		"@mmap(", "@kqueue(", "@epoll_create1(", "@VirtualAlloc(", "@pthread_create(",
	} {
		if strings.Contains(ir, forbid) {
			t.Fatalf("%s IR leaked host-OS construct %q", label, forbid)
		}
	}
}

func mainPkgArtifact(t *testing.T, arts map[string]*dag.PackageArtifact, modPath string) *dag.PackageArtifact {
	t.Helper()
	if a := arts["main"]; a != nil {
		return a
	}
	if a := arts[modPath]; a != nil {
		return a
	}
	t.Fatalf("missing main artifact (%s) in %v", modPath, arts)
	return nil
}

// TestE2E_EmbeddedWasmMatrix_QEMURISCV32 builds and executes a freestanding
// RISC-V 32 bare-metal Go firmware (slices, maps, interfaces including soft-
// float IEEE-754 equality, closures, LIFO defer, MaxUint64 printing without
// __udivdi3, interrupt handler, volatile MMIO, CRTNone) inside
// qemu-system-riscv32 and asserts exact UART0 output.
func TestE2E_EmbeddedWasmMatrix_QEMURISCV32(t *testing.T) {
	t.Parallel()
	be, drv := newPureIRDriver(t)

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
1:
  j 1b
`
	const rv32BoardC = `unsigned int mmio_load32(volatile unsigned int *p) { return *p; }
void mmio_store32(volatile unsigned int *p, unsigned int v) { *p = v; }
void mmio_store8(volatile unsigned char *p, unsigned char v) { *p = v; }
__attribute__((interrupt("machine"))) void Timer_IRQHandler(void) {
  volatile unsigned int *reg = (volatile unsigned int *)0x8003F000u;
  *reg = *reg + 1u;
}
`
	const rv32Src = `package main

import "unsafe"

//go:linkname vload32 C.mmio_load32
func vload32(addr *uint32) uint32

//go:linkname vstore32 C.mmio_store32
func vstore32(addr *uint32, val uint32)

//go:linkname vstore8 C.mmio_store8
func vstore8(addr *uint8, val uint8)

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

type Op interface{ Apply(int32) int32 }
type Adder struct{ Delta int32 }

func (a Adder) Apply(x int32) int32 { return x + a.Delta }

type Mul struct{ Factor int32 }

func (m *Mul) Apply(x int32) int32 { return x * m.Factor }

func runWithDefer(trace *[]byte) (out int32) {
	defer func() {
		_ = recover()
		*trace = append(*trace, 'B')
		out += 10
	}()
	defer func() {
		*trace = append(*trace, 'A')
		out += 5
	}()
	out = 27
	return out
}

func makeAdderClosure(base int32) func(int32) int32 {
	acc := base
	return func(d int32) int32 { acc += d; return acc }
}

func main() {
	nums := make([]int32, 0, 4)
	for i := int32(1); i <= 5; i++ {
		nums = append(nums, i*3)
	}
	var sliceSum int32
	for _, n := range nums {
		sliceSum += n
	}

	ops := []Op{Adder{Delta: 7}, &Mul{Factor: 2}}
	iv := int32(10)
	for _, op := range ops {
		iv = op.Apply(iv)
	}

	cl := makeAdderClosure(100)
	c1, c2 := cl(20), cl(3)

	m := make(map[string]int32)
	m["alpha"] = 11
	m["beta"] = 31
	mapSum := m["alpha"] + m["beta"]

	// Exercise soft-float interface equality (__eqsf2/__eqdf2) including +/-0 and NaN.
	var f32a any = float32(1.5)
	var f32b any = float32(1.5)
	var posZeroBits uint64 = 0x0000000000000000
	var negZeroBits uint64 = 0x8000000000000000
	var nanBits uint64 = 0x7ff8000000000000
	var f64a any = *(*float64)(unsafe.Pointer(&posZeroBits))
	var f64negZero any = *(*float64)(unsafe.Pointer(&negZeroBits))
	var nanVal any = *(*float64)(unsafe.Pointer(&nanBits))
	if f32a != f32b || f64a != f64negZero || nanVal == nanVal {
		bmAbort(8)
	}

	var trace []byte
	dv := runWithDefer(&trace)

	scratch := (*uint32)(unsafe.Pointer(uintptr(0x8003F004)))
	vstore32(scratch, 0xCAFE)
	if sliceSum != 45 || iv != 34 || c1 != 120 || c2 != 123 || mapSum != 42 || dv != 42 || string(trace) != "AB" || vload32(scratch) != 0xCAFE {
		bmAbort(9)
	}
	println("RV32-MATRIX-OK", sliceSum, iv, c2, mapSum, dv, string(trace), ^uint64(0))
	bmAbort(0)
}
`

	workDir := t.TempDir()
	writeTestFile(t, workDir, "go.mod", "module example.com/rv32matrix\n\ngo 1.24\n")
	writeTestFile(t, workDir, "main.go", rv32Src)
	writeTestFile(t, workDir, "board.c", rv32BoardC)
	ldPath := writeTestFile(t, workDir, "virt.ld", rv32LD)
	writeTestFile(t, workDir, "start.S", rv32Start)

	spec, err := target.Resolve("", "", "riscv32-none")
	if err != nil {
		t.Fatalf("target.Resolve(riscv32-none): %v", err)
	}
	spec.LinkerScript = ldPath
	spec.Finalize()

	cfg := build.Config{
		Dir: workDir, Target: spec, CRTMode: build.CRTNone,
		OptLevel: build.OptOs, GCProfile: "none", CoroMode: "none",
	}

	canObj := probeClangForTriple(t, be, spec.EffectiveTriple())
	arts, _, err := drv.InspectPackages(context.Background(), cfg, canObj, ".")
	if err != nil {
		t.Fatalf("InspectPackages(riscv32-none): %v", err)
	}
	mainArt := mainPkgArtifact(t, arts, "example.com/rv32matrix")
	assertNoHostOSLeaksInIR(t, "riscv32-none", mainArt.IR)
	for _, want := range []string{
		`target triple = "riscv32-unknown-none-elf"`,
		`@mmio_load32(`, `@mmio_store32(`, `@mmio_store8(`,
	} {
		if !strings.Contains(mainArt.IR, want) {
			t.Fatalf("riscv32 IR missing %q", want)
		}
	}

	lldPath, _ := exec.LookPath("ld.lld")
	qemuPath, _ := exec.LookPath("qemu-system-riscv32")
	if !canObj || lldPath == "" || qemuPath == "" {
		t.Skip("clang(riscv32)/ld.lld/qemu-system-riscv32 unavailable; IR checks passed")
	}

	elfPath := filepath.Join(workDir, "fw_rv32.elf")
	cfg.OutputPath = elfPath
	if _, _, err := drv.BuildWithMetrics(context.Background(), cfg, "."); err != nil {
		t.Fatalf("BuildWithMetrics(riscv32-none): %v", err)
	}

	qctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qcmd := exec.CommandContext(qctx, qemuPath,
		"-machine", "virt", "-nographic", "-bios", "none", "-no-reboot", "-kernel", elfPath,
	)
	var stdout, stderr bytes.Buffer
	qcmd.Stdout = &stdout
	qcmd.Stderr = &stderr
	if err := qcmd.Run(); err != nil {
		t.Fatalf("qemu-system-riscv32 failed: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
	}
	want := "RV32-MATRIX-OK 45 34 123 42 42 AB 18446744073709551615"
	if !strings.Contains(stdout.String(), want) {
		t.Fatalf("QEMU RISC-V32 output = %q, want substring %q (stderr=%q)", stdout.String(), want, stderr.String())
	}
	t.Logf("qemu-system-riscv32 PASS: %q", strings.TrimSpace(stdout.String()))
}

// TestE2E_EmbeddedWasmMatrix_QEMUCortexM compiles, links, audits ELF symbols,
// and executes real Cortex-M3 (lm3s6965evb UART0 + semihosting) and Cortex-M4F
// (mps2-an386 thumbv7em hard-float semihosting) freestanding Go firmware under
// qemu-system-arm, and validates targets/cortex-m-qemu.json & cortex-m-mps2.json.
func TestE2E_EmbeddedWasmMatrix_QEMUCortexM(t *testing.T) {
	t.Parallel()
	be, drv := newPureIRDriver(t)
	targetsDir := filepath.Join("..", "..", "targets")

	// Validate checked-in QEMU Cortex-M board descriptors and linker plans unconditionally.
	for _, board := range []string{"cortex-m-qemu", "cortex-m-mps2"} {
		spec, err := target.ResolveWithTargetsDir("", "", board, targetsDir)
		if err != nil {
			t.Fatalf("Resolve(%s): %v", board, err)
		}
		for _, crt := range []linker.CRTMode{linker.CRTSystem, linker.CRTNone} {
			plan, err := linker.PlanLink(linker.Config{
				Target: spec, Tools: &toolchain.NativeToolchain{Linker: "ld.lld"},
				Output: filepath.Join(t.TempDir(), board+".elf"), CRTMode: crt,
				Inputs: []linker.Input{{Path: "main.o", Kind: linker.InputObject}},
			})
			if err != nil {
				t.Fatalf("PlanLink(%s, %s): %v", board, crt, err)
			}
			if !slices.Contains(plan.Args, "-T") || !slices.Contains(plan.Args, "--gc-sections") {
				t.Fatalf("%s (%s) plan missing -T/--gc-sections: %v", board, crt, plan.Args)
			}
		}
	}

	const cmLD = `ENTRY(Reset_Handler)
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
	const cmStart = `.syntax unified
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
  // Enable Cortex-M4F CP10/CP11 FPU full access (SCB->CPACR |= 0xF << 20);
  // benign no-op on Cortex-M3 without FPU.
  ldr r0, =0xE000ED88
  ldr r1, [r0]
  orr r1, r1, #(0xF << 20)
  str r1, [r0]
  dsb
  isb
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
	const cmBoardC = `void mmio_store8(volatile unsigned char *p, unsigned char v) { *p = v; }
void Timer_IRQHandler(void) {
  *(volatile unsigned char *)0x2000E000u = 1u;
}
`
	cmGoSrc := func(useUART bool, tag string) string {
		writeBody := `	for i := int32(0); i < n; i++ { semihostWriteC(*(*byte)(unsafe.Add(p, uintptr(i)))) }`
		if useUART {
			writeBody = `	for i := int32(0); i < n; i++ { vstore8((*uint8)(unsafe.Pointer(uintptr(0x4000C000))), *(*byte)(unsafe.Add(p, uintptr(i)))) }`
		}
		return fmt.Sprintf(`package main

import "unsafe"

//go:linkname vstore8 C.mmio_store8
func vstore8(addr *uint8, val uint8)

//go:linkname semihostWriteC C.semihost_writec
func semihostWriteC(b byte)

//go:linkname semihostExit C.semihost_exit
func semihostExit(code int32)

//go:linkname bmWrite C.llgo_baremetal_write
func bmWrite(fd uintptr, p unsafe.Pointer, n int32) int32 {
	_ = fd
%s
	return n
}

//go:linkname bmAbort C.llgo_baremetal_abort
func bmAbort(code int32) { semihostExit(code) }

type Calc interface{ Eval(int32) int32 }
type Linear struct{ A, B int32 }

func (l Linear) Eval(x int32) int32 { return l.A*x + l.B }

func deferSum(x int32) (res int32) {
	defer func() { _ = recover(); res += 10 }()
	defer func() { res += 5 }()
	return x
}

func main() {
	vals := make([]int32, 0, 4)
	vals = append(vals, 3, 4, 5)
	var c Calc = Linear{A: 2, B: 1}
	sum := int32(0)
	for _, v := range vals {
		sum += c.Eval(v)
	}
	acc := int32(0)
	add := func(d int32) { acc += d }
	add(sum)
	m := make(map[string]int32)
	m["k"] = deferSum(acc)
	// Exercise bulk zeroing, non-overlapping copy, and overlapping memmove
	// under -O2 to prove __aeabi_memclr/__aeabi_memcpy/__aeabi_memmove never self-recurse.
	buf := make([]byte, 32)
	for i := range buf {
		buf[i] = byte(i + 1)
	}
	copy(buf[3:], buf[0:20])
	if buf[3] != 1 || buf[22] != 20 {
		semihostExit(6)
	}
	var fa any = float32(2.25)
	var fb any = float32(2.25)
	if m["k"] != 42 || fa != fb {
		semihostExit(7)
	}
	println(%q, m["k"], ^uint64(0))
	semihostExit(0)
}
`, writeBody, tag)
	}

	boards := []struct {
		name    string
		preset  string
		machine string
		useUART bool
		wantTag string
	}{
		{"lm3s6965evb_cortex_m3", "thumbv7m-none-eabi", "lm3s6965evb", true, "CM3-LM3S-OK"},
		{"mps2_an386_cortex_m4f", "thumbv7em-none-eabihf", "mps2-an386", false, "CM4F-MPS2-OK"},
	}

	lldPath, _ := exec.LookPath("ld.lld")
	qemuArm, _ := exec.LookPath("qemu-system-arm")
	nmPath, _ := exec.LookPath("llvm-nm")

	for _, b := range boards {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			workDir := t.TempDir()
			writeTestFile(t, workDir, "go.mod", "module example.com/cmfw\n\ngo 1.24\n")
			writeTestFile(t, workDir, "main.go", cmGoSrc(b.useUART, b.wantTag))
			writeTestFile(t, workDir, "board.c", cmBoardC)
			ldPath := writeTestFile(t, workDir, "board.ld", cmLD)
			writeTestFile(t, workDir, "start.S", cmStart)

			spec, err := target.Resolve("", "", b.preset)
			if err != nil {
				t.Fatalf("target.Resolve(%q): %v", b.preset, err)
			}
			spec.LinkerScript = ldPath
			spec.Finalize()

			cfg := build.Config{
				Dir: workDir, Target: spec, CRTMode: build.CRTNone,
				OptLevel: build.OptO2, GCProfile: "none", CoroMode: "none",
			}

			canObj := probeClangForTriple(t, be, spec.EffectiveTriple())
			arts, _, err := drv.InspectPackages(context.Background(), cfg, canObj, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s): %v", b.preset, err)
			}
			mainArt := mainPkgArtifact(t, arts, "example.com/cmfw")
			assertNoHostOSLeaksInIR(t, b.name, mainArt.IR)
			if !strings.Contains(mainArt.IR, `@llgo_baremetal_write(`) {
				t.Fatalf("%s IR missing baremetal write hook", b.name)
			}

			if !canObj || lldPath == "" || qemuArm == "" {
				t.Skip("clang(thumb)/ld.lld/qemu-system-arm unavailable; IR check passed")
			}

			elfPath := filepath.Join(workDir, b.name+".elf")
			cfg.OutputPath = elfPath
			if _, _, err := drv.BuildWithMetrics(context.Background(), cfg, "."); err != nil {
				t.Fatalf("BuildWithMetrics(%s): %v", b.name, err)
			}
			if nmPath != "" {
				out, err := exec.Command(nmPath, "-u", elfPath).CombinedOutput()
				if err != nil || strings.TrimSpace(string(out)) != "" {
					t.Fatalf("%s linked ELF has undefined symbols (%v):\n%s", b.name, err, out)
				}
			}

			qctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			qcmd := exec.CommandContext(qctx, qemuArm,
				"-machine", b.machine, "-semihosting", "-nographic", "-kernel", elfPath,
			)
			var stdout, stderr bytes.Buffer
			qcmd.Stdout = &stdout
			qcmd.Stderr = &stderr
			if err := qcmd.Run(); err != nil {
				t.Fatalf("qemu-system-arm (%s) failed: %v\nstdout=%q\nstderr=%q", b.machine, err, stdout.String(), stderr.String())
			}
			combined := stdout.String() + stderr.String()
			want := b.wantTag + " 42 18446744073709551615"
			if !strings.Contains(combined, want) {
				t.Fatalf("qemu-system-arm (%s) output = %q (stderr=%q), want %q", b.machine, stdout.String(), stderr.String(), want)
			}
			t.Logf("qemu-system-arm %s PASS: %q", b.machine, strings.TrimSpace(combined))
		})
	}
}

// TestE2E_EmbeddedWasmMatrix_ESP32C3 verifies ESP32-C3 (targets/esp32c3.json
// with newlib-esp32 AND esp32c3-none freestanding): full-pipeline LLVM IR, real
// object emission, RV32IMC (-a zero atomic instructions), zero host-OS syscall
// or //go:build linux leaks, and CRTSystem vs CRTNone linker plans.
func TestE2E_EmbeddedWasmMatrix_ESP32C3(t *testing.T) {
	t.Parallel()
	be, drv := newPureIRDriver(t)
	targetsDir := filepath.Join("..", "..", "targets")

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/esp32c3fw\n\ngo 1.24\n")
	writeTestFile(t, modDir, "linux_leak.go", "//go:build linux\n\npackage main\n\nfunc init() { println(\"LEAKED_LINUX_FILE\") }\n")
	writeTestFile(t, modDir, "board.c", `unsigned int mmio_load32(volatile unsigned int *p) { return *p; }
void mmio_store32(volatile unsigned int *p, unsigned int v) { *p = v; }
__attribute__((interrupt("machine"))) void ESP32C3_IRQHandler(void) {
  *(volatile unsigned int *)0x60004004u = 1u;
}
`)
	writeTestFile(t, modDir, "main.go", `package main

import "unsafe"

//go:linkname vstore32 C.mmio_store32
func vstore32(addr *uint32, val uint32)

//go:linkname vload32 C.mmio_load32
func vload32(addr *uint32) uint32

func main() {
	buf := make([]uint32, 4)
	buf[0] = vload32((*uint32)(unsafe.Pointer(uintptr(0x60004000))))
	vstore32((*uint32)(unsafe.Pointer(uintptr(0x60004004))), buf[0]+1)
	println("esp32c3")
}
`)

	espBoard, err := target.ResolveWithTargetsDir("", "", "esp32c3", targetsDir)
	if err != nil {
		t.Fatalf("target.Resolve(esp32c3): %v", err)
	}
	if espBoard.Libc != "newlib-esp32" || espBoard.EffectiveTriple() != "riscv32-esp-elf" {
		t.Fatalf("esp32c3 spec mismatch: triple=%q libc=%q", espBoard.EffectiveTriple(), espBoard.Libc)
	}

	for _, crt := range []linker.CRTMode{linker.CRTSystem, linker.CRTNone} {
		plan, err := linker.PlanLink(linker.Config{
			Target: espBoard, Tools: &toolchain.NativeToolchain{Linker: "ld.lld"},
			Output: filepath.Join(t.TempDir(), "esp32c3.elf"), CRTMode: crt,
			Inputs: []linker.Input{{Path: "main.o", Kind: linker.InputObject}},
		})
		if err != nil {
			t.Fatalf("PlanLink(esp32c3, %s): %v", crt, err)
		}
		if !slices.Contains(plan.Args, "-T") || !slices.Contains(plan.Args, "-melf32lriscv") || !slices.Contains(plan.Args, "--gc-sections") {
			t.Fatalf("esp32c3 (%s) linker plan missing expected flags: %v", crt, plan.Args)
		}
	}

	canObj := probeClangForTriple(t, be, espBoard.EffectiveTriple())
	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir: modDir, Target: espBoard, CRTMode: build.CRTNone,
		OptLevel: build.OptOs, GCProfile: "none", CoroMode: "none",
	}, canObj, ".")
	if err != nil {
		t.Fatalf("InspectPackages(esp32c3): %v", err)
	}
	mainArt := mainPkgArtifact(t, arts, "example.com/esp32c3fw")
	assertNoHostOSLeaksInIR(t, "esp32c3", mainArt.IR)
	if strings.Contains(mainArt.IR, "LEAKED_LINUX_FILE") {
		t.Fatal("esp32c3 selected //go:build linux file via legacy board build-tags")
	}
	if !strings.Contains(mainArt.IR, `target triple = "riscv32-esp-elf"`) || !strings.Contains(mainArt.IR, `@mmio_store32(`) {
		t.Fatalf("esp32c3 IR missing triple or mmio helper")
	}

	if canObj {
		if len(mainArt.Object) < 20 || string(mainArt.Object[:4]) != "\x7fELF" {
			t.Fatalf("esp32c3 object not valid ELF (%d bytes)", len(mainArt.Object))
		}
		if eMach := binary.LittleEndian.Uint16(mainArt.Object[18:20]); eMach != 243 {
			t.Fatalf("esp32c3 e_machine = %d, want 243 (EM_RISCV)", eMach)
		}
		if odPath, err := exec.LookPath("llvm-objdump"); err == nil {
			objPath := filepath.Join(t.TempDir(), "esp32c3.o")
			_ = os.WriteFile(objPath, mainArt.Object, 0o644)
			dis, err := exec.Command(odPath, "-d", objPath).CombinedOutput()
			if err != nil {
				t.Fatalf("llvm-objdump esp32c3.o: %v\n%s", err, dis)
			}
			disStr := string(dis)
			for _, forbid := range []string{"\tlr.w", "\tsc.w", "\tamo"} {
				if strings.Contains(disStr, forbid) {
					t.Fatalf("esp32c3 RV32IMC (-a) emitted disallowed atomic %q:\n%s", forbid, disStr)
				}
			}
		}
	}
}

// TestE2E_EmbeddedWasmMatrix_AllEmbeddedPresetsIR compiles a freestanding Go
// program to LLVM IR across every built-in bare-metal preset and representative
// targets/*.json families in parallel, emitting full clang objects only on a
// representative subset of ISA families (while QEMU/ESP32 tests cover the rest).
func TestE2E_EmbeddedWasmMatrix_AllEmbeddedPresetsIR(t *testing.T) {
	t.Parallel()
	be, drv := newPureIRDriver(t)
	targetsDir := filepath.Join("..", "..", "targets")

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/allbm\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

func sum(xs []int32) int32 {
	var s int32
	for _, v := range xs {
		s += v
	}
	return s
}

func main() {
	xs := make([]int32, 3)
	xs[0], xs[1], xs[2] = 10, 20, 12
	if sum(xs) == 42 {
		println("ok")
	}
}
`)

	cases := []struct {
		name             string
		builtin, emitObj bool
	}{
		{"thumbv6m-none-eabi", true, true}, {"thumbv7m-none-eabi", true, false},
		{"thumbv7em-none-eabi", true, false}, {"thumbv7em-none-eabihf", true, false},
		{"riscv32-none", true, false}, {"esp32c3-none", true, false},
		{"riscv64-none", true, true}, {"aarch64-none-elf", true, true},
		{"cortex-m-qemu", false, false}, {"cortex-m-mps2", false, false},
		{"cortex-m0", false, false}, {"cortex-m33", false, false},
		{"bluepill", false, false}, {"pico", false, false},
		{"microbit", false, false}, {"riscv-qemu", false, false},
		{"riscv64", false, false}, {"k210", false, false},
		{"esp32c3", false, false}, {"gameboy-advance", false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var spec *target.Spec
			var err error
			if tc.builtin {
				spec, err = target.ResolveWithTargetsDir("", "", tc.name, t.TempDir())
			} else {
				spec, err = target.ResolveWithTargetsDir("", "", tc.name, targetsDir)
			}
			if err != nil {
				t.Fatalf("Resolve(%s): %v", tc.name, err)
			}
			emitObj := tc.emitObj && probeClangForTriple(t, be, spec.EffectiveTriple())
			arts, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir: modDir, Target: spec, CRTMode: build.CRTNone,
				OptLevel: build.OptOs, GCProfile: "none", CoroMode: "none", Jobs: 1,
			}, emitObj, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s): %v", tc.name, err)
			}
			mainArt := mainPkgArtifact(t, arts, "example.com/allbm")
			assertNoHostOSLeaksInIR(t, tc.name, mainArt.IR)
			wantTriple := fmt.Sprintf(`target triple = %q`, spec.EffectiveTriple())
			if !strings.Contains(mainArt.IR, wantTriple) {
				t.Fatalf("%s IR missing %s", tc.name, wantTriple)
			}
			if emitObj && (len(mainArt.Object) < 4 || string(mainArt.Object[:4]) != "\x7fELF") {
				t.Fatalf("%s expected ELF object, got %d bytes", tc.name, len(mainArt.Object))
			}
		})
	}
}
