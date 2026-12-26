package dag_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// TestE2E_EmbeddedWasmMatrix_WASIExecute compiles and links real wasip1/wasm
// Go programs (core Go + 128-bit math/bits.Mul64, goroutines+channels+select,
// and stdlib fmt+encoding/json) to freestanding .wasm binaries and executes
// them inside wasmtime asserting exact output.
func TestE2E_EmbeddedWasmMatrix_WASIExecute(t *testing.T) {
	be, drv := newPureIRDriver(t)
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
	}

	canWasmObj := probeClangForTriple(t, be, spec.EffectiveTriple())
	wasmLD, _ := exec.LookPath("wasm-ld")
	wasmtime, _ := exec.LookPath("wasmtime")

	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "core_slices_maps_ifaces_closures_defer_mul64",
			src: `package main

import (
	"math/bits"
	"runtime"
)

type Greeter interface{ Greet(string) string }
type Prefix struct{ P string }

func (p Prefix) Greet(s string) string { return p.P + s }

func deferCalc(out *string) (res int) {
	defer func() {
		_ = recover()
		*out += "2"
		res += 10
	}()
	defer func() {
		*out += "1"
		res += 5
	}()
	res = 27
	return res
}

func main() {
	xs := []int{2, 4, 6, 8}
	sum := 0
	for _, x := range xs {
		sum += x
	}
	m := map[string]int{"wasi": 22, "go": 20}
	var g Greeter = Prefix{P: "hi-"}
	cl := func(a int) int { return a + sum }
	var trace string
	dv := deferCalc(&trace)
	hi, lo := bits.Mul64(^uint64(0), ^uint64(0))
	mulOK := hi == (^uint64(0)-1) && lo == 1
	println("WASI-CORE-OK", runtime.GOOS, runtime.GOARCH, g.Greet("wasi"), cl(m["wasi"]+m["go"]), dv, trace, mulOK)
}
`,
			want: "WASI-CORE-OK wasip1 wasm hi-wasi 62 42 12 true",
		},
		{
			name: "goroutines_channels_select",
			src: `package main

func main() {
	ch := make(chan int, 2)
	done := make(chan int)
	go func() {
		ch <- 19
		ch <- 23
		done <- 1
	}()
	<-done
	a := <-ch
	var b int
	select {
	case v := <-ch:
		b = v
	default:
		b = -1
	}
	println("WASI-CORO-OK", a, b, a+b)
}
`,
			want: "WASI-CORO-OK 19 23 42",
		},
		{
			name: "stdlib_fmt_and_json",
			src: `package main

import (
	"encoding/json"
	"fmt"
)

type Msg struct {
	Target string ` + "`json:\"target\"`" + `
	Val    int    ` + "`json:\"val\"`" + `
}

func main() {
	b, err := json.Marshal(Msg{Target: "wasip1", Val: 42})
	if err != nil {
		println("ERR", err.Error())
		return
	}
	var out Msg
	if err := json.Unmarshal(b, &out); err != nil {
		println("ERR", err.Error())
		return
	}
	s := fmt.Sprintf("WASI-JSON-OK %s %d %s", out.Target, out.Val, string(b))
	println(s)
}
`,
			want: `WASI-JSON-OK wasip1 42 {"target":"wasip1","val":42}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			writeTestFile(t, modDir, "go.mod", "module example.com/wasitest\n\ngo 1.24\n")
			writeTestFile(t, modDir, "main.go", tc.src)

			cfg := build.Config{
				Dir: modDir, Target: spec, CRTMode: build.CRTNone, OptLevel: build.OptO2,
			}

			arts, _, err := drv.InspectPackages(context.Background(), cfg, canWasmObj, ".")
			if err != nil {
				t.Fatalf("InspectPackages(wasip1/%s): %v", tc.name, err)
			}
			mainArt := mainPkgArtifact(t, arts, "example.com/wasitest")
			assertNoHostOSLeaksInIR(t, "wasip1/"+tc.name, mainArt.IR)
			if !strings.Contains(mainArt.IR, `target triple = "wasm32-unknown-wasip1"`) {
				t.Fatalf("wasip1/%s IR missing wasm32-unknown-wasip1 triple", tc.name)
			}

			if !canWasmObj || wasmLD == "" || wasmtime == "" {
				t.Skip("clang(wasm32)/wasm-ld/wasmtime unavailable; IR check passed")
			}

			wasmPath := filepath.Join(modDir, tc.name+".wasm")
			cfg.OutputPath = wasmPath
			if _, _, err := drv.BuildWithMetrics(context.Background(), cfg, "."); err != nil {
				t.Fatalf("BuildWithMetrics(wasip1/%s): %v", tc.name, err)
			}
			wasmBytes, err := os.ReadFile(wasmPath)
			if err != nil || len(wasmBytes) < 8 || string(wasmBytes[:4]) != "\x00asm" {
				t.Fatalf("invalid .wasm artifact %s (%d bytes, err=%v)", wasmPath, len(wasmBytes), err)
			}

			wctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(wctx, wasmtime, wasmPath)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("wasmtime %s failed: %v\nstdout=%q\nstderr=%q", tc.name, err, stdout.String(), stderr.String())
			}
			combined := strings.TrimSpace(stdout.String() + "\n" + stderr.String())
			if !strings.Contains(combined, tc.want) {
				t.Fatalf("wasmtime %s output = %q (stdout=%q stderr=%q), want %q",
					tc.name, combined, stdout.String(), stderr.String(), tc.want)
			}
			t.Logf("wasmtime %s PASS: %q", tc.name, combined)
		})
	}
}

// TestE2E_EmbeddedWasmMatrix_JSWasmAndMemory64 verifies js/wasm Emscripten
// (j32 PtrSize=4) and Emscripten memory64 (j64 PtrSize=8) across full-pipeline
// IR emission, clang Wasm object emission, wasm-ld linker planning, linked Wasm
// table/memory limits inspection (whenever wasm-ld exists), and real Node.js
// WebAssembly execution of exported functions when Node is also available.
func TestE2E_EmbeddedWasmMatrix_JSWasmAndMemory64(t *testing.T) {
	be, drv := newPureIRDriver(t)
	targetsDir := filepath.Join("..", "..", "targets")

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/jswasm\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "unsafe"

//go:wasmexport word_width
func wordWidth() int32 {
	var x int
	return int32(unsafe.Sizeof(&x))
}

//go:wasmexport sum_alloc
func sumAlloc(n int32) int32 {
	xs := make([]int32, 0, int(n))
	for i := int32(1); i <= n; i++ {
		xs = append(xs, i)
	}
	var total int32
	for _, v := range xs {
		total += v
	}
	return total
}

func main() {}
`)

	wasmLD, _ := exec.LookPath("wasm-ld")
	nodePath, _ := exec.LookPath("node")

	cases := []struct {
		name        string
		board       string
		wantTriple  string
		wantDLPart  string
		wantPtrSize int64
		wantWasm64  bool
	}{
		{"emscripten_j32", "emscripten", "wasm32-unknown-emscripten", "p:32:32", 4, false},
		{"emscripten_memory64_j64", "emscripten-memory64", "wasm64-unknown-emscripten", "p:64:64", 8, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, err := target.ResolveWithTargetsDir("", "", tc.board, targetsDir)
			if err != nil {
				t.Fatalf("Resolve(%s): %v", tc.board, err)
			}
			if spec.PtrSize() != tc.wantPtrSize || spec.WordSize() != 8 {
				t.Fatalf("%s ptr/word = %d/%d, want %d/8", tc.name, spec.PtrSize(), spec.WordSize(), tc.wantPtrSize)
			}
			spec.WasmInitialMemory = 2 << 20
			spec.WasmMaxMemory = 16 << 20
			spec.WasmStackSize = 65536

			plan, err := linker.PlanLink(linker.Config{
				Target: spec, Tools: &toolchain.NativeToolchain{Linker: "wasm-ld"},
				Output: filepath.Join(t.TempDir(), tc.name+".wasm"), CRTMode: linker.CRTNone,
				Inputs: []linker.Input{{Path: "main.o", Kind: linker.InputObject}},
			})
			if err != nil {
				t.Fatalf("PlanLink(%s): %v", tc.name, err)
			}
			if slices.Contains(plan.Args, "-mwasm64") != tc.wantWasm64 {
				t.Fatalf("%s -mwasm64 mismatch: args=%v", tc.name, plan.Args)
			}
			for _, wantArg := range []string{"--gc-sections", "--initial-memory=2097152", "--max-memory=16777216", "stack-size=65536"} {
				if !slices.Contains(plan.Args, wantArg) {
					t.Fatalf("%s linker plan missing %q: %v", tc.name, wantArg, plan.Args)
				}
			}

			canObj := probeClangForTriple(t, be, tc.wantTriple)
			arts, _, err := drv.InspectPackages(context.Background(), build.Config{
				Dir: modDir, Target: spec, CRTMode: build.CRTNone, OptLevel: build.OptO2,
			}, canObj, ".")
			if err != nil {
				t.Fatalf("InspectPackages(%s): %v", tc.name, err)
			}
			mainArt := mainPkgArtifact(t, arts, "example.com/jswasm")
			assertNoHostOSLeaksInIR(t, tc.name, mainArt.IR)
			if !strings.Contains(mainArt.IR, fmt.Sprintf(`target triple = %q`, tc.wantTriple)) {
				t.Fatalf("%s IR missing triple %q", tc.name, tc.wantTriple)
			}
			if !strings.Contains(mainArt.IR, tc.wantDLPart) {
				t.Fatalf("%s IR missing data layout %q", tc.name, tc.wantDLPart)
			}
			if !strings.Contains(mainArt.IR, `"wasm-export-name"="word_width"`) {
				t.Fatalf("%s IR missing wasm-export-name", tc.name)
			}
			if canObj && (len(mainArt.Object) < 4 || string(mainArt.Object[:4]) != "\x00asm") {
				t.Fatalf("%s object missing Wasm magic (%d bytes)", tc.name, len(mainArt.Object))
			}

			// Link freestanding CShared Wasm reactor, verify Wasm table/memory limits,
			// and execute exports in Node.js when available.
			if !canObj || wasmLD == "" {
				return
			}
			wasmPath := filepath.Join(t.TempDir(), tc.name+".wasm")
			_, _, err = drv.BuildWithMetrics(context.Background(), build.Config{
				Dir: modDir, OutputPath: wasmPath, Target: spec,
				Mode: build.ModeCShared, CRTMode: build.CRTNone, OptLevel: build.OptO2,
			}, ".")
			if err != nil {
				t.Fatalf("BuildWithMetrics(%s reactor): %v", tc.name, err)
			}
			wasmBytes, err := os.ReadFile(wasmPath)
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", wasmPath, err)
			}
			tableFlags, memFlags, hasTable, hasMem, err := wasmTable0AndMem0Flags(wasmBytes)
			if err != nil {
				t.Fatalf("wasmTable0AndMem0Flags(%s): %v", tc.name, err)
			}
			if !hasMem || (memFlags&0x04 != 0) != tc.wantWasm64 {
				t.Fatalf("%s memory[0] limits flags = 0x%02x (present=%v), want memory64=%v",
					tc.name, memFlags, hasMem, tc.wantWasm64)
			}
			if tc.wantWasm64 {
				if !hasTable || tableFlags&0x04 == 0 {
					t.Fatalf("%s table[0] limits flags = 0x%02x (present=%v), want table64 (flag 0x04)",
						tc.name, tableFlags, hasTable)
				}
			} else if hasTable && tableFlags&0x04 != 0 {
				t.Fatalf("%s table[0] limits flags = 0x%02x, want table32", tc.name, tableFlags)
			}

			if nodePath == "" {
				return
			}
			jsScript := fmt.Sprintf(`const fs = require("fs");
const bytes = fs.readFileSync(process.argv[1]);
const wantWasm64 = process.argv[2] === "1";
const table64Probe = new Uint8Array([%s]);
const hasTable64 = WebAssembly.validate(table64Probe);
if (wantWasm64 && !hasTable64) {
  console.log("NODE-NO-TABLE64", process.version);
  process.exit(0);
}
WebAssembly.instantiate(bytes).then(({instance}) => {
  const ww = instance.exports.word_width();
  const sa = instance.exports.sum_alloc(9);
  console.log("NODE-WASM-OK", ww, sa, process.version, "table64Probe=" + hasTable64);
}).catch((err) => {
  console.error("node=" + process.version, "table64Probe=" + hasTable64, err);
  process.exit(1);
});`, formatJSByteList(wasmTable64ProbeBytes))
			wantWasm64Arg := "0"
			if tc.wantWasm64 {
				wantWasm64Arg = "1"
			}
			nctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(nctx, nodePath, "-e", jsScript, wasmPath, wantWasm64Arg)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("node %s failed (table0Flags=0x%02x mem0Flags=0x%02x): %v\n%s",
					tc.name, tableFlags, memFlags, err, out)
			}
			outStr := strings.TrimSpace(string(out))
			if tc.wantWasm64 && strings.HasPrefix(outStr, "NODE-NO-TABLE64") {
				nodeVer := strings.TrimSpace(strings.TrimPrefix(outStr, "NODE-NO-TABLE64"))
				t.Logf("node %s lacks memory64/table64 runtime support (table64Probe=false); IR+object+wasm-ld checks passed (table0Flags=0x%02x mem0Flags=0x%02x)",
					nodeVer, tableFlags, memFlags)
				return
			}
			want := "NODE-WASM-OK 8 45"
			if !strings.Contains(outStr, want) {
				t.Fatalf("node %s output = %q, want %q", tc.name, outStr, want)
			}
			t.Logf("node %s PASS (table0Flags=0x%02x mem0Flags=0x%02x): %q", tc.name, tableFlags, memFlags, outStr)
		})
	}
}

// TestE2E_EmbeddedWasmMatrix_WASIThreads verifies wasip1/wasm configured with
// WASI threads features (+atomics,+bulk-memory,+mutable-globals), validating
// sync/atomic IR emission, target-features propagation, TLS lowering, and
// optional clang object compilation.
func TestE2E_EmbeddedWasmMatrix_WASIThreads(t *testing.T) {
	be, drv := newPureIRDriver(t)
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatalf("target.Resolve(wasip1/wasm): %v", err)
	}
	spec.Features = "+atomics,+bulk-memory,+mutable-globals"
	spec.BuildTags = append(spec.BuildTags, "wasi_threads")
	spec.Finalize()

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/wasithreads\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import "sync/atomic"

var counter atomic.Int32
var wide atomic.Int64

func step(delta int32) int32 {
	v := counter.Add(delta)
	counter.CompareAndSwap(v, v+1)
	wide.Store(int64(counter.Load()))
	return counter.Load()
}

func main() {
	println("WASI-THREADS", step(5), wide.Load())
}
`)

	canObj := probeClangForTriple(t, be, spec.EffectiveTriple())
	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir: modDir, Target: spec, CRTMode: build.CRTNone, OptLevel: build.OptO2,
	}, canObj, ".")
	if err != nil {
		t.Fatalf("InspectPackages(wasi_threads): %v", err)
	}
	mainArt := mainPkgArtifact(t, arts, "example.com/wasithreads")
	if !strings.Contains(mainArt.IR, `target triple = "wasm32-unknown-wasip1"`) {
		t.Fatalf("wasi_threads IR missing wasm32-unknown-wasip1 triple")
	}
	if !strings.Contains(mainArt.IR, `"target-features"="+atomics,+bulk-memory,+mutable-globals"`) {
		t.Fatalf("wasi_threads IR missing target-features:\n%s", mainArt.IR)
	}
	if strings.Contains(mainArt.IR, "thread_local") {
		t.Fatalf("wasi_threads IR unexpectedly emitted native ELF/Mach-O thread_local")
	}
	if canObj && (len(mainArt.Object) < 4 || string(mainArt.Object[:4]) != "\x00asm") {
		t.Fatalf("wasi_threads object missing Wasm magic (%d bytes)", len(mainArt.Object))
	}
}

// wasmTable64ProbeBytes is a minimal spec-compliant WebAssembly module that
// exercises memory64 (limits flag 0x04), table64 (funcref limits flags 0x05:
// i64 index + max), and call_indirect(i64) on table 0. Runtimes lacking full
// memory64+table64 support return false from WebAssembly.validate on it.
var wasmTable64ProbeBytes = []byte{
	0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
	0x01, 0x04, 0x01, 0x60, 0x00, 0x00,
	0x03, 0x02, 0x01, 0x00,
	0x04, 0x05, 0x01, 0x70, 0x05, 0x01, 0x01,
	0x05, 0x03, 0x01, 0x04, 0x01,
	0x0a, 0x09, 0x01, 0x07, 0x00, 0x42, 0x00, 0x11, 0x00, 0x00, 0x0b,
}

// wasmTable64ProbeTableFlagsOffset is the byte offset of Table[0]'s limits
// flags (0x05) inside wasmTable64ProbeBytes.
const wasmTable64ProbeTableFlagsOffset = 22

func formatJSByteList(b []byte) string {
	parts := make([]string, len(b))
	for i, v := range b {
		parts[i] = "0x" + strconv.FormatUint(uint64(v), 16)
	}
	return strings.Join(parts, ",")
}

func wasmTable0AndMem0Flags(wasmBytes []byte) (tableFlags, memFlags byte, hasTable, hasMem bool, err error) {
	if len(wasmBytes) < 8 || string(wasmBytes[:4]) != "\x00asm" {
		return 0, 0, false, false, fmt.Errorf("invalid wasm header (%d bytes)", len(wasmBytes))
	}
	pos := 8
	for pos < len(wasmBytes) {
		secID := wasmBytes[pos]
		pos++
		secLen, n := binary.Uvarint(wasmBytes[pos:])
		if n <= 0 || uint64(len(wasmBytes)-pos-n) < secLen {
			return 0, 0, false, false, fmt.Errorf("truncated wasm section %d at offset %d", secID, pos)
		}
		pos += n
		payload := wasmBytes[pos : pos+int(secLen)]
		pos += int(secLen)

		switch secID {
		case 4: // Table section
			count, cn := binary.Uvarint(payload)
			if cn <= 0 {
				return 0, 0, false, false, fmt.Errorf("invalid wasm table count")
			}
			if count > 0 {
				off := cn
				if off+2 <= len(payload) && payload[off] == 0x40 && payload[off+1] == 0x00 {
					off += 2
				}
				if off+2 > len(payload) {
					return 0, 0, false, false, fmt.Errorf("truncated wasm table[0] entry")
				}
				tableFlags = payload[off+1]
				hasTable = true
			}
		case 5: // Memory section
			count, cn := binary.Uvarint(payload)
			if cn <= 0 {
				return 0, 0, false, false, fmt.Errorf("invalid wasm memory count")
			}
			if count > 0 {
				if cn >= len(payload) {
					return 0, 0, false, false, fmt.Errorf("truncated wasm memory[0] entry")
				}
				memFlags = payload[cn]
				hasMem = true
			}
		}
	}
	return tableFlags, memFlags, hasTable, hasMem, nil
}

func TestWasmTable0AndMem0FlagsAndProbe(t *testing.T) {
	tableFlags, memFlags, hasTable, hasMem, err := wasmTable0AndMem0Flags(wasmTable64ProbeBytes)
	if err != nil {
		t.Fatalf("wasmTable0AndMem0Flags(probe): %v", err)
	}
	if !hasTable || tableFlags != 0x05 || !hasMem || memFlags != 0x04 {
		t.Fatalf("probe flags = (table=0x%02x/%v mem=0x%02x/%v), want (0x05/true, 0x04/true)",
			tableFlags, hasTable, memFlags, hasMem)
	}

	if wasmTable64ProbeBytes[wasmTable64ProbeTableFlagsOffset] != 0x05 {
		t.Fatalf("wasmTable64ProbeBytes[%d] = 0x%02x, want 0x05",
			wasmTable64ProbeTableFlagsOffset, wasmTable64ProbeBytes[wasmTable64ProbeTableFlagsOffset])
	}
	mutatedTable32 := slices.Clone(wasmTable64ProbeBytes)
	mutatedTable32[wasmTable64ProbeTableFlagsOffset] = 0x01 // table32 limits with i64.const 0; call_indirect
	tFlags, mFlags, _, _, err := wasmTable0AndMem0Flags(mutatedTable32)
	if err != nil {
		t.Fatalf("wasmTable0AndMem0Flags(mutated): %v", err)
	}
	if tFlags != 0x01 || mFlags != 0x04 {
		t.Fatalf("mutated flags = (table=0x%02x mem=0x%02x), want (0x01, 0x04)", tFlags, mFlags)
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		return
	}
	js := fmt.Sprintf(`const p64 = new Uint8Array([%s]);
const p32 = new Uint8Array([%s]);
console.log(process.version, WebAssembly.validate(p64), WebAssembly.validate(p32));`,
		formatJSByteList(wasmTable64ProbeBytes), formatJSByteList(mutatedTable32))
	nctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(nctx, nodePath, "-e", js).CombinedOutput()
	if err != nil {
		t.Fatalf("node probe check failed: %v\n%s", err, out)
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) != 3 {
		t.Fatalf("unexpected node probe output %q", string(out))
	}
	// Mutated table32 + i64 call_indirect must NEVER validate on any Node version.
	if fields[2] != "false" {
		t.Fatalf("mutated table32 probe unexpectedly validated on node %s: %q", fields[0], string(out))
	}
	t.Logf("node %s: table64Probe=%s mutatedTable32=%s", fields[0], fields[1], fields[2])
}
