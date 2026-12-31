package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runBinStdout(t *testing.T, bin string) string {
	t.Helper()
	cmd := exec.Command(bin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run %s failed: %v\n%s", bin, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestE2E_CrossModuleGenericLoopVarGoVersion verifies cross-module generic
// instantiation loopvar semantics in both directions (go 1.27 -> go 1.21,
// go 1.21 -> go 1.22), file-level //go:build go1.xx overrides, and nested
// cross-module generic chains against stock Go at both -O0 and -O2.
func TestE2E_CrossModuleGenericLoopVarGoVersion(t *testing.T) {
	t.Parallel()
	requireClang(t)

	root := t.TempDir()
	mod121Dir := filepath.Join(root, "mod121")
	mod122Dir := filepath.Join(root, "mod122")
	modMidDir := filepath.Join(root, "modmid")
	app127Dir := filepath.Join(root, "app127")
	app121OverrideDir := filepath.Join(root, "app121ov")
	app121CrossDir := filepath.Join(root, "app121cross")

	writeTestFile(t, mod121Dir, "go.mod", "module example.com/mod121\n\ngo 1.21\n")
	writeTestFile(t, mod121Dir, "lib.go", `package mod121

func CollectRange[T any](xs []T) []func() T {
	var out []func() T
	for _, v := range xs {
		out = append(out, func() T { return v })
	}
	return out
}

func CollectFor[T any](xs []T) []func() int {
	var out []func() int
	for i := 0; i < len(xs); i++ {
		out = append(out, func() int { return i })
	}
	return out
}
`)
	writeTestFile(t, mod121Dir, "override122.go", `//go:build go1.22

package mod121

func CollectOverride122[T any](xs []T) []func() T {
	var out []func() T
	for _, v := range xs {
		out = append(out, func() T { return v })
	}
	return out
}
`)

	writeTestFile(t, mod122Dir, "go.mod", "module example.com/mod122\n\ngo 1.22\n")
	writeTestFile(t, mod122Dir, "lib.go", `package mod122

func CollectRange[T any](xs []T) []func() T {
	var out []func() T
	for _, v := range xs {
		out = append(out, func() T { return v })
	}
	return out
}

func CollectFor[T any](xs []T) []func() int {
	var out []func() int
	for i := 0; i < len(xs); i++ {
		out = append(out, func() int { return i })
	}
	return out
}
`)
	writeTestFile(t, mod122Dir, "override121.go", `//go:build go1.21

package mod122

func CollectOverride121[T any](xs []T) []func() T {
	var out []func() T
	for _, v := range xs {
		out = append(out, func() T { return v })
	}
	return out
}
`)

	writeTestFile(t, modMidDir, "go.mod", fmt.Sprintf(
		"module example.com/modmid\n\ngo 1.21\n\nrequire example.com/mod122 v0.0.0\n\nreplace example.com/mod122 => %s\n",
		filepath.ToSlash(mod122Dir),
	))
	writeTestFile(t, modMidDir, "mid.go", `package modmid

import "example.com/mod122"

func Nested[T any](xs []T) ([]func() T, []func() T) {
	var local []func() T
	for _, v := range xs {
		local = append(local, func() T { return v })
	}
	return local, mod122.CollectRange(xs)
}
`)

	appFullSrc := `package main

import (
	"fmt"

	"example.com/mod121"
	"example.com/mod122"
	"example.com/modmid"
)

func evalAll(fns []func() int) []int {
	out := make([]int, len(fns))
	for i, fn := range fns {
		out[i] = fn()
	}
	return out
}

func main() {
	xs := []int{1, 2, 3}
	fmt.Println("mod121.range:", evalAll(mod121.CollectRange(xs)))
	fmt.Println("mod121.for:", evalAll(mod121.CollectFor(xs)))
	fmt.Println("mod121.ov122:", evalAll(mod121.CollectOverride122(xs)))
	fmt.Println("mod122.range:", evalAll(mod122.CollectRange(xs)))
	fmt.Println("mod122.for:", evalAll(mod122.CollectFor(xs)))
	fmt.Println("mod122.ov121:", evalAll(mod122.CollectOverride121(xs)))
	midLocal, midNested := modmid.Nested(xs)
	fmt.Println("mid.local121:", evalAll(midLocal))
	fmt.Println("mid.nested122:", evalAll(midNested))
}
`
	writeTestFile(t, app127Dir, "go.mod", fmt.Sprintf(
		"module example.com/app127\n\ngo 1.27\n\nrequire (\n\texample.com/mod121 v0.0.0\n\texample.com/mod122 v0.0.0\n\texample.com/modmid v0.0.0\n)\n\nreplace (\n\texample.com/mod121 => %s\n\texample.com/mod122 => %s\n\texample.com/modmid => %s\n)\n",
		filepath.ToSlash(mod121Dir), filepath.ToSlash(mod122Dir), filepath.ToSlash(modMidDir),
	))
	writeTestFile(t, app127Dir, "main.go", appFullSrc)

	// go 1.21 caller calling go 1.21 dep containing //go:build go1.22 override (valid under stock go 1.21 MVS).
	writeTestFile(t, app121OverrideDir, "go.mod", fmt.Sprintf(
		"module example.com/app121ov\n\ngo 1.21\n\nrequire example.com/mod121 v0.0.0\n\nreplace example.com/mod121 => %s\n",
		filepath.ToSlash(mod121Dir),
	))
	writeTestFile(t, app121OverrideDir, "main.go", `package main

import (
	"fmt"

	"example.com/mod121"
)

func evalAll(fns []func() int) []int {
	out := make([]int, len(fns))
	for i, fn := range fns {
		out[i] = fn()
	}
	return out
}

func main() {
	xs := []int{1, 2, 3}
	fmt.Println("mod121.range:", evalAll(mod121.CollectRange(xs)))
	fmt.Println("mod121.ov122:", evalAll(mod121.CollectOverride122(xs)))
}
`)

	// go 1.21 caller directly importing go 1.22 dep (tests reverse module direction directly in LLGo).
	writeTestFile(t, app121CrossDir, "go.mod", fmt.Sprintf(
		"module example.com/app121cross\n\ngo 1.21\n\nrequire example.com/mod122 v0.0.0\n\nreplace example.com/mod122 => %s\n",
		filepath.ToSlash(mod122Dir),
	))
	writeTestFile(t, app121CrossDir, "main.go", `package main

import (
	"fmt"

	"example.com/mod122"
)

func evalAll(fns []func() int) []int {
	out := make([]int, len(fns))
	for i, fn := range fns {
		out[i] = fn()
	}
	return out
}

func main() {
	xs := []int{1, 2, 3}
	fmt.Println("mod122.range:", evalAll(mod122.CollectRange(xs)))
	fmt.Println("mod122.for:", evalAll(mod122.CollectFor(xs)))
	fmt.Println("mod122.ov121:", evalAll(mod122.CollectOverride121(xs)))
}
`)

	t.Run("caller_go127", func(t *testing.T) {
		t.Parallel()
		want := strings.Join([]string{
			"mod121.range: [3 3 3]",
			"mod121.for: [3 3 3]",
			"mod121.ov122: [1 2 3]",
			"mod122.range: [1 2 3]",
			"mod122.for: [0 1 2]",
			"mod122.ov121: [3 3 3]",
			"mid.local121: [3 3 3]",
			"mid.nested122: [1 2 3]",
		}, "\n")
		goCmd := exec.Command("go", "run", ".")
		goCmd.Dir = app127Dir
		goCmd.Env = append(goCmd.Environ(), "GOWORK=off")
		goOut, err := goCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("stock go run failed: %v\n%s", err, goOut)
		}
		stock := strings.TrimSpace(string(goOut))
		if stock != want {
			t.Fatalf("stock go output mismatch:\ngot:\n%s\nwant:\n%s", stock, want)
		}
		for _, opt := range []string{"-O0", "-O2"} {
			bin, _ := llgoBuild(t, buildOpts{
				Dir:    app127Dir,
				Output: filepath.Join(t.TempDir(), "app127"+opt),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			if got := runBinStdout(t, bin); got != stock {
				t.Fatalf("app127 (%s) mismatch:\ngot:\n%s\nwant:\n%s", opt, got, stock)
			}
		}
	})

	t.Run("caller_go121_file_override_go122", func(t *testing.T) {
		t.Parallel()
		want := "mod121.range: [3 3 3]\nmod121.ov122: [1 2 3]"
		goCmd := exec.Command("go", "run", ".")
		goCmd.Dir = app121OverrideDir
		goCmd.Env = append(goCmd.Environ(), "GOWORK=off")
		goOut, err := goCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("stock go run failed: %v\n%s", err, goOut)
		}
		stock := strings.TrimSpace(string(goOut))
		if stock != want {
			t.Fatalf("stock go output mismatch:\ngot:\n%s\nwant:\n%s", stock, want)
		}
		for _, opt := range []string{"-O0", "-O2"} {
			bin, _ := llgoBuild(t, buildOpts{
				Dir:    app121OverrideDir,
				Output: filepath.Join(t.TempDir(), "app121ov"+opt),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			if got := runBinStdout(t, bin); got != stock {
				t.Fatalf("app121ov (%s) mismatch:\ngot:\n%s\nwant:\n%s", opt, got, stock)
			}
		}
	})

	t.Run("caller_go121_imports_go122", func(t *testing.T) {
		t.Parallel()
		want := "mod122.range: [1 2 3]\nmod122.for: [0 1 2]\nmod122.ov121: [3 3 3]"
		for _, opt := range []string{"-O0", "-O2"} {
			bin, _ := llgoBuild(t, buildOpts{
				Dir:    app121CrossDir,
				Output: filepath.Join(t.TempDir(), "app121cross"+opt),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			if got := runBinStdout(t, bin); got != want {
				t.Fatalf("app121cross (%s) mismatch:\ngot:\n%s\nwant:\n%s", opt, got, want)
			}
		}
	})

	t.Run("dep_go117_with_go118_generics_and_untagged_var", func(t *testing.T) {
		t.Parallel()
		dep117Dir := filepath.Join(root, "dep117")
		app117Dir := filepath.Join(root, "app117")

		writeTestFile(t, dep117Dir, "go.mod", "module example.com/dep117\n\ngo 1.17\n")
		writeTestFile(t, dep117Dir, "gen.go", `//go:build go1.18

package dep117

type Box[T any] struct{ V T }

func makeBox() Box[int] { return Box[int]{V: 42} }

func Read[T any](xs []T) ([]func() T, int) {
	var out []func() T
	for _, v := range xs {
		out = append(out, func() T { return v })
	}
	return out, cached.V
}
`)
		writeTestFile(t, dep117Dir, "cache.go", `package dep117

var cached = makeBox()
`)

		writeTestFile(t, app117Dir, "go.mod", fmt.Sprintf(
			"module example.com/app117\n\ngo 1.27\n\nrequire example.com/dep117 v0.0.0\n\nreplace example.com/dep117 => %s\n",
			filepath.ToSlash(dep117Dir),
		))
		writeTestFile(t, app117Dir, "main.go", `package main

import (
	"fmt"

	"example.com/dep117"
)

func main() {
	fns, v := dep117.Read([]int{1, 2, 3})
	out := make([]int, len(fns))
	for i, fn := range fns {
		out[i] = fn()
	}
	fmt.Println("dep117:", out, v)
}
`)

		goCmd := exec.Command("go", "run", ".")
		goCmd.Dir = app117Dir
		goCmd.Env = append(goCmd.Environ(), "GOWORK=off")
		goOut, err := goCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("stock go run failed: %v\n%s", err, goOut)
		}
		stock := strings.TrimSpace(string(goOut))
		if stock != "dep117: [3 3 3] 42" {
			t.Fatalf("stock go output = %q, want \"dep117: [3 3 3] 42\"", stock)
		}
		for _, opt := range []string{"-O0", "-O2"} {
			bin, _ := llgoBuild(t, buildOpts{
				Dir:    app117Dir,
				Output: filepath.Join(t.TempDir(), "app117"+opt),
				Opt:    opt,
				GC:     "precise",
				Coro:   "stackless",
			})
			if got := runBinStdout(t, bin); got != stock {
				t.Fatalf("app117 (%s) mismatch:\ngot:\n%s\nwant:\n%s", opt, got, stock)
			}
		}
	})
}

// TestE2E_CortexM3_32BitMakeAndIndexBounds builds bare-metal thumbv7m
// (Cortex-M3, 32-bit int) firmware images exercising negative and overflowing
// 64-bit make(slice/chan/map) and slice indexing/slicing bounds checks, and
// executes each under qemu-system-arm when available locally.
func TestE2E_CortexM3_32BitMakeAndIndexBounds(t *testing.T) {
	t.Parallel()

	_, canObj := probeClangForTriple(t, "thumbv7m-none-eabi")
	lldPath, _ := exec.LookPath("ld.lld")
	qemuArm, _ := exec.LookPath("qemu-system-arm")
	if !canObj || lldPath == "" || qemuArm == "" {
		t.Skip("clang(thumb)/ld.lld/qemu-system-arm unavailable")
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
	const cmBoardC = `void mmio_store8(volatile unsigned char *p, unsigned char v) { *p = v; }`
	makeProg := func(body string) string {
		return fmt.Sprintf(`package main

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

var sinkSlice []byte
var sinkChan chan byte
var sinkByte byte

func main() {
	neg4G := int64(-4294967296)
	pos4G := int64(1) << 32
	u4G := uint64(1) << 32
	_ = neg4G
	_ = pos4G
	_ = u4G
%s
}
`, body)
	}

	cases := []struct {
		name       string
		body       string
		wantPanic  bool
		wantSubstr string
	}{
		{
			name: "valid_and_map_overflow",
			body: `
	m1 := make(map[int]int, neg4G)
	m2 := make(map[int]int, pos4G+100000000)
	okSl := make([]byte, int64(4))
	okCh := make(chan byte, int64(2))
	base := []byte{10, 20, 30, 40}
	if len(m1) != 0 || len(m2) != 0 || len(okSl) != 4 || cap(okCh) != 2 || base[int64(2)] != 30 || len(base[int64(1):int64(3):int64(4)]) != 2 {
		semihostExit(17)
	}
	println("CM3-MAKE32-OK", len(okSl), cap(okCh))
	semihostExit(0)
`,
			wantPanic:  false,
			wantSubstr: "CM3-MAKE32-OK 4 2",
		},
		{
			name:       "slice_neg4g",
			body:       `sinkSlice = make([]byte, neg4G); println("NO-PANIC", len(sinkSlice)); semihostExit(0)`,
			wantPanic:  true,
			wantSubstr: "makeslice: len out of range",
		},
		{
			name:       "slice_cap_neg4g",
			body:       `sinkSlice = make([]byte, 0, neg4G); println("NO-PANIC", cap(sinkSlice)); semihostExit(0)`,
			wantPanic:  true,
			wantSubstr: "makeslice: cap out of range",
		},
		{
			name:       "slice_pos4g",
			body:       `sinkSlice = make([]byte, pos4G); println("NO-PANIC", len(sinkSlice)); semihostExit(0)`,
			wantPanic:  true,
			wantSubstr: "makeslice: len out of range",
		},
		{
			name:       "slice_u4g",
			body:       `sinkSlice = make([]byte, u4G); println("NO-PANIC", len(sinkSlice)); semihostExit(0)`,
			wantPanic:  true,
			wantSubstr: "makeslice: len out of range",
		},
		{
			name:       "slice_stack_neg4g_plus4",
			body:       `s := make([]byte, neg4G+4, 8); println("NO-PANIC", len(s)); semihostExit(0)`,
			wantPanic:  true,
			wantSubstr: "makeslice: len out of range",
		},
		{
			name:       "chan_neg4g",
			body:       `sinkChan = make(chan byte, neg4G); println("NO-PANIC", cap(sinkChan)); semihostExit(0)`,
			wantPanic:  true,
			wantSubstr: "makechan: size out of range",
		},
		{
			name:       "chan_u4g",
			body:       `sinkChan = make(chan byte, u4G); println("NO-PANIC", cap(sinkChan)); semihostExit(0)`,
			wantPanic:  true,
			wantSubstr: "makechan: size out of range",
		},
		{
			name:       "idx_neg4g",
			body:       `base := []byte{1, 2, 3}; sinkByte = base[neg4G]; println("NO-PANIC", sinkByte); semihostExit(0)`,
			wantPanic:  true,
			wantSubstr: "index out of range",
		},
		{
			name:       "slice_sub_u4g",
			body:       `base := []byte{1, 2, 3}; sinkSlice = base[0:u4G]; println("NO-PANIC", len(sinkSlice)); semihostExit(0)`,
			wantPanic:  true,
			wantSubstr: "slice bounds out of range",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workDir := t.TempDir()
			writeTestFile(t, workDir, "go.mod", "module example.com/cm3make32\n\ngo 1.24\n")
			writeTestFile(t, workDir, "main.go", makeProg(tc.body))
			writeTestFile(t, workDir, "board.c", cmBoardC)
			ldPath := writeTestFile(t, workDir, "board.ld", cmLD)
			writeTestFile(t, workDir, "start.S", cmStart)

			elfPath := filepath.Join(workDir, tc.name+".elf")
			llgoBuild(t, buildOpts{
				Dir:          workDir,
				Output:       elfPath,
				Target:       "thumbv7m-none-eabi",
				LinkerScript: ldPath,
				Opt:          "-O2",
				GC:           "none",
				Coro:         "none",
			})

			qctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			qcmd := exec.CommandContext(qctx, qemuArm,
				"-machine", "lm3s6965evb", "-semihosting", "-nographic", "-kernel", elfPath,
			)
			var stdout, stderr bytes.Buffer
			qcmd.Stdout = &stdout
			qcmd.Stderr = &stderr
			err := qcmd.Run()
			combined := stdout.String() + stderr.String()
			if qctx.Err() != nil {
				t.Fatalf("%s: qemu-system-arm timed out: %v\noutput=%q", tc.name, qctx.Err(), combined)
			}
			if tc.wantPanic {
				if err == nil {
					t.Fatalf("%s: expected non-zero panic exit, got exit 0; output=%q", tc.name, combined)
				}
			} else if err != nil {
				t.Fatalf("%s: unexpected qemu failure: %v\noutput=%q", tc.name, err, combined)
			}
			if !strings.Contains(combined, tc.wantSubstr) {
				t.Fatalf("%s: output=%q, want substring %q", tc.name, combined, tc.wantSubstr)
			}
			t.Logf("Cortex-M3 QEMU %s PASS: %q", tc.name, strings.TrimSpace(combined))
		})
	}
}
