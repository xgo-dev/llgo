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
	const loopCarriedSrc = `package main

//go:noinline
func runLoop() bool {
	var prev *int
	for i := 0; i < 2; i++ {
		x := i
		if prev == &x {
			return true
		}
		prev = &x
	}
	return false
}

func main() {
	if runLoop() {
		panic("loop addresses aliased")
	}
	println("ZERO_IMPORT_LOOP_OK")
}
`
	const ptrPhiSrc = `package main

//go:noinline
func pickPtr(choose bool) *int {
	var p, q *int
	dst := &p
	if choose {
		dst = &q
	}
	x := 13
	*dst = &x
	return p
}

func main() {
	p := pickPtr(false)
	if p == nil || *p != 13 {
		panic("bad phi ptr")
	}
	println("ZERO_IMPORT_PHI_OK")
}
`

	const mixedPhiSrc = `package main

//go:noinline
func storeMixed(dst **int, b bool) {
	var tmp *int
	if b {
		dst = &tmp
	}
	x := 3
	*dst = &x
}

func main() {
	var out *int
	storeMixed(&out, false)
	if out == nil || *out != 3 {
		panic("bad mixed phi ptr")
	}
	println("ZERO_IMPORT_MIXED_PHI_OK")
}
`

	const indirectAliasMutSrc = `package main

var gEsc *int

//go:noinline
func mutate(a ****int) {
	**a = &gEsc
}

//go:noinline
func runMut(cond bool) {
	var tmp *int
	p := &tmp
	q := &p
	if cond {
		mutate(&q)
	}
	x := 19
	*p = &x
}

func main() {
	runMut(true)
	if gEsc == nil || *gEsc != 19 {
		panic("bad indirect alias escape")
	}
	println("ZERO_IMPORT_INDIRECT_MUT_OK")
}
`

	cases := []struct {
		name string
		src  string
		want string
	}{
		{"basic_allocs", mainSrc, "ZERO_IMPORT_ALLOC_OK"},
		{"loop_carried_addr", loopCarriedSrc, "ZERO_IMPORT_LOOP_OK"},
		{"ptr_phi_ambiguous_store", ptrPhiSrc, "ZERO_IMPORT_PHI_OK"},
		{"mixed_local_nonlocal_phi", mixedPhiSrc, "ZERO_IMPORT_MIXED_PHI_OK"},
		{"indirect_alias_call_mutation", indirectAliasMutSrc, "ZERO_IMPORT_INDIRECT_MUT_OK"},
	}

	for _, tc := range cases {
		for _, opt := range []string{"-O0", "-O2"} {
			t.Run(tc.name+"/"+opt, func(t *testing.T) {
				t.Parallel()
				workDir := t.TempDir()
				writeTestFile(t, workDir, "go.mod", "module example.com/zeroimportalloc\n\ngo 1.24\n")
				writeTestFile(t, workDir, "main.go", tc.src)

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
				if !strings.Contains(combined, tc.want) {
					t.Fatalf("%s %s missing %s: stdout=%q stderr=%q", tc.name, opt, tc.want, stdout, stderr)
				}
			})
		}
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

// TestE2E_PerPackageConverthashScopingAndOverride verifies:
//   - unscoped -gcflags=-d=converthash=qy applies to main only, not imported libraries
//   - union bisect pattern -gcflags=-d=converthash=q0+1 enables converthash
//   - a later matching -gcflags=-l replaces an earlier -gcflags=-d=converthash=qy
//   - selective bisect pattern -gcflags=-d=converthash=q0 fails explicitly
//   - on amd64, +/-qNaN sign-dependent results match Go 1.27 converthash
func TestE2E_PerPackageConverthashScopingAndOverride(t *testing.T) {
	t.Parallel()

	const helperSrc = `package helper

func ConvInlineable(x float64) uint32 {
	return uint32(x)
}
`
	const helperTestSrc = `package helper

import "testing"

func TestConverthashUnderTest(t *testing.T) {
	x := -1.0
	if got := ConvInlineable(x); got != 0 {
		t.Fatalf("ConvInlineable(-1.0) = %d, want 0", got)
	}
}
`
	const mainSrc = `package main

import (
	"example.com/cvhscope/helper"
	"math"
)

//go:noinline
func convMain(x float64) uint32 {
	return uint32(x)
}

//go:noinline
func convI32(x float64) int32 {
	return int32(x)
}

//go:noinline
func convU64(x float64) uint64 {
	return uint64(x)
}

func main() {
	x := -1.0
	posNaN := math.Float64frombits(0x7ff8000000000001)
	negNaN := math.Float64frombits(0xfff8000000000001)
	println("CONV", convMain(x), helper.ConvInlineable(x),
		convI32(posNaN), convI32(negNaN),
		convMain(posNaN), convMain(negNaN),
		convU64(posNaN), convU64(negNaN))
}
`
	workDir := t.TempDir()
	writeTestFile(t, workDir, "go.mod", "module example.com/cvhscope\n\ngo 1.24\n")
	writeTestFile(t, workDir, "helper/helper.go", helperSrc)
	writeTestFile(t, workDir, "helper/helper_test.go", helperTestSrc)
	writeTestFile(t, workDir, "main.go", mainSrc)

	buildAndRunInDir := func(t *testing.T, runDir, pkgArg, name string, gcflags ...string) string {
		t.Helper()
		binName := name
		if runtime.GOOS == "windows" {
			binName += ".exe"
		}
		binPath := filepath.Join(workDir, binName)
		args := []string{"build", "-cache-dir=" + sharedE2ECache(), "-o", binPath}
		for _, gf := range gcflags {
			args = append(args, "-gcflags="+gf)
		}
		args = append(args, pkgArg)
		stdout, stderr, err := runLLGOCommand(t, runDir, nil, args...)
		if err != nil {
			t.Fatalf("llgo %v failed: %v\nstdout=%s\nstderr=%s", args, err, stdout, stderr)
		}
		out, errOut := runNativeBinaryStreams(t, binPath)
		return strings.TrimSpace(out + errOut)
	}
	buildAndRun := func(t *testing.T, name string, gcflags ...string) string {
		return buildAndRunInDir(t, workDir, ".", name, gcflags...)
	}

	const u32Neg1Legacy = "4294967295" // 0xffffffff

	// 1. Unscoped -gcflags=-d=converthash=qy affects main only, not helper.
	outMainOnly := buildAndRun(t, "main_only", "-d=converthash=qy")
	fields := strings.Fields(outMainOnly)
	if len(fields) != 9 || fields[0] != "CONV" {
		t.Fatalf("unexpected output: %q", outMainOnly)
	}
	if fields[1] != "0" || fields[2] != u32Neg1Legacy {
		t.Fatalf("unscoped -d=converthash=qy: got main=%s helper=%s, want main=0 helper=%s",
			fields[1], fields[2], u32Neg1Legacy)
	}
	if runtime.GOARCH == "amd64" {
		wantAMD64NaN := []string{
			"2147483647",           // int32(+qNaN) == MaxInt32
			"-2147483648",          // int32(-qNaN) == MinInt32
			"4294967295",           // uint32(+qNaN) == MaxUint32
			"2147483648",           // uint32(-qNaN) == 1<<31
			"18446744073709551615", // uint64(+qNaN) == MaxUint64
			"9223372036854775808",  // uint64(-qNaN) == 1<<63
		}
		for i, want := range wantAMD64NaN {
			if fields[3+i] != want {
				t.Fatalf("amd64 converthash NaN field[%d] = %s, want %s (full=%q)", i, fields[3+i], want, outMainOnly)
			}
		}
	}

	// 2. Complete bisect union q0+1 enables converthash for main only.
	outUnion := buildAndRun(t, "union_all", "-d=converthash=q0+1")
	fUnion := strings.Fields(outUnion)
	if len(fUnion) != 9 || fUnion[1] != "0" || fUnion[2] != u32Neg1Legacy {
		t.Fatalf("-d=converthash=q0+1: got %q, want main=0 helper=%s", outUnion, u32Neg1Legacy)
	}

	// 3. Later matching -gcflags=-l replaces earlier -gcflags=-d=converthash=qy.
	outOverride := buildAndRun(t, "override_l", "-d=converthash=qy", "-l")
	fOverride := strings.Fields(outOverride)
	if len(fOverride) != 9 || fOverride[1] != u32Neg1Legacy || fOverride[2] != u32Neg1Legacy {
		t.Fatalf("-d=converthash=qy followed by -l: got %q, want both=%s", outOverride, u32Neg1Legacy)
	}

	// 4. Explicit empty -gcflags= clears earlier -gcflags=-d=converthash=qy.
	outClear := buildAndRun(t, "clear_empty", "-d=converthash=qy", "")
	fClear := strings.Fields(outClear)
	if len(fClear) != 9 || fClear[1] != u32Neg1Legacy || fClear[2] != u32Neg1Legacy {
		t.Fatalf("-d=converthash=qy followed by empty -gcflags=: got %q, want both=%s", outClear, u32Neg1Legacy)
	}

	// 5. Scoped helper -l -d=converthash=qy must not lose converthash via cross-package inlining.
	outHelperOnly := buildAndRun(t, "helper_only", "example.com/cvhscope/helper=-l -d=converthash=qy")
	fHelper := strings.Fields(outHelperOnly)
	if len(fHelper) != 9 || fHelper[1] != u32Neg1Legacy || fHelper[2] != "0" {
		t.Fatalf("helper=-l -d=converthash=qy: got %q, want main=%s helper=0", outHelperOnly, u32Neg1Legacy)
	}

	// 6. Relative . pattern invoked from helper/ building .. applies to helper, not parent main.
	outRelDot := buildAndRunInDir(t, filepath.Join(workDir, "helper"), "..", "rel_dot", ".=-d=converthash=qy")
	fRelDot := strings.Fields(outRelDot)
	if len(fRelDot) != 9 || fRelDot[1] != u32Neg1Legacy || fRelDot[2] != "0" {
		t.Fatalf("from helper/ with .=-d=converthash=qy ..: got %q, want main=%s helper=0", outRelDot, u32Neg1Legacy)
	}

	// 7. Unmatched or overridden selective bisect patterns succeed without error.
	outUnmatched := buildAndRun(t, "sel_unmatched", "nosuchpkg=-d=converthash=q0")
	if f := strings.Fields(outUnmatched); len(f) != 9 || f[1] != u32Neg1Legacy {
		t.Fatalf("nosuchpkg selective pattern unexpected output: %q", outUnmatched)
	}
	outSelOver := buildAndRun(t, "sel_overridden", "-d=converthash=q0", "-l")
	if f := strings.Fields(outSelOver); len(f) != 9 || f[1] != u32Neg1Legacy {
		t.Fatalf("overridden selective pattern unexpected output: %q", outSelOver)
	}

	// 8. Effective selective bisect pattern q0 fails explicitly.
	binBad := filepath.Join(workDir, "selective_bad")
	if runtime.GOOS == "windows" {
		binBad += ".exe"
	}
	stdout, stderr, err := runLLGOCommand(t, workDir, nil,
		"build", "-cache-dir="+sharedE2ECache(), "-o", binBad, "-gcflags=-d=converthash=q0", ".")
	if err == nil {
		t.Fatalf("expected selective -gcflags=-d=converthash=q0 to fail, succeeded: stdout=%s stderr=%s", stdout, stderr)
	}
	if !strings.Contains(stdout+stderr, "selective") {
		t.Fatalf("selective converthash error missing diagnostic: stdout=%s stderr=%s", stdout, stderr)
	}

	// 9. llgo test applies unscoped -gcflags=-d=converthash=qy to package under test.
	tOut, tErr, err := runLLGOCommand(t, workDir, nil,
		"test", "-cache-dir="+sharedE2ECache(), "-gcflags=-d=converthash=qy", "./helper")
	if err != nil {
		t.Fatalf("llgo test -gcflags=-d=converthash=qy ./helper failed: %v\nstdout=%s\nstderr=%s", err, tOut, tErr)
	}
}
