package dag_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func runEscapeProbeBinary(t *testing.T, binPath string, extraEnv ...string) []byte {
	t.Helper()
	cmd := exec.Command(binPath)
	cmd.Env = append(os.Environ(), extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("native binary %s (env=%v) failed: %v\nstdout:\n%s\nstderr:\n%s",
			binPath, extraEnv, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr for %s (env=%v), got %q", binPath, extraEnv, stderr.String())
	}
	return stdout.Bytes()
}

// TestE2E_EscapeZeroAllocAndFusedAppend verifies Stage 4/6 zero-alloc Go idioms
// end-to-end on native codegen under BOTH default GC and GOGC=0:
//   - Zero-copy string(b) == s, s == string(b), !=, switch string(b), strings.Builder.Grow;
//   - Single-allocation append(s, make([]T, n)...) fusion (slices.Grow, slices.Concat,
//     slices.Insert, pointer-bearing element zeroing, and negative-length panic parity);
//   - Non-escaping stack backing buffers for []byte("const"), make([]byte, 0, 32),
//     utf8.RuneCount, bytes.Replace, bufio.ReadString, and crypto/sha256.
func TestE2E_EscapeZeroAllocAndFusedAppend(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	const mainSrc = `package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"
	_ "unsafe"
)

//go:linkname gcTotalAllocs runtime.gcTotalAllocs
var gcTotalAllocs uint64

func allocsPerRun(runs int, f func()) int {
	f()
	before := gcTotalAllocs
	for i := 0; i < runs; i++ {
		f()
	}
	after := gcTotalAllocs
	return int((after - before) / uint64(runs))
}

func checkAlloc(name string, got, maxWant int) {
	if got > maxWant {
		panic(fmt.Sprintf("%s: got %d allocs, want <= %d", name, got, maxWant))
	}
}

func switchBytes(b []byte) int {
	switch string(b) {
	case "alpha":
		return 1
	case "beta":
		return 2
	case "gamma":
		return 3
	default:
		return 0
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--neg-make" {
		n := -1
		_ = append([]int{1}, make([]int, n)...)
		return
	}

	// 1. Zero-copy string(b) comparisons, switch string(b), and strings.Builder.Grow.
	p0 := bytes.Repeat([]byte{'a'}, 0)
	checkAlloc("BuilderGrow(0)", allocsPerRun(50, func() {
		var b strings.Builder
		b.Grow(0)
		b.Write(p0)
		if b.String() != string(p0) {
			panic("builder 0 mismatch")
		}
	}), 0)

	p100 := bytes.Repeat([]byte{'a'}, 100)
	checkAlloc("BuilderGrow(100)", allocsPerRun(50, func() {
		var b strings.Builder
		b.Grow(100)
		b.Write(p100)
		if b.String() != string(p100) {
			panic("builder 100 mismatch")
		}
	}), 1)

	cmpBuf := []byte("beta")
	cmpRef := "beta"
	var cmpSum int
	checkAlloc("ZeroCopyCmpAndSwitch", allocsPerRun(50, func() {
		if string(cmpBuf) == cmpRef && cmpRef == string(cmpBuf) && string(cmpBuf) != "other" {
			cmpSum += switchBytes(cmpBuf)
		}
	}), 0)

	// 2. Single-allocation append(s, make([]T, n)...) fusion + pointer zeroing + panic parity.
	baseSlice := slices.Grow([]int{1, 2, 3}, 100)
	checkAlloc("slices.Grow(fit)", allocsPerRun(50, func() {
		_ = slices.Grow(baseSlice, cap(baseSlice)-len(baseSlice))
	}), 0)
	checkAlloc("slices.Grow(grow)", allocsPerRun(50, func() {
		_ = slices.Grow(baseSlice, cap(baseSlice)-len(baseSlice)+1)
	}), 1)

	concatIn := [][]int{{1, 2}, {3, 4}}
	var concatOut []int
	checkAlloc("slices.Concat", allocsPerRun(20, func() {
		concatOut = slices.Concat(concatIn...)
	}), 1)

	checkAlloc("slices.Insert(50)", allocsPerRun(10, func() {
		s := []int{1, 2, 3}
		for i := 0; i < 50; i++ {
			s = slices.Insert(s, 0, 1)
		}
	}), 15)

	// Pointer-bearing fused append zeroing (in-place cap reuse must clear stale pointers!).
	x1, x2, x3 := 11, 22, 33
	ptrs := []*int{&x1, &x2, &x3}
	ptrs = ptrs[:1]
	ptrs = append(ptrs, make([]*int, 2)...)
	if len(ptrs) != 3 || ptrs[0] != &x1 || ptrs[1] != nil || ptrs[2] != nil {
		panic("pointer fused append did not zero tail")
	}

	// 3. Stack backing buffers: utf8.RuneCount, bytes.Replace, bufio.ReadString, crypto/sha256.
	var runeCnt int
	checkAlloc("utf8.RuneCountNonASCII", allocsPerRun(20, func() {
		s := []byte("\xe6\x97\xa5\xe6\x9c\xac\xe8\xaa\x9e\xe6\x97\xa5\xe6\x9c\xac\xe8\xaa\x9e\xe6\x97\xa5\xe6\x9c\xac\xe8\xaa\x9e\xe6\x97\xa5")
		runeCnt = utf8.RuneCount(s)
	}), 0)

	repIn := []byte("hello world hello")
	repOld := []byte("hello")
	repNew := []byte("hi")
	checkAlloc("bytes.Replace(hit)", allocsPerRun(10, func() {
		_ = bytes.Replace(repIn, repOld, repNew, -1)
	}), 1)
	checkAlloc("bytes.Replace(miss)", allocsPerRun(10, func() {
		_ = bytes.Replace(repIn, []byte("zzz"), repNew, -1)
	}), 1)
	repUTF := []byte("\xe6\x97\xa5\xe6\x9c\xac\xe8\xaa\x9e")
	repEmpty := []byte("")
	repDash := []byte("-")
	checkAlloc("bytes.Replace(emptyOld)", allocsPerRun(10, func() {
		_ = bytes.Replace(repUTF, repEmpty, repDash, -1)
	}), 1)

	sr := strings.NewReader(strings.Repeat("hello world\n", 100))
	br := bufio.NewReader(sr)
	checkAlloc("bufio.ReadString", allocsPerRun(50, func() {
		s, err := br.ReadString('\n')
		if err == io.EOF {
			sr.Reset(strings.Repeat("hello world\n", 100))
			br.Reset(sr)
			return
		}
		if err != nil || len(s) == 0 {
			panic("bad ReadString")
		}
	}), 1)

	var sum256 [sha256.Size]byte
	checkAlloc("sha256.Allocations", allocsPerRun(10, func() {
		in := []byte("hello, world!")
		out := make([]byte, 0, sha256.Size)
		{
			h := sha256.New()
			h.Reset()
			h.Write(in)
			out = h.Sum(out[:0])
		}
		{
			h := sha256.New224()
			h.Reset()
			h.Write(in)
			out = h.Sum(out[:0])
		}
		sum256 = sha256.Sum256(in)
		_ = sha256.Sum224(in)
	}), 0)

	fmt.Printf("OK cmpSum=%d concat=%v runes=%d sha=%x\n",
		cmpSum, concatOut, runeCnt, sum256[:4])
}
`

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/e2e-zeroalloc\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", mainSrc)

	binPath := filepath.Join(t.TempDir(), "e2e-zeroalloc")
	cfg := build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}

	if _, err := drv.Build(context.Background(), cfg, "."); err != nil {
		t.Fatalf("drv.Build failed: %v", err)
	}

	outDefault := string(runEscapeProbeBinary(t, binPath))
	outGOGC0 := string(runEscapeProbeBinary(t, binPath, "GOGC=0"))

	const wantPrefix = "OK cmpSum=102 concat=[1 2 3 4] runes=10 sha=68e656b2"
	if !strings.HasPrefix(strings.TrimSpace(outDefault), wantPrefix) {
		t.Fatalf("default GC output = %q, want prefix %q", outDefault, wantPrefix)
	}
	if outGOGC0 != outDefault {
		t.Fatalf("GOGC=0 output mismatch:\n  default: %q\n  GOGC=0:  %q", outDefault, outGOGC0)
	}

	// Verify fused append(s, make([]int, -1)...) still triggers the exact runtime.makeslice trap.
	negCmd := exec.Command(binPath, "--neg-make")
	var negStderr bytes.Buffer
	negCmd.Stderr = &negStderr
	if err := negCmd.Run(); err == nil || !strings.Contains(negStderr.String(), "makeslice") {
		t.Fatalf("expected fused negative make to trap in runtime.makeslice, err=%v stderr=%q", err, negStderr.String())
	}
}
