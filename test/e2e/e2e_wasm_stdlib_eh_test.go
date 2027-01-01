package e2e

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestE2E_WasmStdlibJSONAndOverlay verifies that real Go stdlib programs
// importing os, fmt, encoding/json, regexp, sort, encoding/base64, maps, and
// math/rand link cleanly for both wasip1/wasm and js/wasm with zero duplicate
// symbol errors (such as runtime.mapaccess1) and execute accurately on wasmtime.
func TestE2E_WasmStdlibJSONAndOverlay(t *testing.T) {
	t.Parallel()

	_, canWasmObj := probeClangForTriple(t, "wasm32-unknown-wasip1")
	wasmLD, _ := exec.LookPath("wasm-ld")
	wasmtime, _ := exec.LookPath("wasmtime")
	if !canWasmObj || wasmLD == "" {
		t.Skip("clang(wasm32) or wasm-ld unavailable")
	}

	const stdlibSrc = `package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand"
	"os"
	"regexp"
	"sort"
)

type Item struct {
	Name   string         ` + "`json:\"name\"`" + `
	Counts []int          ` + "`json:\"counts\"`" + `
	Meta   map[string]int ` + "`json:\"meta\"`" + `
}

func main() {
	it := Item{
		Name:   "llgo-wasi",
		Counts: []int{3, 1, 2},
		Meta:   map[string]int{"b": 2, "a": 1},
	}
	sort.Ints(it.Counts)
	data, err := json.Marshal(it)
	if err != nil {
		fmt.Println("marshal err:", err)
		os.Exit(1)
	}
	var out Item
	if err := json.Unmarshal(data, &out); err != nil {
		fmt.Println("unmarshal err:", err)
		os.Exit(1)
	}
	re := regexp.MustCompile("[a-z]+-[a-z]+")
	matched := re.FindString(out.Name)
	b64 := base64.StdEncoding.EncodeToString([]byte(matched))
	cloned := maps.Clone(out.Meta)
	rng := rand.New(rand.NewSource(42))
	fmt.Printf("json=%s match=%s b64=%s cloned_a=%d cloned_b=%d counts=%v rand=%d args=%d\n",
		string(data), matched, b64, cloned["a"], cloned["b"], out.Counts, rng.Intn(100), len(os.Args))
}
`

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/wasistdlib\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", stdlibSrc)

	mhDir := t.TempDir()
	writeTestFile(t, mhDir, "go.mod", "module example.com/wasimaphash\n\ngo 1.24\n")
	writeTestFile(t, mhDir, "main.go", `package main

import "hash/maphash"

func main() {
	var h maphash.Hash
	h.WriteString("llgo-wasi")
	if h.Sum64() == 0 {
		panic("zero hash")
	}
	println("WASI-MAPHASH-OK")
}
`)

	runWasm := func(t *testing.T, wasmPath string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, wasmtime, wasmPath)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("wasmtime %s failed: %v\nstdout=%q\nstderr=%q", wasmPath, err, stdout.String(), stderr.String())
		}
		return strings.TrimSpace(stdout.String() + "\n" + stderr.String())
	}

	t.Run("wasip1_stdlib", func(t *testing.T) {
		t.Parallel()
		wasiOut := filepath.Join(t.TempDir(), "stdlib_wasi.wasm")
		llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: wasiOut,
			Opt:    "-O2",
			Env:    []string{"GOOS=wasip1", "GOARCH=wasm"},
		})
		wasiBytes, err := os.ReadFile(wasiOut)
		if err != nil || len(wasiBytes) < 8 || string(wasiBytes[:4]) != "\x00asm" {
			t.Fatalf("invalid wasip1/wasm output %s (len=%d err=%v)", wasiOut, len(wasiBytes), err)
		}
		if wasmtime == "" {
			return
		}
		got := runWasm(t, wasiOut)
		want := `json={"name":"llgo-wasi","counts":[1,2,3],"meta":{"a":1,"b":2}} match=llgo-wasi b64=bGxnby13YXNp cloned_a=1 cloned_b=2 counts=[1 2 3] rand=5`
		if !strings.Contains(got, want) {
			t.Fatalf("wasmtime stdlib output = %q, want substring %q", got, want)
		}
		t.Logf("wasmtime stdlib PASS: %s", got)
	})

	t.Run("js_stdlib", func(t *testing.T) {
		t.Parallel()
		jsOut := filepath.Join(t.TempDir(), "stdlib_js.wasm")
		llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: jsOut,
			Opt:    "-O2",
			Env:    []string{"GOOS=js", "GOARCH=wasm"},
		})
		jsBytes, err := os.ReadFile(jsOut)
		if err != nil || len(jsBytes) < 8 || string(jsBytes[:4]) != "\x00asm" {
			t.Fatalf("invalid js/wasm output %s (len=%d err=%v)", jsOut, len(jsBytes), err)
		}
	})

	// Also verify standalone hash/maphash links without duplicate mapaccess1.
	t.Run("wasip1_maphash", func(t *testing.T) {
		t.Parallel()
		mhOut := filepath.Join(t.TempDir(), "maphash.wasm")
		llgoBuild(t, buildOpts{
			Dir:    mhDir,
			Output: mhOut,
			Opt:    "-O2",
			Env:    []string{"GOOS=wasip1", "GOARCH=wasm"},
		})
		if wasmtime == "" {
			return
		}
		mhGot := runWasm(t, mhOut)
		if !strings.Contains(mhGot, "WASI-MAPHASH-OK") {
			t.Fatalf("wasmtime maphash output = %q, want WASI-MAPHASH-OK", mhGot)
		}
	})
}

// TestE2E_WasmPanicDeferRecover exercises full panic + defer + recover()
// semantics on wasip1/wasm (executed under default wasmtime with zero special
// flags) and compiles cleanly for js/wasm.
func TestE2E_WasmPanicDeferRecover(t *testing.T) {
	t.Parallel()

	_, canWasmObj := probeClangForTriple(t, "wasm32-unknown-wasip1")
	wasmLD, _ := exec.LookPath("wasm-ld")
	wasmtime, _ := exec.LookPath("wasmtime")
	if !canWasmObj || wasmLD == "" {
		t.Skip("clang(wasm32) or wasm-ld unavailable")
	}

	const ehSrc = `package main

import (
	"fmt"
	"os"
	"runtime"
)

//go:noinline
func fail(msg string) {
	fmt.Println("FAIL:", msg)
	os.Exit(1)
}

//go:noinline
func basicRecover() (got any) {
	defer func() {
		got = recover()
	}()
	panic("hello-wasi")
}

//go:noinline
func multiDeferLIFO() (order string, rec any) {
	defer func() {
		order += "1"
		rec = recover()
	}()
	defer func() {
		order += "2"
	}()
	defer func() {
		order += "3"
	}()
	panic("lifo-boom")
}

//go:noinline
func dynamicLoopDeferLIFO(n int) (order string, rec any) {
	defer func() {
		rec = recover()
	}()
	for i := 0; i < n; i++ {
		k := i
		defer func() {
			order += fmt.Sprintf("%d", k)
		}()
	}
	panic("dyn-boom")
}

//go:noinline
func repanicInner() {
	defer func() {
		r := recover()
		if s, ok := r.(string); ok {
			panic("re:" + s)
		}
	}()
	panic("orig")
}

//go:noinline
func repanicOuter() (got any) {
	defer func() {
		got = recover()
	}()
	repanicInner()
	return nil
}

//go:noinline
func replaceInDefer() (got any) {
	defer func() {
		got = recover()
	}()
	defer func() {
		panic("replaced")
	}()
	panic("original")
}

//go:noinline
func panicNilRecover() (got any) {
	defer func() {
		got = recover()
	}()
	panic(nil)
}

//go:noinline
func sliceBoundsRecover(s []int, idx int) (got any) {
	defer func() {
		got = recover()
	}()
	_ = s[idx]
	return nil
}

//go:noinline
func nilDerefRecover(p *int) (got any) {
	defer func() {
		got = recover()
	}()
	_ = *p
	return nil
}

//go:noinline
func divZeroRecover(a, b int) (got any) {
	defer func() {
		got = recover()
	}()
	_ = a / b
	return nil
}

//go:noinline
func namedReturnRecover() (res int) {
	res = 42
	defer func() {
		if recover() != nil {
			res += 8
		}
	}()
	panic("named")
}

//go:noinline
func indirectHelper() any {
	return recover()
}

//go:noinline
func indirectRecoverInner(indirectGot *any) {
	defer func() {
		*indirectGot = indirectHelper()
	}()
	panic("indirect-miss")
}

//go:noinline
func indirectRecoverTest() (indirectGot any, outerGot any) {
	defer func() {
		outerGot = recover()
	}()
	indirectRecoverInner(&indirectGot)
	return
}

//go:noinline
func directDeferRecoverInner() {
	defer recover()
	panic("defer-recover-miss")
}

//go:noinline
func directDeferRecoverTest() (outerGot any) {
	defer func() {
		outerGot = recover()
	}()
	directDeferRecoverInner()
	return nil
}

//go:noinline
func nestedDeferRecoverTest() (got string) {
	got = "ok"
	defer func() {
		defer recover()
	}()
	panic("nested-defer-recover")
}

//go:noinline
func nestedPanicRecoverTest() (inner any, outer any) {
	defer func() {
		outer = recover()
	}()
	defer func() {
		defer func() {
			inner = recover()
		}()
		panic("inner-val")
	}()
	panic("outer-val")
}

//go:noinline
func doubleNestedRecoverTest() (inner any, outerCaught bool) {
	outerCaught = true
	defer func() {
		defer recover()
		defer func() {
			inner = recover()
		}()
		panic("inner-double")
	}()
	panic("outer-double")
}

//go:noinline
func recoverOnce() (n int) {
	defer func() {
		if r := recover(); r == "loop" {
			n = 1
		}
		if r2 := recover(); r2 != nil {
			n = -1
		}
	}()
	panic("loop")
}

func main() {
	if r := basicRecover(); r != "hello-wasi" {
		fail(fmt.Sprintf("basicRecover=%v", r))
	}
	if ord, r := multiDeferLIFO(); ord != "321" || r != "lifo-boom" {
		fail(fmt.Sprintf("multiDeferLIFO=%q %v", ord, r))
	}
	if ord, r := dynamicLoopDeferLIFO(4); ord != "3210" || r != "dyn-boom" {
		fail(fmt.Sprintf("dynamicLoopDeferLIFO=%q %v", ord, r))
	}
	if r := repanicOuter(); r != "re:orig" {
		fail(fmt.Sprintf("repanicOuter=%v", r))
	}
	if r := replaceInDefer(); r != "replaced" {
		fail(fmt.Sprintf("replaceInDefer=%v", r))
	}
	if r := panicNilRecover(); r == nil {
		fail("panicNilRecover=nil")
	} else if _, ok := r.(*runtime.PanicNilError); !ok {
		fail(fmt.Sprintf("panicNilRecover type=%T", r))
	}
	if r := sliceBoundsRecover([]int{1, 2, 3}, 10); r == nil {
		fail("sliceBoundsRecover=nil")
	}
	if r := nilDerefRecover(nil); r == nil {
		fail("nilDerefRecover=nil")
	}
	if r := divZeroRecover(10, 0); r == nil {
		fail("divZeroRecover=nil")
	}
	if v := namedReturnRecover(); v != 50 {
		fail(fmt.Sprintf("namedReturnRecover=%d", v))
	}
	if ind, out := indirectRecoverTest(); ind != nil || out != "indirect-miss" {
		fail(fmt.Sprintf("indirectRecover ind=%v out=%v", ind, out))
	}
	if out := directDeferRecoverTest(); out != "defer-recover-miss" {
		fail(fmt.Sprintf("directDeferRecover out=%v", out))
	}
	if s := nestedDeferRecoverTest(); s != "ok" {
		fail(fmt.Sprintf("nestedDeferRecover=%q", s))
	}
	if in, out := nestedPanicRecoverTest(); in != "inner-val" || out != "outer-val" {
		fail(fmt.Sprintf("nestedPanicRecover in=%v out=%v", in, out))
	}
	if in, ok := doubleNestedRecoverTest(); in != "inner-double" || !ok {
		fail(fmt.Sprintf("doubleNestedRecover in=%v ok=%v", in, ok))
	}
	sum := 0
	for i := 0; i < 1000; i++ {
		sum += recoverOnce()
	}
	if sum != 1000 {
		fail(fmt.Sprintf("loop sum=%d", sum))
	}
	fmt.Println("WASI-PANIC-RECOVER-ALL-PASS")
}
`

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/wasieh\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", ehSrc)

	uncaughtDir := t.TempDir()
	writeTestFile(t, uncaughtDir, "go.mod", "module example.com/wasiuncaught\n\ngo 1.24\n")
	writeTestFile(t, uncaughtDir, "main.go", `package main

func main() {
	defer func() {
		println("defer-before-crash")
	}()
	panic("uncaught-boom")
}
`)

	t.Run("wasip1_eh", func(t *testing.T) {
		t.Parallel()
		wasiOut := filepath.Join(t.TempDir(), "eh_wasi.wasm")
		llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: wasiOut,
			Opt:    "-O2",
			Env:    []string{"GOOS=wasip1", "GOARCH=wasm"},
		})
		if wasmtime == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, wasmtime, wasiOut)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("wasmtime EH suite failed: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "WASI-PANIC-RECOVER-ALL-PASS") {
			t.Fatalf("unexpected EH output: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	t.Run("js_eh", func(t *testing.T) {
		t.Parallel()
		jsOut := filepath.Join(t.TempDir(), "eh_js.wasm")
		llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: jsOut,
			Opt:    "-O2",
			Env:    []string{"GOOS=js", "GOARCH=wasm"},
		})
		jsBytes, err := os.ReadFile(jsOut)
		if err != nil || len(jsBytes) < 8 || string(jsBytes[:4]) != "\x00asm" {
			t.Fatalf("invalid js/wasm EH output %s (len=%d err=%v)", jsOut, len(jsBytes), err)
		}
	})

	t.Run("wasip1_uncaught", func(t *testing.T) {
		t.Parallel()
		uncaughtOut := filepath.Join(t.TempDir(), "uncaught.wasm")
		llgoBuild(t, buildOpts{
			Dir:    uncaughtDir,
			Output: uncaughtOut,
			Opt:    "-O2",
			Env:    []string{"GOOS=wasip1", "GOARCH=wasm"},
		})
		if wasmtime == "" {
			return
		}
		uctx, ucancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ucancel()
		ucmd := exec.CommandContext(uctx, wasmtime, uncaughtOut)
		var uOut, uErr bytes.Buffer
		ucmd.Stdout = &uOut
		ucmd.Stderr = &uErr
		uRunErr := ucmd.Run()
		if uRunErr == nil {
			t.Fatalf("uncaught panic unexpectedly exited 0: stdout=%q stderr=%q", uOut.String(), uErr.String())
		}
		var exitErr *exec.ExitError
		if !errors.As(uRunErr, &exitErr) || exitErr.ExitCode() == 0 {
			t.Fatalf("expected non-zero exit status for uncaught panic, got %v", uRunErr)
		}
		combined := uOut.String() + "\n" + uErr.String()
		if !strings.Contains(combined, "defer-before-crash") || !strings.Contains(combined, "panic: uncaught-boom") {
			t.Fatalf("uncaught panic output missing defer or message: %q", combined)
		}
		t.Logf("wasmtime EH PASS + uncaught exit=%d", exitErr.ExitCode())
	})
}

// TestWasm32ReflectCallNativeCallbackArray verifies issue #3189 end-to-end on
// wasip1/wasm: 4-byte //llgo:cdecl native function pointers inside scalars,
// arrays ([2]Callback64), structs, and reflect.MakeFunc flatten to bare i32
// leaves instead of 8-byte GoPtrMemT { ptr, i32 } pairs.
func TestWasm32ReflectCallNativeCallbackArray(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("wasm-ld"); err != nil {
		t.Skip("wasm-ld not found on PATH")
	}

	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/wasm_cdecl_cb\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(`package main

import (
	"fmt"
	"reflect"
)

//llgo:cdecl
type Callback64 func(int64) int64

type Box struct{ F Callback64 }
type Pair struct {
	F   Callback64
	Tag uint32
}

func add10(x int64) int64 { return x + 10 }
func mul2(x int64) int64  { return x * 2 }

func echoScalar(x Callback64) Callback64     { return x }
func echoArr2(x [2]Callback64) [2]Callback64 { return x }
func echoPair(x Pair) (Pair, uint32)         { return x, 1234567 }
func echoNested(x [2]Box) [2]Box             { return x }

func main() {
	c1, c2 := Callback64(add10), Callback64(mul2)
	v0 := reflect.ValueOf(echoScalar).Call([]reflect.Value{reflect.ValueOf(c1)})[0].Interface().(Callback64)
	if v0(5) != 15 {
		panic("scalar")
	}
	v1 := reflect.ValueOf(echoArr2).Call([]reflect.Value{reflect.ValueOf([2]Callback64{c1, c2})})[0].Interface().([2]Callback64)
	if v1[0](5) != 15 || v1[1](5) != 10 {
		panic("arr2")
	}
	out2 := reflect.ValueOf(echoPair).Call([]reflect.Value{reflect.ValueOf(Pair{F: c2, Tag: 77})})
	p2 := out2[0].Interface().(Pair)
	if p2.F(9) != 18 || p2.Tag != 77 || out2[1].Uint() != 1234567 {
		panic("pair")
	}
	v3 := reflect.ValueOf(echoNested).Call([]reflect.Value{reflect.ValueOf([2]Box{{c1}, {c2}})})[0].Interface().([2]Box)
	if v3[0].F(4) != 14 || v3[1].F(4) != 8 {
		panic("nested")
	}
	mf := reflect.MakeFunc(reflect.TypeOf(echoArr2), func(args []reflect.Value) []reflect.Value {
		in := args[0].Interface().([2]Callback64)
		return []reflect.Value{reflect.ValueOf([2]Callback64{in[1], in[0]})}
	}).Interface().(func([2]Callback64) [2]Callback64)
	swapped := mf([2]Callback64{c1, c2})
	if swapped[0](5) != 10 || swapped[1](5) != 15 {
		panic("makefunc")
	}
	fmt.Println("PASS wasm32 cdecl callback reflect")
}
`), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	wasmOut := filepath.Join(t.TempDir(), "wasm_cdecl_cb.wasm")
	llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: wasmOut,
		Opt:    "-O2",
		Env:    []string{"GOOS=wasip1", "GOARCH=wasm"},
	})
	wasmtime, err := exec.LookPath("wasmtime")
	if err != nil {
		t.Skip("wasmtime not found on PATH; WASI build succeeded")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, wasmtime, wasmOut)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("wasmtime failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "PASS wasm32 cdecl callback reflect") {
		t.Fatalf("unexpected output: %s", out)
	}
}
