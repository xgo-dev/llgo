package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIIRAttrsAndCheckAttrs(t *testing.T) {
	t.Setenv("LLGOENV", "off")
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	modDir := filepath.Join(dir, "app")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/attrapp\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const mainSrc = `package main

var escapedSink *int

//llgo:link cFast C.fast_math_leaf
//llgo:nonblocking
func cFast(x int32) int32 { return 0 }

//go:noinline
func pureAdd(a, b int) int { return a + b }

//go:noinline
func fastWrap(x int32) int32 { return cFast(x) }

//go:noinline
func allocLeaf() *int { return new(int) }

//go:noinline
func allocCaller() *int { return allocLeaf() }

//go:noinline
func escapeArg(p *int) { escapedSink = p }

func main() {
	x := pureAdd(2, 3)
	_ = fastWrap(int32(x))
	p := allocCaller()
	escapeArg(p)
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. `llgo ir -attrs` prints entry package attributes without running LLVM codegen.
	var out, errBuf bytes.Buffer
	code := runCLI([]string{"ir", "-C", modDir, "-cache-dir=" + cacheDir, "-attrs", "."}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo ir -attrs exited %d: %s", code, errBuf.String())
	}
	for _, want := range []string{
		"main.pureAdd\t[NoSuspend,NoAlloc,NoEscape,NoPanic,NoSafepoint,PureLeaf]",
		"main.fastWrap\t[NoSuspend,NoAlloc,NoEscape,NoPanic,NoSafepoint",
		"main.allocCaller\t[NoSuspend,NoEscape",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("llgo ir -attrs output missing %q:\n%s", want, out.String())
		}
	}

	// 2. `llgo ir -check-attrs` passes when assertions hold (inline + @file).
	attrFile := filepath.Join(modDir, "attrs.txt")
	const fileSpecs = "# CI function attribute assertions\nmain.pureAdd=PureLeaf,NoSuspend,NoAlloc,NoEscape,NoPanic,NoSafepoint\nmain.fastWrap=NoSuspend,NoAlloc,NoSafepoint\n"
	if err := os.WriteFile(attrFile, []byte(fileSpecs), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = runCLI([]string{
		"ir", "-C", modDir, "-cache-dir=" + cacheDir,
		"-check-attrs", "main.allocCaller=NoSuspend",
		"-check-attrs", "@" + attrFile,
		".",
	}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo ir -check-attrs (valid) exited %d: %s", code, errBuf.String())
	}

	// 3. `llgo ir -check-attrs` fails with exact taint chain on violation.
	out.Reset()
	errBuf.Reset()
	code = runCLI([]string{
		"ir", "-C", modDir, "-cache-dir=" + cacheDir,
		"-check-attrs", "main.allocCaller=NoAlloc",
		"-check-attrs", "main.escapeArg=NoEscape",
		".",
	}, nil, &out, &errBuf)
	if code == 0 {
		t.Fatal("expected llgo ir -check-attrs to fail on violated NoAlloc/NoEscape assertions")
	}
	errMsg := errBuf.String()
	for _, want := range []string{
		"main.allocCaller failed NoAlloc",
		"main.allocLeaf",
		"local heap allocation",
		"main.escapeArg failed NoEscape",
		"param#0",
	} {
		if !strings.Contains(errMsg, want) {
			t.Errorf("llgo ir -check-attrs failure missing %q:\n%s", want, errMsg)
		}
	}
}
