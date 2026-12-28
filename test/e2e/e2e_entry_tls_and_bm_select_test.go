package e2e

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestE2E_ZeroImportMainAllocatesCleanlyAtO0AndO2 verifies that a minimal
// zero-import package main that allocates escaping structs, slices, maps,
// strings, and large buffers runs cleanly at both -O0 and -O2 without
// dereferencing an uninitialized dummy_tls slot.
func TestE2E_ZeroImportMainAllocatesCleanlyAtO0AndO2(t *testing.T) {
	t.Parallel()

	const mainSrc = `package main

type T struct {
	a, b, c, d int32
	e, f, g, h int16
	i          int32
}

//go:noinline
func newT() T {
	return T{a: 1, b: 2, c: 3, d: 4, e: 5, f: 6, g: 7, h: 8, i: 9}
}

//go:noinline
func allocStruct() *T {
	t := newT()
	return &t
}

//go:noinline
func allocSlice(n int) []int {
	s := make([]int, n)
	for i := range s {
		s[i] = i + 1
	}
	return s
}

//go:noinline
func allocMap() map[string]int {
	m := make(map[string]int)
	m["alpha"] = 10
	m["beta"] = 32
	return m
}

//go:noinline
func allocString(a, b string) string {
	return a + "-" + b
}

//go:noinline
func allocLarge() byte {
	var big [70000]byte
	big[0] = 3
	big[69999] = 4
	return big[0] + big[69999]
}

func main() {
	p := allocStruct()
	if p.a+p.i != 10 {
		panic("bad struct")
	}
	s := allocSlice(16)
	sum := 0
	for _, v := range s {
		sum += v
	}
	if sum != 136 {
		panic("bad slice")
	}
	m := allocMap()
	if m["alpha"]+m["beta"] != 42 {
		panic("bad map")
	}
	if allocString("zero", "import") != "zero-import" {
		panic("bad string")
	}
	if allocLarge() != 7 {
		panic("bad large")
	}
	println("ZERO_IMPORT_ALLOC_OK")
}
`

	for _, opt := range []string{"-O0", "-O2"} {
		t.Run(opt, func(t *testing.T) {
			t.Parallel()
			workDir := t.TempDir()
			writeTestFile(t, workDir, "go.mod", "module example.com/zeroimportalloc\n\ngo 1.24\n")
			writeTestFile(t, workDir, "main.go", mainSrc)

			binName := "prog"
			if runtime.GOOS == "windows" {
				binName += ".exe"
			}
			binPath := filepath.Join(workDir, binName)
			llgoBuild(t, buildOpts{
				Dir:    workDir,
				Output: binPath,
				Opt:    opt,
			})
			stdout, stderr := runNativeBinaryStreams(t, binPath)
			combined := stdout + stderr
			if !strings.Contains(combined, "ZERO_IMPORT_ALLOC_OK") {
				t.Fatalf("%s missing ZERO_IMPORT_ALLOC_OK: stdout=%q stderr=%q", opt, stdout, stderr)
			}
		})
	}
}

// TestE2E_BareMetalSelectUniformOver16Cases_CortexM3QEMU verifies that
// bare-metal select randomization with >16 cases (2 ready closed channels + 15
// nil channels, and 3 ready channels + 21 nil channels) selects uniformly on
// real Cortex-M3 firmware under qemu-system-arm.
func TestE2E_BareMetalSelectUniformOver16Cases_CortexM3QEMU(t *testing.T) {
	t.Parallel()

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
  bl main
  movs r0, #0
  bl semihost_exit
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
`
	const goSrc = `package main

import "unsafe"

//go:linkname vstore8 C.mmio_store8
func vstore8(addr *uint8, val uint8)

//go:linkname semihostExit C.semihost_exit
func semihostExit(code int32)

//go:linkname bmWrite C.llgo_baremetal_write
func bmWrite(fd uintptr, p unsafe.Pointer, n int32) int32 {
	_ = fd
	for i := int32(0); i < n; i++ {
		vstore8((*uint8)(unsafe.Pointer(uintptr(0x4000C000))), *(*byte)(unsafe.Add(p, uintptr(i))))
	}
	return n
}

//go:linkname bmAbort C.llgo_baremetal_abort
func bmAbort(code int32) { semihostExit(code) }

func main() {
	a := make(chan int)
	b := make(chan int)
	c := make(chan int)
	close(a)
	close(b)
	close(c)
	var ch chan int

	var ca, cb int
	for i := 0; i < 17000; i++ {
		select {
		case <-a:
			ca++
		case <-b:
			cb++
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		}
	}

	var x, y, z int
	for i := 0; i < 18000; i++ {
		select {
		case <-ch:
		case <-ch:
		case <-a:
			x++
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-b:
			y++
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-ch:
		case <-c:
			z++
		}
	}

	println("SEL17", ca, cb)
	println("SEL24", x, y, z)
	semihostExit(0)
}
`
	lldPath, _ := exec.LookPath("ld.lld")
	qemuArm, _ := exec.LookPath("qemu-system-arm")
	_, canObj := probeClangForTriple(t, "thumbv7m-none-eabi")
	if !canObj || lldPath == "" || qemuArm == "" {
		t.Skip("clang(thumb)/ld.lld/qemu-system-arm unavailable")
	}

	workDir := t.TempDir()
	writeTestFile(t, workDir, "go.mod", "module example.com/bmsel\n\ngo 1.24\n")
	writeTestFile(t, workDir, "main.go", goSrc)
	writeTestFile(t, workDir, "board.c", cmBoardC)
	ldPath := writeTestFile(t, workDir, "board.ld", cmLD)
	writeTestFile(t, workDir, "start.S", cmStart)

	elfPath := filepath.Join(workDir, "bmsel.elf")
	llgoBuild(t, buildOpts{
		Dir:          workDir,
		Target:       "thumbv7m-none-eabi",
		LinkerScript: ldPath,
		Opt:          "-O2",
		GC:           "none",
		Coro:         "none",
		Output:       elfPath,
	})

	qctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	qcmd := exec.CommandContext(qctx, qemuArm,
		"-machine", "lm3s6965evb", "-semihosting", "-nographic", "-kernel", elfPath,
	)
	var stdout, stderr bytes.Buffer
	qcmd.Stdout = &stdout
	qcmd.Stderr = &stderr
	if err := qcmd.Run(); err != nil {
		t.Fatalf("qemu-system-arm failed: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
	}

	combined := stdout.String() + "\n" + stderr.String()
	var got17, got24 []int
	for _, line := range strings.Split(combined, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "SEL17" {
			a, err1 := strconv.Atoi(fields[1])
			b, err2 := strconv.Atoi(fields[2])
			if err1 == nil && err2 == nil {
				got17 = []int{a, b}
			}
		} else if len(fields) == 4 && fields[0] == "SEL24" {
			x, err1 := strconv.Atoi(fields[1])
			y, err2 := strconv.Atoi(fields[2])
			z, err3 := strconv.Atoi(fields[3])
			if err1 == nil && err2 == nil && err3 == nil {
				got24 = []int{x, y, z}
			}
		}
	}
	if len(got17) != 2 {
		t.Fatalf("missing SEL17 counts in QEMU output:\n%s", combined)
	}
	if got17[0]+got17[1] != 17000 {
		t.Fatalf("SEL17 sum = %d, want 17000 (%v)", got17[0]+got17[1], got17)
	}
	for i, c := range got17 {
		if c < 7800 || c > 9200 {
			t.Fatalf("SEL17 biased selection: counts=%v (idx %d=%d outside [7800, 9200])", got17, i, c)
		}
	}
	if len(got24) != 3 {
		t.Fatalf("missing SEL24 counts in QEMU output:\n%s", combined)
	}
	if got24[0]+got24[1]+got24[2] != 18000 {
		t.Fatalf("SEL24 sum = %d, want 18000 (%v)", got24[0]+got24[1]+got24[2], got24)
	}
	for i, c := range got24 {
		if c < 5300 || c > 6700 {
			t.Fatalf("SEL24 biased selection: counts=%v (idx %d=%d outside [5300, 6700])", got24, i, c)
		}
	}
	t.Logf("Cortex-M3 QEMU uniform select PASS: SEL17=%v SEL24=%v", got17, got24)
}
