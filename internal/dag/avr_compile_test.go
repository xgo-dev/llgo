package dag_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
)

func TestAVRIntWidthCompileAndIR(t *testing.T) {
	_, be := requireNativeToolchain(t)
	if !be.SupportsIR21Clang() {
		t.Skip("AVR E2E compile test requires LLVM >= 21 clang with AVR backend")
	}

	tmpDir := t.TempDir()
	writeTestFile(t, tmpDir, "go.mod", "module avrtest\n\ngo 1.24\n")

	repros := []struct {
		name      string
		src       string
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
	}

	for _, r := range repros {
		writeTestFile(t, tmpDir, filepath.Join(r.name, "main.go"), r.src)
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
				raw, err := os.ReadFile(outPath)
				if err != nil {
					t.Fatalf("ReadFile(%s): %v", outPath, err)
				}
				// Verify ELF magic + EM_AVR (e_machine == 83 == 0x0053 little-endian at offset 18).
				if len(raw) < 20 || !bytes.Equal(raw[:4], []byte{0x7f, 'E', 'L', 'F'}) {
					t.Fatalf("Build(%s, %s, -%s): output is not an ELF file", targetName, r.name, oc.label)
				}
				eMachine := uint16(raw[18]) | uint16(raw[19])<<8
				if eMachine != 83 {
					t.Fatalf("Build(%s, %s, -%s): ELF e_machine = %d, want 83 (EM_AVR)", targetName, r.name, oc.label, eMachine)
				}
			}
		}
	}
}
