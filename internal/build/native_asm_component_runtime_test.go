//go:build (darwin || linux) && (amd64 || arm64)

package build

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPlan9AsmNativeComponentOriginalGo(t *testing.T) {
	for _, slots := range []int{4, 2000} {
		t.Run(strconv.Itoa(slots), func(t *testing.T) {
			for _, layout := range []struct {
				name  string
				split bool
			}{{"inlineDATA", false}, {"splitDATA", true}} {
				t.Run(layout.name, func(t *testing.T) {
					files := nativeComponentTableFiles(t, slots)
					nativeComponentDataLayout(t, files, layout.split)
					directory := nativeAddressFixtureWrite(t, files)
					binary := filepath.Join(t.TempDir(), "original")
					command := abi0FixtureCommand(t, 2*time.Minute, filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-p=1", "-mod=readonly", "-o", binary, ".")
					command.Dir = directory
					command.Env = withEnv(os.Environ(), "GOROOT="+runtime.GOROOT(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=", "CGO_ENABLED=0", "GOPROXY=off")
					if output, err := command.CombinedOutput(); err != nil {
						t.Fatalf("complete original Go component package/assembly/link: %v\n%s", err, output)
					}
					output, err := abi0FixtureCommand(t, 10*time.Second, binary).CombinedOutput()
					if err != nil || strings.TrimSpace(string(output)) != "native component addresses verified" {
						t.Fatalf("original Go component address observation: %v\n%s", err, output)
					}
				})
			}
		})
	}
}

func TestPlan9AsmNativeComponentLinkedGoObservation(t *testing.T) {
	for _, slots := range []int{4, 2000} {
		t.Run(strconv.Itoa(slots), func(t *testing.T) {
			for _, layout := range []struct {
				name  string
				split bool
			}{{"inlineDATA", false}, {"splitDATA", true}} {
				t.Run(layout.name, func(t *testing.T) {
					files := nativeComponentTableFiles(t, slots)
					nativeComponentDataLayout(t, files, layout.split)
					directory := nativeAddressFixtureWrite(t, files)
					conf := NewDefaultConf(ModeBuild)
					conf.OutFile = filepath.Join(t.TempDir(), "translated")
					if _, err := Build(Invocation{Dir: directory, Args: []string{"."}, Config: conf}); err != nil {
						t.Fatalf("LLGo component assembly objects/link: %v", err)
					}
					output, err := abi0FixtureCommand(t, 10*time.Second, conf.OutFile).CombinedOutput()
					if err != nil || strings.TrimSpace(string(output)) != "native component addresses verified" {
						t.Fatalf("translated component address observation: %v\n%s", err, output)
					}
				})
			}
		})
	}
}

func TestPlan9AsmFileLocalGlobals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		native bool
	}{{"typed", false}, {"native", true}} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"go.mod": "module example.com/localglobals\n\ngo 1.24\n",
				"main.go": `package main
import "unsafe"
type Box[T any] = struct{ Value T }
type Concrete = Box[uint64]
const leftValue, rightValue = 17, 93
var left, right uintptr
func main() {
	println(*(*int64)(unsafe.Pointer(left)), *(*int64)(unsafe.Pointer(right)))
}
`,
			}
			for _, name := range []string{"left", "right"} {
				source := fmt.Sprintf(`#include "textflag.h"
#include "go_asm.h"
DATA table<>+0(SB)/8, $const_%[1]sValue
GLOBL table<>(SB), RODATA|NOPTR, $8
DATA ·%[1]s(SB)/8, $table<>(SB)
GLOBL ·%[1]s(SB), NOPTR, $8
`, name)
				if tc.native {
					source += fmt.Sprintf(`TEXT %[1]sCode(SB), NOSPLIT, $0-0
	RET
DATA ·%[1]sEntry(SB)/8, $%[1]sCode(SB)
GLOBL ·%[1]sEntry(SB), NOPTR, $8
`, name)
					files["main.go"] += "var " + name + "Entry uintptr\n"
				}
				files[name+".s"] = source
			}
			dir := nativeAddressFixtureWrite(t, files)
			conf := NewDefaultConf(ModeBuild)
			conf.OutFile = filepath.Join(t.TempDir(), "translated")
			if _, err := Build(Invocation{Dir: dir, Args: []string{"."}, Config: conf}); err != nil {
				t.Fatal(err)
			}
			command := abi0FixtureCommand(t, time.Minute, filepath.Join(runtime.GOROOT(), "bin", "go"), "run", ".")
			command.Dir = dir
			command.Env = withEnv(os.Environ(), "GOTOOLCHAIN=local", "GOENV=off", "GOWORK=off", "GOFLAGS=", "CGO_ENABLED=0")
			goOut, goErr := command.CombinedOutput()
			llgoOut, llgoErr := abi0FixtureCommand(t, 10*time.Second, conf.OutFile).CombinedOutput()
			if goErr != nil || llgoErr != nil || strings.TrimSpace(string(goOut)) != "17 93" || strings.TrimSpace(string(llgoOut)) != "17 93" {
				t.Fatalf("go=%q (%v), llgo=%q (%v), want both 17 93", goOut, goErr, llgoOut, llgoErr)
			}
		})
	}
}
