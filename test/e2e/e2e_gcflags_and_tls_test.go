package e2e

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestE2E_LinknameCalleeConverthashWarmCacheInvalidation verifies that a caller
// referencing a callee via //go:linkname (without an import edge) invalidates
// its warm -O2 object cache when the callee's -gcflags change.
func TestE2E_LinknameCalleeConverthashWarmCacheInvalidation(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	writeTestFile(t, workDir, "go.mod", "module example.com/linkcase\n\ngo 1.24\n")
	writeTestFile(t, workDir, "dep/dep.go", `package dep

import _ "unsafe"

//go:linkname conv example.com/linkcase/dep.Conv
func conv(x float64) uint32 { return uint32(x) }

func Direct(x float64) uint32 { return conv(x) }
`)
	writeTestFile(t, workDir, "bridge/bridge.go", `package bridge

import _ "unsafe"

//go:linkname depConv example.com/linkcase/dep.Conv
func depConv(x float64) uint32

//go:noinline
func Bridge(x float64) uint32 { return depConv(x) }
`)
	writeTestFile(t, workDir, "main.go", `package main

import (
	"example.com/linkcase/bridge"
	"example.com/linkcase/dep"
)

func main() {
	x := -1.0
	println("LINK", dep.Direct(x), bridge.Bridge(x))
}
`)

	runCase := func(name string, extra ...string) string {
		binName := name
		if runtime.GOOS == "windows" {
			binName += ".exe"
		}
		binPath := filepath.Join(workDir, binName)
		args := []string{"build", "-O2", "-cache-dir=" + cacheDir, "-o", binPath}
		args = append(args, extra...)
		args = append(args, ".")
		stdout, stderr, err := runLLGOCommand(t, workDir, nil, args...)
		if err != nil {
			t.Fatalf("llgo %v failed: %v\nstdout=%s\nstderr=%s", args, err, stdout, stderr)
		}
		out, errOut := runNativeBinaryStreams(t, binPath)
		return strings.TrimSpace(out + errOut)
	}

	// Build 1: warm cache without -gcflags (both legacy 4294967295).
	got1 := runCase("warm1")
	if got1 != "LINK 4294967295 4294967295" {
		t.Fatalf("warm1 output = %q, want %q", got1, "LINK 4294967295 4294967295")
	}

	// Build 2: same warm cache with -gcflags on dep only; bridge must NOT reuse
	// stale inlined dep.Conv from build 1.
	got2 := runCase("warm2", "-gcflags=example.com/linkcase/dep=-d=converthash=qy")
	if got2 != "LINK 0 0" {
		t.Fatalf("warm2 output = %q, want %q", got2, "LINK 0 0")
	}
}

// TestE2E_RTTIModuleAndDirectGTLSLinknameRequireRuntimeStartup verifies:
//  1. A user module named rtti.example.org calling runtime.GOMAXPROCS via
//     //go:linkname is NOT skipped as compiler RTTI and runs cleanly.
//  2. A zero-import main directly reading //go:linkname runtime.gTLS gets real
//     initialized runtime TLS rather than zeroed stack dummy TLS.
func TestE2E_RTTIModuleAndDirectGTLSLinknameRequireRuntimeStartup(t *testing.T) {
	t.Parallel()

	t.Run("rtti_module_name", func(t *testing.T) {
		t.Parallel()
		for _, opt := range []string{"-O0", "-O2"} {
			t.Run(opt, func(t *testing.T) {
				t.Parallel()
				workDir := t.TempDir()
				writeTestFile(t, workDir, "go.mod", "module rtti.example.org\n\ngo 1.24\n")
				writeTestFile(t, workDir, "lib.go", `package rtti

import _ "unsafe"

//go:linkname gomaxprocs runtime.GOMAXPROCS
func gomaxprocs(n int) int

//go:noinline
func Read() int { return gomaxprocs(0) }
`)
				writeTestFile(t, workDir, "cmd/main.go", `package main

import "rtti.example.org"

func main() {
	println("RTTI_MOD", rtti.Read() >= 1)
}
`)
				binName := "prog"
				if runtime.GOOS == "windows" {
					binName += ".exe"
				}
				binPath := filepath.Join(workDir, binName)
				llgoBuild(t, buildOpts{Dir: workDir, Output: binPath, Opt: opt, Patterns: []string{"./cmd"}})
				out, errOut := runNativeBinaryStreams(t, binPath)
				if !strings.Contains(out+errOut, "RTTI_MOD true") {
					t.Fatalf("%s missing RTTI_MOD true: out=%q err=%q", opt, out, errOut)
				}
			})
		}
	})

	t.Run("direct_gtls_linkname", func(t *testing.T) {
		t.Parallel()
		for _, opt := range []string{"-O0", "-O2"} {
			t.Run(opt, func(t *testing.T) {
				t.Parallel()
				workDir := t.TempDir()
				writeTestFile(t, workDir, "go.mod", "module example.com/gtlsread\n\ngo 1.24\n")
				writeTestFile(t, workDir, "main.go", `package main

import _ "unsafe"

//go:linkname gtlsWords runtime.gTLS
var gtlsWords [8]uintptr

var gtlsPtr = &gtlsWords

func main() {
	// Zero-panic main reading runtime.gTLS directly and via package-level pointer
	// (word 2 = m, word 6 = mcache). With real runtime.init + &runtime.gTLS both
	// are non-zero and gtlsPtr is materialized at runtime in init(), never folded
	// into a static ELF TLS relocation.
	println("GTLS", gtlsWords[2] != 0, gtlsWords[6] != 0, gtlsPtr != nil && gtlsPtr[2] != 0 && gtlsPtr[6] != 0)
}
`)
				binName := "prog"
				if runtime.GOOS == "windows" {
					binName += ".exe"
				}
				binPath := filepath.Join(workDir, binName)
				llgoBuild(t, buildOpts{Dir: workDir, Output: binPath, Opt: opt})
				out, errOut := runNativeBinaryStreams(t, binPath)
				if !strings.Contains(out+errOut, "GTLS true true true") {
					t.Fatalf("%s expected initialized runtime.gTLS (m!=0, mcache!=0, ptr!=nil), got out=%q err=%q", opt, out, errOut)
				}
			})
		}
	})
}

// TestE2E_GCFlagsMultiPkgTestTypeOnlyAndRuntimeUnit verifies:
//   - `llgo test -gcflags=-d=converthash=qy ./...` shares command-line targets across tested packages
//   - `llgo test -gcflags=./helper/../helper/...=-d=converthash=qy ./helper` cleans relative wildcards
//   - Pruned type-only packages do NOT fail on selective `-gcflags=typeonly=-d=converthash=q0`
//   - Synthesized runtime unit rejects effective `-gcflags=runtime=-d=converthash=q0`
//   - `-O2 -gcflags=-l` emits `noinline` on package-defined functions in LLVM IR
func TestE2E_GCFlagsMultiPkgTestTypeOnlyAndRuntimeUnit(t *testing.T) {
	t.Parallel()

	workDir := t.TempDir()
	writeTestFile(t, workDir, "go.mod", "module example.com/gcfedge\n\ngo 1.24\n")
	writeTestFile(t, workDir, "helper/helper.go", `package helper

func Conv(x float64) uint32 { return uint32(x) }
`)
	writeTestFile(t, workDir, "helper/helper_test.go", `package helper

import "testing"

func TestHelperConv(t *testing.T) {
	x := -1.0
	if got := Conv(x); got != 0 {
		t.Fatalf("helper.Conv(-1.0) = %d, want 0", got)
	}
}
`)
	writeTestFile(t, workDir, "outer/outer_test.go", `package outer

import (
	"example.com/gcfedge/helper"
	"testing"
)

func TestOuterSeesHelperConverthash(t *testing.T) {
	x := -1.0
	if got := uint32(x); got != 0 {
		t.Fatalf("outer uint32(-1.0) = %d, want 0", got)
	}
	if got := helper.Conv(x); got != 0 {
		t.Fatalf("outer->helper.Conv(-1.0) = %d, want 0", got)
	}
}
`)
	writeTestFile(t, workDir, "typeonly/typeonly.go", `package typeonly

type Marker int
`)
	writeTestFile(t, workDir, "app/main.go", `package main

import "example.com/gcfedge/typeonly"

func smallHelper(x int) int { return x + 1 }

func main() {
	var m typeonly.Marker = typeonly.Marker(smallHelper(41))
	if m != 42 {
		panic("bad")
	}
	println("GCF_EDGE_OK")
}
`)

	// 1. Multi-package `llgo test -gcflags=-d=converthash=qy ./...` applies to BOTH outer and helper.
	if out, errOut, err := runLLGOCommand(t, workDir, nil,
		"test", "-cache-dir="+sharedE2ECache(), "-gcflags=-d=converthash=qy", "./..."); err != nil {
		t.Fatalf("llgo test ./... with unscoped converthash failed: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}

	// 2. Relative wildcard with internal `..` (`./helper/../helper/...`) matches ./helper.
	if out, errOut, err := runLLGOCommand(t, workDir, nil,
		"test", "-cache-dir="+sharedE2ECache(), "-gcflags=./helper/../helper/...=-d=converthash=qy", "./helper"); err != nil {
		t.Fatalf("llgo test with ./helper/../helper/... failed: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}

	// 3. Pruned type-only package with selective converthash must NOT fail build.
	binPath := filepath.Join(workDir, "typeonly_ok")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	if out, errOut, err := runLLGOCommand(t, workDir, nil,
		"build", "-O2", "-cache-dir="+sharedE2ECache(), "-o", binPath,
		"-gcflags=example.com/gcfedge/typeonly=-d=converthash=q0", "./app"); err != nil {
		t.Fatalf("pruned type-only package selective converthash failed: %v\nstdout=%s\nstderr=%s", err, out, errOut)
	}
	if out, errOut := runNativeBinaryStreams(t, binPath); !strings.Contains(out+errOut, "GCF_EDGE_OK") {
		t.Fatalf("typeonly app missing GCF_EDGE_OK: out=%q err=%q", out, errOut)
	}

	// 4. Effective selective converthash on synthesized runtime unit must fail explicitly.
	rtBadBin := filepath.Join(workDir, "rt_bad")
	if runtime.GOOS == "windows" {
		rtBadBin += ".exe"
	}
	if out, errOut, err := runLLGOCommand(t, workDir, nil,
		"build", "-cache-dir="+sharedE2ECache(), "-o", rtBadBin,
		"-gcflags=runtime=-d=converthash=q0", "./app"); err == nil {
		t.Fatalf("expected runtime=-d=converthash=q0 to fail, succeeded: out=%s err=%s", out, errOut)
	} else if !strings.Contains(out+errOut, "selective") {
		t.Fatalf("runtime selective converthash missing diagnostic: out=%s err=%s", out, errOut)
	}

	// 5. `-O2 -gcflags=-l` stamps function noinline AND call-site noinline in LLVM IR.
	irOut, irErr, err := runLLGOCommand(t, workDir, nil,
		"ir", "-O2", "-cache-dir="+sharedE2ECache(), "-gcflags=-l", "./app")
	if err != nil {
		t.Fatalf("llgo ir -O2 -gcflags=-l failed: %v\nstdout=%s\nstderr=%s", err, irOut, irErr)
	}
	if !strings.Contains(irOut, "noinline") || !strings.Contains(irOut, ") noinline") {
		t.Fatalf("llgo ir -O2 -gcflags=-l missing function/call-site noinline:\n%s", irOut)
	}

	// 6. `-O2 -gcflags=-N` stamps noinline optnone in LLVM IR so LTO preserves -N.
	irNOut, irNErr, err := runLLGOCommand(t, workDir, nil,
		"ir", "-O2", "-cache-dir="+sharedE2ECache(), "-gcflags=-N", "./app")
	if err != nil {
		t.Fatalf("llgo ir -O2 -gcflags=-N failed: %v\nstdout=%s\nstderr=%s", err, irNOut, irNErr)
	}
	if !strings.Contains(irNOut, "noinline optnone") {
		t.Fatalf("llgo ir -O2 -gcflags=-N missing noinline optnone:\n%s", irNOut)
	}
}
