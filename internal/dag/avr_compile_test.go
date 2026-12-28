package dag_test

import (
	"bytes"
	"context"
	"debug/elf"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
)

func requireAVRClangBackend(t *testing.T, clangPath string) {
	t.Helper()
	const probeIR = `target datalayout = "e-P1-p:16:8-i8:8-i16:8-i32:8-i64:8-f32:8-f64:8-n8:16-a:8"
target triple = "avr-unknown-unknown"
define void @avr_probe() { ret void }
`
	cmd := exec.Command(clangPath, "--target=avr", "-mmcu=atmega328p", "-x", "ir", "-c", "-o", filepath.Join(t.TempDir(), "probe.o"), "-")
	cmd.Stdin = strings.NewReader(probeIR)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.String()
		if strings.Contains(msg, "unable to create target") ||
			strings.Contains(msg, "No available targets are compatible") ||
			strings.Contains(msg, "unsupported target") {
			t.Skipf("local clang lacks AVR target backend: %s", strings.TrimSpace(msg))
		}
		t.Fatalf("AVR clang probe failed unexpectedly: %v\n%s", err, msg)
	}
}

func TestAVRIntWidthCompileAndIR(t *testing.T) {
	_, be := requireNativeToolchain(t)
	requireAVRClangBackend(t, be.ClangPath())

	tmpDir := t.TempDir()
	writeTestFile(t, tmpDir, "go.mod", "module avrtest\n\ngo 1.24\n")
	writeTestFile(t, tmpDir, "dep/dep.go", "package dep\n\n//go:noinline\nfunc Inc(a int) int { return a + 1 }\n")

	repros := []struct {
		name      string
		src       string
		extraC    string
		irMatches []string
	}{
		{
			name: "const_65536",
			src:  "package main\n\nconst x int = 65536\n\nfunc main() { println(x) }\n",
			irMatches: []string{
				"i32 65536",
				`@"runtime.printint"`,
			},
		},
		{
			name: "unsafe_sizeof",
			src:  "package main\n\nimport \"unsafe\"\n\nfunc main() { println(unsafe.Sizeof(int(0)), unsafe.Sizeof(uint(0))) }\n",
			irMatches: []string{
				"zext i32 4 to i64",
				`@"runtime.printuint"`,
			},
		},
		{
			name: "imported_funcval",
			src: `package main

import "avrtest/dep"

var fn func(int) int = dep.Inc

func main() { println(fn(41)) }
`,
			irMatches: []string{
				`addrspacecast (ptr addrspace(1) @"avrtest/dep.Inc" to ptr)`,
			},
		},
		{
			name: "sibling_c_mmcu",
			src: `package main

//go:linkname avrCAdd C.avr_c_add
func avrCAdd(a, b int16) int16

func main() { println(int(avrCAdd(20, 22))) }
`,
			extraC: `#include <stdint.h>
int16_t avr_c_add(int16_t a, int16_t b) { return a + b; }
`,
			irMatches: []string{
				`@avr_c_add`,
			},
		},
	}

	for _, r := range repros {
		writeTestFile(t, tmpDir, filepath.Join(r.name, "main.go"), r.src)
		if r.extraC != "" {
			writeTestFile(t, tmpDir, filepath.Join(r.name, "helper.c"), r.extraC)
		}
	}

	drv := newTestDriver(t, be, sharedE2ECache(t))
	for _, targetName := range []string{"atmega328p", "arduino"} {
		spec, err := target.Resolve("", "", targetName)
		if err != nil {
			t.Fatalf("target.Resolve(%q): %v", targetName, err)
		}
		if spec.PtrSize() != 2 || spec.WordSize() != 4 {
			t.Fatalf("%s: PtrSize=%d WordSize=%d, want 2/4", targetName, spec.PtrSize(), spec.WordSize())
		}
		for _, r := range repros {
			pkgPattern := "./" + r.name
			arts, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir:      tmpDir,
				Target:   spec,
				OptLevel: build.OptO0,
			}, false, pkgPattern)
			if err != nil {
				t.Fatalf("InspectPackages(%s, %s): %v", targetName, r.name, err)
			}
			var mainIR string
			for _, art := range arts {
				if strings.Contains(art.IR, `define void @"main.main"`) {
					mainIR = art.IR
					break
				}
			}
			if mainIR == "" {
				t.Fatalf("InspectPackages(%s, %s): missing main.main IR", targetName, r.name)
			}
			for _, want := range r.irMatches {
				if !strings.Contains(mainIR, want) {
					t.Errorf("InspectPackages(%s, %s): IR missing %q", targetName, r.name, want)
				}
			}

			for _, oc := range []struct {
				label string
				opt   build.OptLevel
			}{
				{"O0", build.OptO0},
				{"O2", build.OptO2},
			} {
				outPath := filepath.Join(tmpDir, targetName+"_"+r.name+"_"+oc.label+".elf")
				if _, err := drv.Build(context.Background(), build.Config{
					Dir:        tmpDir,
					Target:     spec,
					OutputPath: outPath,
					OptLevel:   oc.opt,
				}, pkgPattern); err != nil {
					t.Fatalf("Build(%s, %s, -%s): %v", targetName, r.name, oc.label, err)
				}
				ef, err := elf.Open(outPath)
				if err != nil {
					t.Fatalf("elf.Open(%s): %v", outPath, err)
				}
				if ef.Machine != elf.EM_AVR {
					ef.Close()
					t.Fatalf("Build(%s, %s, -%s): ELF e_machine = %v, want EM_AVR", targetName, r.name, oc.label, ef.Machine)
				}
				// Verify board startup ExtraFiles placed the AVR interrupt vector table
				// at flash address 0 with `jmp __vector_RESET` (0x940c, resetWordAddr)
				// as vector 0.
				syms, serr := ef.Symbols()
				if serr != nil {
					ef.Close()
					t.Fatalf("elf.Symbols(%s): %v", outPath, serr)
				}
				var resetAddr uint64
				foundReset := false
				for _, sym := range syms {
					if sym.Name == "__vector_RESET" {
						resetAddr = sym.Value
						foundReset = true
						break
					}
				}
				textSec := ef.Section(".text")
				var textBytes []byte
				if textSec != nil {
					textBytes, _ = textSec.Data()
				}
				ef.Close()
				if !foundReset || resetAddr == 0 || textSec == nil || textSec.Addr != 0 || len(textBytes) < 4 {
					t.Fatalf("Build(%s, %s, -%s): missing AVR reset vector startup (reset=%v@%#x text=%v)",
						targetName, r.name, oc.label, foundReset, resetAddr, textSec)
				}
				// AVR `jmp k` opcode at address 0: 0x0c, 0x94, lo8(k), hi8(k) where k = resetAddr / 2.
				gotOp := uint16(textBytes[0]) | uint16(textBytes[1])<<8
				gotTarget := uint16(textBytes[2]) | uint16(textBytes[3])<<8
				wantTarget := uint16(resetAddr / 2)
				if gotOp != 0x940c || gotTarget != wantTarget {
					t.Fatalf("Build(%s, %s, -%s): flash[0..4] = (%#04x, %#04x), want jmp __vector_RESET (0x940c, %#04x)",
						targetName, r.name, oc.label, gotOp, gotTarget, wantTarget)
				}
			}
		}
	}
}
