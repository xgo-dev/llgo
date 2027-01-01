package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestE2E_Issue3622_UnsafeMultiResultCalls verifies multi-result call argument
// forwarding into unsafe.Add, unsafe.Slice, and unsafe.String alongside
// unsafe.SliceData and unsafe.StringData (including generics, named types,
// interface calls, dot-imported unsafe, and GOROOT issue52590.dir/a.go).
func TestE2E_Issue3622_UnsafeMultiResultCalls(t *testing.T) {
	t.Parallel()
	requireClang(t)

	t.Run("UnsafeBuiltinsMatrix", func(t *testing.T) {
		t.Parallel()
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/issue3622\n\ngo 1.24\n")
		writeTestFile(t, modDir, "dot.go", `package main

import . "unsafe"

func dotAdd(p Pointer, n int) Pointer {
	pair := func() (Pointer, int) { return p, n }
	return Add(pair())
}

func dotSlice(p *byte, n int) []byte {
	pair := func() (*byte, int) { return p, n }
	return Slice(pair())
}

func dotString(p *byte, n int) string {
	pair := func() (*byte, int) { return p, n }
	return String(pair())
}

func dotData(p *byte, n int) (*byte, *byte) {
	pair := func() (*byte, int) { return p, n }
	return SliceData(Slice(pair())), StringData(String(pair()))
}
`)
		writeTestFile(t, modDir, "main.go", `package main

import "unsafe"

type MyInt int
type MyInt8 int8
type MyUint8 uint8
type MyPtr *byte
type MySlice []byte

func addGeneric[N ~int | ~int8 | ~uint8](pair func() (unsafe.Pointer, N)) unsafe.Pointer {
	return unsafe.Add(pair())
}

func sliceGeneric[T any, N ~int | ~uint8 | ~int64](pair func() (*T, N)) []T {
	return unsafe.Slice(pair())
}

func stringGeneric[N ~int | ~uint8 | ~int64](pair func() (*byte, N)) string {
	return unsafe.String(pair())
}

func sliceDataGeneric[S ~[]E, E any](fn func() S) *E {
	return unsafe.SliceData(fn())
}

type pairer interface {
	addPair() (unsafe.Pointer, int)
	slicePair() (*byte, int)
	strPair() (*byte, int)
}

type impl struct{ buf [4]byte }

func (x *impl) addPair() (unsafe.Pointer, int) { return unsafe.Pointer(&x.buf[0]), 2 }
func (x *impl) slicePair() (*byte, int)        { return &x.buf[1], 2 }
func (x *impl) strPair() (*byte, int)          { return &x.buf[0], 4 }

func main() {
	nilAdd := func() (unsafe.Pointer, int) { return nil, 0 }
	if unsafe.Add(nilAdd()) != nil {
		panic("nilAdd")
	}

	var raw [513]byte
	raw[0], raw[1], raw[2], raw[3] = 'A', 'B', 'C', 'D'
	raw[255] = 'N'
	raw[511] = 'P'

	u8Pair := func() (unsafe.Pointer, MyUint8) { return unsafe.Pointer(&raw[256]), 255 }
	i8Pair := func() (unsafe.Pointer, MyInt8) { return unsafe.Pointer(&raw[256]), -1 }
	if *(*byte)(unsafe.Add(u8Pair())) != 'P' || *(*byte)(addGeneric(u8Pair)) != 'P' {
		panic("u8Pair")
	}
	if *(*byte)(unsafe.Add(i8Pair())) != 'N' || *(*byte)(addGeneric(i8Pair)) != 'N' {
		panic("i8Pair")
	}

	slicePair := func() (*byte, MyInt) { return &raw[1], 2 }
	if sl := unsafe.Slice(slicePair()); string(sl) != "BC" || string(sliceGeneric(slicePair)) != "BC" {
		panic("slicePair")
	}
	if st := unsafe.String(slicePair()); st != "BC" || stringGeneric(slicePair) != "BC" {
		panic("stringPair")
	}

	namedPtrPair := func() (MyPtr, int) { return MyPtr(&raw[0]), 1 }
	if sl := unsafe.Slice(namedPtrPair()); len(sl) != 1 || sl[0] != 'A' {
		panic("namedPtrSlice")
	}
	if st := unsafe.String(namedPtrPair()); st != "A" {
		panic("namedPtrString")
	}

	if unsafe.SliceData(unsafe.Slice(slicePair())) != &raw[1] {
		panic("SliceData(Slice(pair()))")
	}
	if unsafe.StringData(unsafe.String(slicePair())) != &raw[1] {
		panic("StringData(String(pair()))")
	}
	mkMySlice := func() MySlice { return MySlice(raw[1:3]) }
	mkStr := func() string { return unsafe.String(slicePair()) }
	if unsafe.SliceData(mkMySlice()) != &raw[1] || sliceDataGeneric(mkMySlice) != &raw[1] {
		panic("SliceData(MySlice)")
	}
	if unsafe.StringData(mkStr()) != &raw[1] {
		panic("StringData(mkStr)")
	}

	nilBytes := func() (*byte, int) { return nil, 0 }
	if sl := unsafe.Slice(nilBytes()); sl != nil || len(sl) != 0 {
		panic("nilSlicePair")
	}
	if st := unsafe.String(nilBytes()); st != "" {
		panic("nilStringPair")
	}

	var iface pairer = &impl{buf: [4]byte{'w', 'x', 'y', 'z'}}
	if *(*byte)(unsafe.Add(iface.addPair())) != 'y' {
		panic("iface addPair")
	}
	if string(unsafe.Slice(iface.slicePair())) != "xy" {
		panic("iface slicePair")
	}
	if unsafe.String(iface.strPair()) != "wxyz" {
		panic("iface strPair")
	}

	var zs [3]struct{}
	zsPair := func() (*struct{}, int) { return &zs[0], 3 }
	if len(unsafe.Slice(zsPair())) != 3 {
		panic("zeroSizedSlice")
	}

	if *(*byte)(dotAdd(unsafe.Pointer(&raw[0]), 3)) != 'D' {
		panic("dotAdd")
	}
	if string(dotSlice(&raw[1], 2)) != "BC" || dotString(&raw[0], 3) != "ABC" {
		panic("dotSliceString")
	}
	dp1, dp2 := dotData(&raw[2], 2)
	if dp1 != &raw[2] || dp2 != &raw[2] {
		panic("dotData")
	}

	println("ISSUE3622_OK")
}
`)

		for _, opt := range []string{"-O0", "-O2"} {
			binName := "issue3622" + opt
			if runtime.GOOS == "windows" {
				binName += ".exe"
			}
			binPath, _ := llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: filepath.Join(t.TempDir(), binName),
				Opt:    opt,
			})
			out := runNativeBinary(t, binPath)
			if strings.TrimSpace(out) != "ISSUE3622_OK" {
				t.Fatalf("opt %s output = %q, want ISSUE3622_OK", opt, out)
			}
		}
	})

	t.Run("GOROOTIssue52590NonMainBuild", func(t *testing.T) {
		t.Parallel()
		goBin, err := exec.LookPath("go")
		if err != nil {
			t.Skip("go binary not found on PATH")
		}
		gorootOut, err := exec.Command(goBin, "env", "GOROOT").Output()
		if err != nil {
			t.Fatalf("go env GOROOT: %v", err)
		}
		srcFile := filepath.Join(strings.TrimSpace(string(gorootOut)), "test", "fixedbugs", "issue52590.dir", "a.go")
		if _, err := os.Stat(srcFile); err != nil {
			t.Skipf("GOROOT issue52590.dir/a.go unavailable: %v", err)
		}

		workDir := t.TempDir()
		for _, opt := range []string{"-O0", "-O2"} {
			outFile := filepath.Join(workDir, "out"+opt+".a")
			stdout, stderr, err := runLLGOCommand(t, workDir, nil, "build", opt, "-o", outFile, srcFile)
			if err != nil {
				t.Fatalf("llgo build %s -o %s %s failed: %v\nstdout:\n%s\nstderr:\n%s",
					opt, outFile, srcFile, err, stdout, stderr)
			}
			info, statErr := os.Stat(outFile)
			if statErr != nil || info.Size() == 0 {
				t.Fatalf("llgo build %s did not produce non-empty archive at %s: err=%v", opt, outFile, statErr)
			}
		}
	})
}
