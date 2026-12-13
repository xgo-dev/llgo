//go:build llgo && (darwin || linux) && (amd64 || arm64) && hybridgc && go1.24

/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package hybridgc_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

//go:linkname cDlopen C.dlopen
func cDlopen(path *byte, mode int32) unsafe.Pointer

//go:linkname cDlsym C.dlsym
func cDlsym(handle unsafe.Pointer, sym *byte) unsafe.Pointer

//go:linkname cDlclose C.dlclose
func cDlclose(handle unsafe.Pointer) int32

func dlFlags() (rtldNowLocal, rtldNoLoad int32) {
	if runtime.GOOS == "darwin" {
		// Darwin <dlfcn.h>: RTLD_NOW=0x2, RTLD_LOCAL=0x4, RTLD_NOLOAD=0x10
		return 0x2 | 0x4, 0x10
	}
	// Linux glibc <dlfcn.h>: RTLD_NOW=0x2, RTLD_LOCAL=0x0, RTLD_NOLOAD=0x4
	return 0x2, 0x4
}

func makeCString(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func findCCompiler(t *testing.T) string {
	t.Helper()
	if cc := os.Getenv("CC"); cc != "" {
		if p, err := exec.LookPath(cc); err == nil {
			return p
		}
	}
	for _, cand := range []string{"clang", "cc", "gcc"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	t.Skip("no C compiler available to build shared library fixture")
	return ""
}

func buildTestSharedLib(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, name+".c")
	ext := ".so"
	if runtime.GOOS == "darwin" {
		ext = ".dylib"
	}
	libPath := filepath.Join(dir, "lib"+name+ext)

	const src = `
#include <stdint.h>
uintptr_t hgc_dltest_data_root = 1;
uintptr_t hgc_dltest_bss_roots[4096];
`
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		t.Fatalf("write C fixture: %v", err)
	}
	cc := findCCompiler(t)
	cmd := exec.Command(cc, "-shared", "-fPIC", "-O2", srcPath, "-o", libPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile shared library failed: %v\n%s", err, string(out))
	}
	return libPath
}

//go:noinline
func storeFreshNodeIntoCGlobals(dataSlot, bssSlot *uintptr, dataID, bssID uint64) {
	n1 := newNode(dataID)
	n2 := newNode(bssID)
	*dataSlot = uintptr(unsafe.Pointer(n1))
	*bssSlot = uintptr(unsafe.Pointer(n2))
}

// TestDynamicLibraryRootScanAndDlclose verifies that HybridGC:
//  1. Scans writable globals (.data and .bss) of shared libraries loaded via
//     dlopen() after GC initialization so Go heap objects referenced only from
//     those globals stay alive across GC cycles.
//  2. Stops scanning unloaded shared libraries after dlclose() (verified via
//     RTLD_NOLOAD == nil) so forced runtime.GC() never faults with SIGSEGV.
//  3. Safely handles concurrent dlopen()/dlclose() alongside active GC cycles.
func TestDynamicLibraryRootScanAndDlclose(t *testing.T) {
	libPath := buildTestSharedLib(t, "hgc_dlclose")
	cPath := makeCString(libPath)
	cDataSym := makeCString("hgc_dltest_data_root")
	cBssSym := makeCString("hgc_dltest_bss_roots")
	defer runtime.KeepAlive(cPath)
	defer runtime.KeepAlive(cDataSym)
	defer runtime.KeepAlive(cBssSym)

	rtldNowLocal, rtldNoLoad := dlFlags()

	// Phase 1: dlopen -> store Go heap pointers only in the library's .data and
	// .bss globals -> churn heap & force GC -> verify liveness.
	handle := cDlopen(&cPath[0], rtldNowLocal)
	if handle == nil {
		t.Fatalf("dlopen(%s) returned nil", libPath)
	}
	dataSym := cDlsym(handle, &cDataSym[0])
	bssSym := cDlsym(handle, &cBssSym[0])
	if dataSym == nil || bssSym == nil {
		_ = cDlclose(handle)
		t.Fatalf("dlsym failed: data=%v bss=%v", dataSym, bssSym)
	}
	dataSlot := (*uintptr)(dataSym)
	bssArr := (*[4096]uintptr)(bssSym)
	storeFreshNodeIntoCGlobals(dataSlot, &bssArr[2048], 81001, 81002)

	for i := 0; i < 3; i++ {
		churnHeap(8)
		runtime.GC()
	}

	gotData := (*gcNode)(unsafe.Pointer(*dataSlot))
	gotBss := (*gcNode)(unsafe.Pointer(bssArr[2048]))
	checkNode(t, gotData, 81001, "dlopen/.data root")
	checkNode(t, gotBss, 81002, "dlopen/.bss root")

	// Phase 2: Clear globals, dlclose, confirm the library is truly unloaded
	// via RTLD_NOLOAD, then force repeated GC cycles (must not SIGSEGV).
	*dataSlot = 0
	bssArr[2048] = 0
	if rc := cDlclose(handle); rc != 0 {
		t.Fatalf("dlclose returned %d", rc)
	}
	if loaded := cDlopen(&cPath[0], rtldNoLoad); loaded != nil {
		_ = cDlclose(loaded)
		t.Fatalf("expected library %s to be unloaded after dlclose", libPath)
	}

	for i := 0; i < 10; i++ {
		churnHeap(2)
		runtime.GC()
	}

	// Phase 3: Concurrent dlopen/dlclose loop alongside active GC cycles.
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stop.Load() {
			churnHeap(1)
			runtime.GC()
		}
	}()

	for i := 0; i < 30; i++ {
		h := cDlopen(&cPath[0], rtldNowLocal)
		if h == nil {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("iter %d: dlopen failed", i)
		}
		ds := (*uintptr)(cDlsym(h, &cDataSym[0]))
		bs := (*[4096]uintptr)(cDlsym(h, &cBssSym[0]))
		if ds == nil || bs == nil {
			_ = cDlclose(h)
			stop.Store(true)
			wg.Wait()
			t.Fatalf("iter %d: dlsym failed", i)
		}
		n := newNode(uint64(82000 + i))
		*ds = uintptr(unsafe.Pointer(n))
		bs[1024] = uintptr(unsafe.Pointer(n))
		runtime.Gosched()
		*ds = 0
		bs[1024] = 0
		if rc := cDlclose(h); rc != 0 {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("iter %d: dlclose returned %d", i, rc)
		}
		if loaded := cDlopen(&cPath[0], rtldNoLoad); loaded != nil {
			_ = cDlclose(loaded)
			stop.Store(true)
			wg.Wait()
			t.Fatalf("iter %d: library still loaded after dlclose", i)
		}
	}

	stop.Store(true)
	wg.Wait()
	runtime.GC()
}
