package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestE2E_SyncAtomicStandaloneLink verifies both a sync/atomic-only binary
// (without importing sync, forcing internal/runtime/atomic.* linkable wrappers)
// and a binary importing both sync and sync/atomic (verifying zero duplicate
// symbol conflicts).
func TestE2E_SyncAtomicStandaloneLink(t *testing.T) {
	t.Parallel()
	requireClang(t)

	t.Run("sync_atomic_only", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/syncatomiconly\n\ngo 1.27\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"sync/atomic"
	"unsafe"
)

func main() {
	var i32 int32 = 10
	var u32 uint32 = 10
	var i64 int64 = 100
	var u64 uint64 = 100
	var up uintptr = 50
	var p unsafe.Pointer

	// Force linkable function references to sync/atomic wrappers.
	fLoad32 := atomic.LoadInt32
	fStore32 := atomic.StoreInt32
	fAdd32 := atomic.AddInt32
	fSwap32 := atomic.SwapInt32
	fCas32 := atomic.CompareAndSwapInt32
	fAnd32 := atomic.AndInt32
	fOr32 := atomic.OrInt32

	fLoadU32 := atomic.LoadUint32
	fStoreU32 := atomic.StoreUint32
	fAddU32 := atomic.AddUint32
	fSwapU32 := atomic.SwapUint32
	fCasU32 := atomic.CompareAndSwapUint32
	fAndU32 := atomic.AndUint32
	fOrU32 := atomic.OrUint32

	fLoad64 := atomic.LoadInt64
	fStore64 := atomic.StoreInt64
	fAdd64 := atomic.AddInt64
	fSwap64 := atomic.SwapInt64
	fCas64 := atomic.CompareAndSwapInt64
	fAnd64 := atomic.AndInt64
	fOr64 := atomic.OrInt64

	fLoadU64 := atomic.LoadUint64
	fStoreU64 := atomic.StoreUint64
	fAddU64 := atomic.AddUint64
	fSwapU64 := atomic.SwapUint64
	fCasU64 := atomic.CompareAndSwapUint64
	fAndU64 := atomic.AndUint64
	fOrU64 := atomic.OrUint64

	fLoadUp := atomic.LoadUintptr
	fStoreUp := atomic.StoreUintptr
	fAddUp := atomic.AddUintptr
	fSwapUp := atomic.SwapUintptr
	fCasUp := atomic.CompareAndSwapUintptr
	fAndUp := atomic.AndUintptr
	fOrUp := atomic.OrUintptr

	fLoadP := atomic.LoadPointer
	fStoreP := atomic.StorePointer
	fSwapP := atomic.SwapPointer
	fCasP := atomic.CompareAndSwapPointer

	fStore32(&i32, 12)
	if fAdd32(&i32, 3) != 15 || fSwap32(&i32, 20) != 15 || !fCas32(&i32, 20, 7) || fOr32(&i32, 8) != 7 || fAnd32(&i32, 5) != 15 || fLoad32(&i32) != 5 {
		panic("int32 atomic failed")
	}
	fStoreU32(&u32, 12)
	if fAddU32(&u32, 3) != 15 || fSwapU32(&u32, 20) != 15 || !fCasU32(&u32, 20, 7) || fOrU32(&u32, 8) != 7 || fAndU32(&u32, 5) != 15 || fLoadU32(&u32) != 5 {
		panic("uint32 atomic failed")
	}
	fStore64(&i64, 12)
	if fAdd64(&i64, 3) != 15 || fSwap64(&i64, 20) != 15 || !fCas64(&i64, 20, 7) || fOr64(&i64, 8) != 7 || fAnd64(&i64, 5) != 15 || fLoad64(&i64) != 5 {
		panic("int64 atomic failed")
	}
	fStoreU64(&u64, 12)
	if fAddU64(&u64, 3) != 15 || fSwapU64(&u64, 20) != 15 || !fCasU64(&u64, 20, 7) || fOrU64(&u64, 8) != 7 || fAndU64(&u64, 5) != 15 || fLoadU64(&u64) != 5 {
		panic("uint64 atomic failed")
	}
	fStoreUp(&up, 12)
	if fAddUp(&up, 3) != 15 || fSwapUp(&up, 20) != 15 || !fCasUp(&up, 20, 7) || fOrUp(&up, 8) != 7 || fAndUp(&up, 5) != 15 || fLoadUp(&up) != 5 {
		panic("uintptr atomic failed")
	}
	x := 1
	y := 2
	fStoreP(&p, unsafe.Pointer(&x))
	if fLoadP(&p) != unsafe.Pointer(&x) || fSwapP(&p, unsafe.Pointer(&y)) != unsafe.Pointer(&x) || !fCasP(&p, unsafe.Pointer(&y), nil) || fLoadP(&p) != nil {
		panic("pointer atomic failed")
	}
}
`)
		buildAndCompareWithGo(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "syncatomiconly"),
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
		})
	})

	t.Run("sync_and_sync_atomic_together", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/syncandatomic\n\ngo 1.27\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"sync"
	"sync/atomic"
)

func main() {
	var total atomic.Int64
	var mask atomic.Uint64
	var wg sync.WaitGroup
	addFn := atomic.AddInt64
	orFn := atomic.OrUint64
	var raw int64
	var rawMask uint64
	for i := range 4 {
		wg.Add(1)
		bit := uint64(1) << uint(i)
		go func() {
			defer wg.Done()
			total.Add(10)
			mask.Or(bit)
			addFn(&raw, 5)
			orFn(&rawMask, bit)
		}()
	}
	wg.Wait()
	fmt.Printf("sync_atomic=%d,%d,%d,%d\n", total.Load(), mask.Load(), raw, rawMask)
}
`)
		buildAndCompareWithGo(t, buildOpts{
			Dir:    modDir,
			Output: filepath.Join(t.TempDir(), "syncandatomic"),
			Opt:    "-O2",
			GC:     "precise",
			Coro:   "stackless",
		})
	})
}

func extractTargetTriple(t *testing.T, ir, label string) string {
	t.Helper()
	const prefix = `target triple = "`
	idx := strings.Index(ir, prefix)
	if idx < 0 {
		t.Fatalf("IR (%s) missing target triple header", label)
	}
	rest := ir[idx+len(prefix):]
	end := strings.IndexByte(rest, '"')
	if end <= 0 {
		t.Fatalf("IR (%s) malformed target triple header", label)
	}
	return rest[:end]
}

func compileIRToObject(t *testing.T, clangPath, ir, label string) []byte {
	t.Helper()
	triple := extractTargetTriple(t, ir, label)
	objPath := filepath.Join(t.TempDir(), label+".o")
	cmd := exec.Command(clangPath, "-x", "ir", "-O1", "-target", triple, "-Wno-override-module", "-c", "-o", objPath, "-")
	cmd.Stdin = strings.NewReader(ir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("clang compile IR (%s, triple=%s) failed: %v\n%s", label, triple, err, string(out))
	}
	obj, err := os.ReadFile(objPath)
	if err != nil {
		t.Fatalf("read compiled object (%s): %v", label, err)
	}
	if len(obj) == 0 {
		t.Fatalf("compiled object (%s) is empty", label)
	}
	return obj
}

// TestE2E_CrossTargetCompile compiles sync/atomic linkable wrappers (and
// reflect.MakeFunc/Method on native targets) to LLVM IR for all targets and
// clang object code for native targets using the llgo ir CLI and clang.
func TestE2E_CrossTargetCompile(t *testing.T) {
	t.Parallel()
	clangPath := requireClang(t)

	modDirReflect := t.TempDir()
	writeTestFile(t, modDirReflect, "go.mod", "module example.com/xtargetreflect\n\ngo 1.27\n")
	writeTestFile(t, modDirReflect, "main.go", `package main

import (
	"reflect"
	"sync/atomic"
)

type S struct{ X int }

func (s *S) Inc(d int) int { return s.X + d }

func main() {
	var v int64
	fAdd := atomic.AddInt64
	fOr := atomic.OrUint64
	var u uint64
	_ = fAdd(&v, 1)
	_ = fOr(&u, 2)

	mf := reflect.MakeFunc(reflect.TypeOf((func(int) int)(nil)), func(args []reflect.Value) []reflect.Value {
		return args
	}).Interface().(func(int) int)
	mv := reflect.ValueOf(&S{X: 1}).Method(0).Interface().(func(int) int)
	_ = mf(mv(2))
}
`)

	modDirAtomic := t.TempDir()
	writeTestFile(t, modDirAtomic, "go.mod", "module example.com/xtargetatomic\n\ngo 1.27\n")
	writeTestFile(t, modDirAtomic, "main.go", `package main

import (
	"runtime"
	"sync/atomic"
)

func main() {
	var v int64
	fAdd := atomic.AddInt64
	fOr := atomic.OrUint64
	var u uint64
	_ = fAdd(&v, int64(runtime.NumCPU()))
	_ = fOr(&u, 2)
}
`)

	targets := []struct {
		goos        string
		goarch      string
		withReflect bool
	}{
		{"darwin", "arm64", true},
		{"linux", "arm64", true},
		{"linux", "amd64", true},
		{"windows", "amd64", true},
		{"linux", "386", true},
		{"wasip1", "wasm", false},
	}

	for _, tc := range targets {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			t.Parallel()
			dir := modDirAtomic
			if tc.withReflect {
				dir = modDirReflect
			}
			irDump := llgoIR(t, buildOpts{
				Dir:  dir,
				Opt:  "-O1",
				GC:   "precise",
				Coro: "stackless",
				Env:  []string{"GOOS=" + tc.goos, "GOARCH=" + tc.goarch},
			})

			rtIR := extractPackageIR(irDump, "runtime")
			if rtIR == "" {
				t.Fatalf("missing runtime IR for %s/%s", tc.goos, tc.goarch)
			}
			if !strings.Contains(rtIR, "internal/runtime/atomic.Xadd") {
				t.Errorf("runtime IR for %s/%s missing internal/runtime/atomic.Xadd", tc.goos, tc.goarch)
			}
			if tc.goarch != "wasm" {
				compileIRToObject(t, clangPath, rtIR, "runtime_"+tc.goos+"_"+tc.goarch)
			}
			if tc.withReflect {
				refIR := extractPackageIR(irDump, "reflect")
				if refIR == "" {
					t.Fatalf("missing reflect IR for %s/%s", tc.goos, tc.goarch)
				}
				compileIRToObject(t, clangPath, refIR, "reflect_"+tc.goos+"_"+tc.goarch)
				if !strings.Contains(rtIR, "runtime.rtReflectMakeFuncCall") {
					t.Errorf("runtime IR for %s/%s missing runtime.rtReflectMakeFuncCall", tc.goos, tc.goarch)
				}
			}
		})
	}
}
