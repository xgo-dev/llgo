package dag_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/dag"
)

// TestE2E_SiblingCPPWithPkgConfigCFlags compiles and executes a package with
// sibling .cpp and .c sources whose shared header directory and macro define
// come from a local #cgo pkg-config .pc file, while C-only #cgo CFLAGS
// (-std=c11) and C++-only #cgo CXXFLAGS (-std=c++17) remain isolated per
// language just like stock cmd/go.
func TestE2E_SiblingCPPWithPkgConfigCFlags(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	if _, err := exec.LookPath("pkg-config"); err != nil {
		t.Skip("pkg-config not found on PATH; skipping E2E pkg-config .cpp test")
	}

	root := t.TempDir()
	extInc := filepath.Join(root, "extinc")
	writeTestFile(t, extInc, "fake_inih.h", `#ifndef FAKE_INIH_H
#define FAKE_INIH_H
#define FAKE_INIH_BASE 42
#endif
`)

	writePC := func(dirName string, defVal int) string {
		pcDir := filepath.Join(root, dirName)
		if err := os.MkdirAll(pcDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", pcDir, err)
		}
		pc := fmt.Sprintf("Name: fakeinih\nDescription: Synthetic pkg-config fixture\nVersion: 1.0.0\nCflags: -I%s -DFAKE_INIH_OFFSET=%d\nLibs:\n",
			filepath.ToSlash(extInc), defVal)
		writeTestFile(t, pcDir, "fakeinih.pc", pc)
		return pcDir
	}

	pcDirV1 := writePC("pc-v1", 7)
	pcDirV2 := writePC("pc-v2", 100)

	modDir := filepath.Join(root, "mod")
	writeTestFile(t, modDir, "go.mod", "module example.com/pkgcfgcpp\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

// #cgo pkg-config: fakeinih
// #cgo CFLAGS: -std=c11
// #cgo CXXFLAGS: -std=c++17
import "C"

//go:linkname cppAnswer C.fake_inih_cpp_answer
func cppAnswer() int32

//go:linkname cAnswer C.fake_inih_c_answer
func cAnswer() int32

func main() {
	println(cppAnswer(), cAnswer())
}
`)
	writeTestFile(t, modDir, "reader.cpp", `#include <fake_inih.h>

#if __cplusplus < 201703L
#error "expected C++17 via #cgo CXXFLAGS"
#endif

namespace fakeinih {
template <int Base, int Offset>
inline constexpr int combine() {
	return Base + Offset;
}
}

extern "C" int fake_inih_cpp_answer() {
	return fakeinih::combine<FAKE_INIH_BASE, FAKE_INIH_OFFSET>();
}
`)
	writeTestFile(t, modDir, "helper.c", `#include <fake_inih.h>

#if !defined(__STDC_VERSION__) || __STDC_VERSION__ < 201112L
#error "expected C11 via #cgo CFLAGS"
#endif

int fake_inih_c_answer(void) {
	return FAKE_INIH_BASE + FAKE_INIH_OFFSET;
}
`)

	cacheDir := filepath.Join(root, "cache")
	drv := newTestDriver(t, be, cacheDir)

	buildAndRun := func(d *dag.Driver, tag string) string {
		t.Helper()
		binPath := filepath.Join(t.TempDir(), "pkgcfgcpp-"+tag)
		res, err := d.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			OptLevel:   build.OptO2,
		}, ".")
		if err != nil {
			t.Fatalf("build (%s) failed: %v", tag, err)
		}
		return runNativeBinary(t, res.OutputPath)
	}

	// Cold and in-memory warm builds with v1 .pc file.
	t.Setenv("PKG_CONFIG_PATH", pcDirV1)
	if got := buildAndRun(drv, "v1-cold"); got != "49 49" {
		t.Fatalf("v1 cold output = %q, want %q", got, "49 49")
	}
	if got := buildAndRun(drv, "v1-warm"); got != "49 49" {
		t.Fatalf("v1 warm output = %q, want %q", got, "49 49")
	}

	// Fresh Driver reading the same on-disk cache exercises L2 diskCgoMeta reload.
	drvDiskWarm := newTestDriver(t, be, cacheDir)
	if got := buildAndRun(drvDiskWarm, "v1-disk-warm"); got != "49 49" {
		t.Fatalf("v1 disk-warm output = %q, want %q", got, "49 49")
	}

	// Switching PKG_CONFIG_PATH must invalidate cached flags and rebuild cleanly.
	t.Setenv("PKG_CONFIG_PATH", pcDirV2)
	if got := buildAndRun(drvDiskWarm, "v2"); got != "142 142" {
		t.Fatalf("v2 output after PKG_CONFIG_PATH switch = %q, want %q", got, "142 142")
	}
}
