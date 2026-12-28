package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/internal/wasidebug"
	"github.com/xgo-dev/llgo/internal/wasmdebug"
	"github.com/xgo-dev/llgo/internal/wasmpack"
)

func buildTestDWARFWasmForCLI(t *testing.T, srcDir, srcFile string) []byte {
	t.Helper()
	var buf []byte
	buf = append(buf, 0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00)
	// Memory section: 1 wasm32 memory.
	buf = append(buf, 5, 3, 1, 0, 1)
	// Code section: 1 body of length 8 starting at rel offset 2.
	buf = append(buf, 10, 10, 1, 8, 0, 1, 1, 1, 1, 1, 1, 0x0b)
	// Name section: func 0 -> "main.main".
	nameSub := []byte{1, 0, byte(len("main.main"))}
	nameSub = append(nameSub, "main.main"...)
	nameSec := []byte{1, byte(len(nameSub))}
	nameSec = append(nameSec, nameSub...)
	buf = wasmpack.AppendCustomSection(buf, "name", nameSec)

	abbrev := []byte{
		1, 0x11, 1, 0x03, 0x08, 0x1b, 0x08, 0x10, 0x17, 0, 0,
		2, 0x2e, 0, 0x03, 0x08, 0x11, 0x01, 0x12, 0x06, 0, 0,
		0,
	}
	le := binary.LittleEndian
	var u32 [4]byte
	var cuBody bytes.Buffer
	cuBody.WriteByte(1)
	cuBody.WriteString(srcFile)
	cuBody.WriteByte(0)
	cuBody.WriteString(srcDir)
	cuBody.WriteByte(0)
	le.PutUint32(u32[:], 0)
	cuBody.Write(u32[:])
	cuBody.WriteByte(2)
	cuBody.WriteString("main.main")
	cuBody.WriteByte(0)
	le.PutUint32(u32[:], 2)
	cuBody.Write(u32[:])
	le.PutUint32(u32[:], 8)
	cuBody.Write(u32[:])
	cuBody.WriteByte(0)

	var info bytes.Buffer
	le.PutUint32(u32[:], uint32(7+cuBody.Len()))
	info.Write(u32[:])
	info.Write([]byte{4, 0})
	le.PutUint32(u32[:], 0)
	info.Write(u32[:])
	info.WriteByte(4)
	info.Write(cuBody.Bytes())

	var lineHdr bytes.Buffer
	lineHdr.Write([]byte{1, 1, 1, 0xfb, 14, 13, 0, 1, 1, 1, 1, 0, 0, 0, 1, 0, 0, 1, 0})
	lineHdr.WriteString(srcFile)
	lineHdr.Write([]byte{0, 0, 0, 0, 0})
	var lineProg bytes.Buffer
	lineProg.Write([]byte{0, 5, 2})
	le.PutUint32(u32[:], 2)
	lineProg.Write(u32[:])
	lineProg.Write([]byte{5, 1, 3, 6, 1}) // line 7, col 1
	lineProg.Write([]byte{0, 1, 1})

	var lineSec bytes.Buffer
	le.PutUint32(u32[:], uint32(2+4+lineHdr.Len()+lineProg.Len()))
	lineSec.Write(u32[:])
	lineSec.Write([]byte{4, 0})
	le.PutUint32(u32[:], uint32(lineHdr.Len()))
	lineSec.Write(u32[:])
	lineSec.Write(lineHdr.Bytes())
	lineSec.Write(lineProg.Bytes())

	buf = wasmpack.AppendCustomSection(buf, ".debug_abbrev", abbrev)
	buf = wasmpack.AppendCustomSection(buf, ".debug_info", info.Bytes())
	buf = wasmpack.AppendCustomSection(buf, ".debug_line", lineSec.Bytes())
	return buf
}

func TestCLIWasmpackFlagsHelpAndSyntheticBundle(t *testing.T) {
	// Verify help output documents key flags.
	var hOut, hErr bytes.Buffer
	if code := runCLI([]string{"help", "wasmpack"}, nil, &hOut, &hErr); code != 0 {
		t.Fatalf("llgo help wasmpack failed (%d): %s", code, hErr.String())
	}
	for _, want := range []string{
		"usage: llgo wasmpack",
		"-o ", "-out ", "-strip ", "-debug-external", "-sourcemap",
		"-pclntab-sidecar", "-pclntab-load", "-browser-glue", "-workers",
	} {
		if !strings.Contains(hOut.String(), want) {
			t.Errorf("llgo help wasmpack missing %q:\n%s", want, hOut.String())
		}
	}

	// Reject invalid flag combinations cleanly.
	for _, bad := range [][]string{
		{"wasmpack", "-strip=bogus", "app.wasm"},
		{"wasmpack", "-pclntab-load=eager", "app.wasm"},
		{"wasmpack", "-workers=99", "app.wasm"},
		{"wasmpack", "-o", "dir1", "-out", "dir2", "app.wasm"},
		{"wasmpack", filepath.Join(t.TempDir(), "does-not-exist.wasm")},
	} {
		var out, errBuf bytes.Buffer
		if code := runCLI(bad, nil, &out, &errBuf); code == 0 {
			t.Errorf("runCLI(%q) unexpectedly succeeded", bad)
		}
	}

	// Package a synthetic Wasm binary with DWARF via `llgo wasmpack`.
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inWasm := filepath.Join(t.TempDir(), "sample.wasm")
	if err := os.WriteFile(inWasm, buildTestDWARFWasmForCLI(t, srcDir, "main.go"), 0o644); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(t.TempDir(), "bundle")

	var out, errBuf bytes.Buffer
	code := runCLI([]string{
		"wasmpack",
		"-out", outDir,
		"-debug-external",
		"-sourcemap",
		"-embed-sources",
		"-pclntab-sidecar",
		"-pclntab-load=background",
		"-browser-glue",
		"-workers=2",
		"-json",
		inWasm,
	}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo wasmpack failed (%d): %s", code, errBuf.String())
	}

	var manifest wasmpack.PackManifest
	if err := json.Unmarshal(out.Bytes(), &manifest); err != nil {
		t.Fatalf("unmarshal wasmpack -json output: %v\n%s", err, out.String())
	}
	if manifest.Wasm != "sample.wasm" || manifest.ExternalDebug != "sample.debug.wasm" ||
		manifest.SourceMap != "sample.wasm.map" || manifest.Pclntab != "sample.wasm.pclntab" ||
		manifest.PclntabLoad != "background" || !manifest.COOPCOEPRequired {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}

	deployed, err := os.ReadFile(filepath.Join(outDir, "sample.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	debugMod, err := os.ReadFile(filepath.Join(outDir, "sample.debug.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	if err := wasmpack.VerifyExternalDebug(deployed, debugMod); err != nil {
		t.Fatalf("VerifyExternalDebug: %v", err)
	}
	pclnRaw, err := os.ReadFile(filepath.Join(outDir, "sample.wasm.pclntab"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := objpcln.ParseAndVerifyExternalPCLN(pclnRaw, deployed); err != nil {
		t.Fatalf("objpcln.ParseAndVerifyExternalPCLN: %v", err)
	}
}

func probeClangWasm32(t *testing.T) bool {
	t.Helper()
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		return false
	}
	if _, err := exec.LookPath("wasm-ld"); err != nil {
		return false
	}
	tmp := t.TempDir()
	ir := filepath.Join(tmp, "probe.ll")
	obj := filepath.Join(tmp, "probe.o")
	if err := os.WriteFile(ir, []byte("target triple = \"wasm32-unknown-wasip1\"\ndefine void @f() { ret void }\n"), 0o644); err != nil {
		return false
	}
	cmd := exec.Command(clangPath, "-x", "ir", "-target", "wasm32-unknown-wasip1", "-c", ir, "-o", obj)
	return cmd.Run() == nil
}

func TestCLIWasmpackAndWasmSidecarsE2E(t *testing.T) {
	if runtime.GOARCH == "wasm" {
		t.Skip("skipped under wasm")
	}
	if !probeClangWasm32(t) {
		t.Skip("clang wasm32-unknown-wasip1 target or wasm-ld not available")
	}
	wasmtimePath, _ := exec.LookPath("wasmtime")

	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/wasmpacke2e\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const mainSrc = `package main

//go:noinline
func compute(a, b int) int {
	return a*3 + b
}

func main() {
	println("WASMPACK-E2E-OK", compute(11, 9))
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runWasmtime := func(t *testing.T, wasmPath string) {
		t.Helper()
		if wasmtimePath == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, wasmtimePath, wasmPath).CombinedOutput()
		if err != nil {
			t.Fatalf("wasmtime %s failed: %v\n%s", wasmPath, err, out)
		}
		if !strings.Contains(string(out), "WASMPACK-E2E-OK 42") {
			t.Fatalf("wasmtime %s output = %q, want WASMPACK-E2E-OK 42", wasmPath, string(out))
		}
	}

	// 1. `llgo wasmpack` building & packaging a real Go package for wasip1/wasm.
	packDir := filepath.Join(t.TempDir(), "dist")
	var pOut, pErr bytes.Buffer
	if code := runCLI([]string{
		"-C", modDir,
		"wasmpack",
		"-target=wasi",
		"-O1",
		"-cache-dir=" + cacheDir,
		"-o", packDir,
		"-name", "demo.wasm",
		"-debug-external",
		"-sourcemap",
		"-embed-sources",
		"-pclntab-sidecar",
		"-pclntab-load=lazy",
		"-browser-glue",
		".",
	}, nil, &pOut, &pErr); code != 0 {
		t.Fatalf("llgo wasmpack E2E failed (%d): %s", code, pErr.String())
	}

	deployedPath := filepath.Join(packDir, "demo.wasm")
	debugPath := filepath.Join(packDir, "demo.debug.wasm")
	mapPath := filepath.Join(packDir, "demo.wasm.map")
	pclnPath := filepath.Join(packDir, "demo.wasm.pclntab")

	deployedBytes, err := os.ReadFile(deployedPath)
	if err != nil {
		t.Fatal(err)
	}
	debugBytes, err := os.ReadFile(debugPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := wasmpack.VerifyExternalDebug(deployedBytes, debugBytes); err != nil {
		t.Fatalf("packaged VerifyExternalDebug failed: %v", err)
	}
	if u, ok, err := wasmpack.SourceMapURL(deployedBytes); err != nil || !ok || u != "demo.wasm.map" {
		t.Fatalf("packaged sourceMappingURL = (%q, %v, %v)", u, ok, err)
	}

	// Verify Source Map v3 JSON contains main.go and non-empty VLQ mappings.
	mapRaw, err := os.ReadFile(mapPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsedMap struct {
		Version        int       `json:"version"`
		File           string    `json:"file"`
		Sources        []string  `json:"sources"`
		Mappings       string    `json:"mappings"`
		SourcesContent []*string `json:"sourcesContent"`
	}
	if err := json.Unmarshal(mapRaw, &parsedMap); err != nil {
		t.Fatalf("invalid demo.wasm.map: %v", err)
	}
	if parsedMap.Version != 3 || parsedMap.File != "demo.wasm" || parsedMap.Mappings == "" {
		t.Fatalf("unexpected source map: version=%d file=%q mappingsLen=%d", parsedMap.Version, parsedMap.File, len(parsedMap.Mappings))
	}
	foundMainSrc := false
	for _, s := range parsedMap.Sources {
		if strings.HasSuffix(s, "main.go") {
			foundMainSrc = true
			break
		}
	}
	if !foundMainSrc {
		t.Fatalf("demo.wasm.map sources missing main.go: %v", parsedMap.Sources)
	}

	// Verify .pclntab sidecar with objpcln AND `llgo tool symbolize`!
	pclnRaw, err := os.ReadFile(pclnPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := objpcln.ParseAndVerifyExternalPCLN(pclnRaw, deployedBytes); err != nil {
		t.Fatalf("objpcln.ParseAndVerifyExternalPCLN(packaged): %v", err)
	}
	sc, err := wasmpack.DecodePclntabSidecar(pclnRaw)
	if err != nil {
		t.Fatal(err)
	}
	var computePC uint64
	for _, e := range sc.Entries {
		if e.FuncName == "main.compute" || strings.HasSuffix(e.FuncName, ".compute") {
			computePC = e.PC
			break
		}
	}
	if computePC == 0 {
		t.Fatalf("expected main.compute in packaged pclntab (%d entries)", len(sc.Entries))
	}
	var symOut, symErr bytes.Buffer
	if code := runCLI([]string{"tool", "symbolize", "-pclntab", pclnPath, deployedPath, fmt.Sprintf("0x%x", computePC)}, nil, &symOut, &symErr); code != 0 {
		t.Fatalf("llgo tool symbolize on wasm pclntab failed (%d): %s", code, symErr.String())
	}
	if !strings.Contains(symOut.String(), "compute") || !strings.Contains(symOut.String(), "main.go:") {
		t.Fatalf("llgo tool symbolize output unexpected: %q", symOut.String())
	}

	runWasmtime(t, deployedPath)

	// 2. `llgo build -target=wasi -debug-artifact=external -pclntab=external -pclntab-load=required`
	buildDir := t.TempDir()
	builtWasm := filepath.Join(buildDir, "app.wasm")
	var bOut, bErr bytes.Buffer
	if code := runCLI([]string{
		"-C", modDir,
		"build",
		"-target=wasi",
		"-O1",
		"-cache-dir=" + cacheDir,
		"-debug-artifact=external",
		"-pclntab=external",
		"-pclntab-load=required",
		"-o", builtWasm,
		".",
	}, nil, &bOut, &bErr); code != 0 {
		t.Fatalf("llgo build wasi external debug+pcln failed (%d): %s", code, bErr.String())
	}
	builtBytes, err := os.ReadFile(builtWasm)
	if err != nil {
		t.Fatal(err)
	}
	if has, _ := wasmdebug.HasDWARF(builtBytes); has {
		t.Fatal("built -debug-artifact=external app.wasm still contains DWARF")
	}
	if _, ok, err := wasmdebug.DebuggerRecord(builtBytes); err != nil || !ok {
		t.Fatalf("built app.wasm missing debugger ABI record: ok=%v err=%v", ok, err)
	}
	if _, err := wasidebug.LoadModule(builtWasm, nil); err != nil {
		t.Fatalf("wasidebug.LoadModule(built app.wasm): %v", err)
	}
	builtPCLN, err := os.ReadFile(builtWasm + ".pclntab")
	if err != nil {
		t.Fatalf("missing built app.wasm.pclntab: %v", err)
	}
	if _, _, _, err := objpcln.ParseAndVerifyExternalPCLN(builtPCLN, builtBytes); err != nil {
		t.Fatalf("objpcln.ParseAndVerifyExternalPCLN(built app.wasm): %v", err)
	}
	if jsRaw, err := os.ReadFile(builtWasm + ".pclntab.js"); err != nil || !strings.Contains(string(jsRaw), `LLGO_PCLNTAB_LOAD = "required"`) {
		t.Fatalf("built app.wasm.pclntab.js invalid: err=%v content=%q", err, string(jsRaw))
	}
	runWasmtime(t, builtWasm)

	// 3. `llgo build -target=wasi -debug-artifact=none`
	noneWasm := filepath.Join(t.TempDir(), "none.wasm")
	var nOut, nErr bytes.Buffer
	if code := runCLI([]string{
		"-C", modDir,
		"build",
		"-target=wasi",
		"-O1",
		"-cache-dir=" + cacheDir,
		"-debug-artifact=none",
		"-o", noneWasm,
		".",
	}, nil, &nOut, &nErr); code != 0 {
		t.Fatalf("llgo build wasi -debug-artifact=none failed (%d): %s", code, nErr.String())
	}
	noneBytes, err := os.ReadFile(noneWasm)
	if err != nil {
		t.Fatal(err)
	}
	if has, _ := wasmdebug.HasDWARF(noneBytes); has {
		t.Fatal("built -debug-artifact=none wasm still contains DWARF")
	}
	runWasmtime(t, noneWasm)

	// 4. `llgo build -target=wasi -pclntab=external -ldflags="-s -w"` (without -g):
	//    verifies line-table extraction -> rich .pclntab + stripped deployed .wasm.
	stripPCLNWasm := filepath.Join(t.TempDir(), "stripped-ext.wasm")
	var spOut, spErr bytes.Buffer
	if code := runCLI([]string{
		"-C", modDir,
		"build",
		"-target=wasi",
		"-O1",
		"-cache-dir=" + cacheDir,
		"-ldflags=-s -w",
		"-pclntab=external",
		"-pclntab-load=background",
		"-o", stripPCLNWasm,
		".",
	}, nil, &spOut, &spErr); code != 0 {
		t.Fatalf("llgo build wasi -ldflags='-s -w' -pclntab=external failed (%d): %s", code, spErr.String())
	}
	stripBytes, err := os.ReadFile(stripPCLNWasm)
	if err != nil {
		t.Fatal(err)
	}
	if has, _ := wasmdebug.HasDWARF(stripBytes); has {
		t.Fatal("stripped -pclntab=external wasm unexpectedly retained DWARF")
	}
	if _, hasName, _ := wasmpack.CustomSection(stripBytes, "name"); hasName {
		t.Fatal("stripped -ldflags=-s -pclntab=external wasm unexpectedly retained name section")
	}
	stripSidecar, err := os.ReadFile(stripPCLNWasm + ".pclntab")
	if err != nil {
		t.Fatalf("missing stripped-ext.wasm.pclntab: %v", err)
	}
	if _, _, _, err := objpcln.ParseAndVerifyExternalPCLN(stripSidecar, stripBytes); err != nil {
		t.Fatalf("objpcln.ParseAndVerifyExternalPCLN(stripped): %v", err)
	}
	stripSC, err := wasmpack.DecodePclntabSidecar(stripSidecar)
	if err != nil {
		t.Fatal(err)
	}
	foundComputeWithLine := false
	for _, e := range stripSC.Entries {
		if (e.FuncName == "main.compute" || strings.HasSuffix(e.FuncName, ".compute")) &&
			strings.HasSuffix(e.File, "main.go") && e.Line > 0 {
			foundComputeWithLine = true
			break
		}
	}
	if !foundComputeWithLine {
		t.Fatalf("stripped -pclntab=external sidecar missing main.compute with main.go line info (%d entries)", len(stripSC.Entries))
	}
	runWasmtime(t, stripPCLNWasm)
}
