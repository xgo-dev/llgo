//go:build !llgo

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

package wasidebug

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/internal/browserdebug"
	"github.com/xgo-dev/llgo/internal/debugabi"
	"github.com/xgo-dev/llgo/internal/wasmdebug"
)

func TestAdapterTransport(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python 3 is unavailable")
	}
	_, plugin, err := Prepare(t.TempDir(), sessionFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, python, "testdata/adapter_test.py", plugin).CombinedOutput()
	if err != nil {
		t.Fatalf("WASI adapter transport: %v\n%s", err, output)
	}
}

func sessionFixture(t *testing.T) *browserdebug.Bundle {
	t.Helper()
	raw, err := wasmdebug.SetDebuggerRecord([]byte{'\x00', 'a', 's', 'm', 1, 0, 0, 0}, debugabi.NewRecord(4, debugabi.ByteOrderLittle))
	if err != nil {
		t.Fatal(err)
	}
	raw, id, err := wasmdebug.EnsureBuildID(raw)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "original.wasm")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return &browserdebug.Bundle{SymbolsPath: path, Index: browserdebug.Index{
		Contract: "llgo.browser.debug", Version: browserdebug.IndexVersion, BuildID: hex.EncodeToString(id),
		Sources: []browserdebug.Source{}, Types: []browserdebug.Type{}, Variables: []browserdebug.Variable{},
		Record: browserdebug.Record{
			RecordVersion:        debugabi.RecordVersion,
			SchemaVersion:        debugabi.SchemaVersion,
			RuntimeLayoutVersion: debugabi.RuntimeLayoutVersion,
			LLGoABIVersion:       debugabi.LLGoABIVersion,
			PointerSize:          4,
			ByteOrder:            debugabi.ByteOrderLittle,
		},
	}}
}

func TestPrivateSessionAndDecoderCompatibility(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is unavailable")
	}
	bundle := sessionFixture(t)
	directory := filepath.Join(t.TempDir(), "private session with spaces")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	module, plugin, err := Prepare(directory, bundle)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(module)
	if err != nil {
		t.Fatal(err)
	}
	if plugin != filepath.Join(directory, "llgo_wasi.py") {
		t.Fatalf("unexpected LLDB plugin path: %s", plugin)
	}
	// The running engine and decoder own a snapshot, not the mutable source.
	if err := os.WriteFile(bundle.SymbolsPath, []byte("replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(module)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("source mutation changed the private module: %v", err)
	}
	run := func() ([]byte, error) {
		cmd := exec.Command(node, filepath.Join(directory, "decoder.js"))
		cmd.Stdin = strings.NewReader("{\"expression\":\"$goroutines\",\"depth\":0,\"stopId\":\"1\"}\n")
		return cmd.CombinedOutput()
	}
	output, err := run()
	if err != nil || !bytes.Contains(output, []byte("goroutine inspection unavailable")) || bytes.Contains(output, []byte(`"read"`)) {
		t.Fatalf("ordinary module decoder status: %v\n%s", err, output)
	}
	// Unsupported schema disables presentation before any memory request.
	var schema map[string]any
	if err := json.Unmarshal(debugabi.SchemaV1(), &schema); err != nil {
		t.Fatal(err)
	}
	schema["schema_version"] = 99
	changed, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "schema.json"), changed, 0o600); err != nil {
		t.Fatal(err)
	}
	output, err = run()
	if err == nil || !bytes.Contains(output, []byte("unsupported LLGo debugger schema")) || bytes.Contains(output, []byte(`"read"`)) {
		t.Fatalf("unsupported module used runtime memory: %v\n%s", err, output)
	}
}

func TestPrepareUnavailableArtifacts(t *testing.T) {
	bundle := sessionFixture(t)
	if err := os.Remove(bundle.SymbolsPath); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Prepare(t.TempDir(), bundle); err == nil {
		t.Fatal("prepared a session without its executable module")
	}
	bundle = sessionFixture(t)
	directory := t.TempDir()
	if err := os.Mkdir(filepath.Join(directory, "module.wasm"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Prepare(directory, bundle); err == nil {
		t.Fatal("prepared a session without a writable module snapshot")
	}
	directory = t.TempDir()
	for _, asset := range []string{"plugin.js", "goroutines.js"} {
		if err := os.Mkdir(filepath.Join(directory, asset), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := Prepare(directory, bundle); err == nil {
		t.Fatal("prepared a session without its runtime decoder")
	}
}

func TestLLDBArguments(t *testing.T) {
	got := LLDBArguments("wasmtime", "/tmp/app.wasm", "/tmp/dir with spaces/llgo_wasi.py", []string{"-o", "b main"})
	want := []string{
		"-O", "settings set plugin.jit-loader.gdb.enable on",
		"-O", `command script import "/tmp/dir with spaces/llgo_wasi.py"`,
		"-o", "b main",
		"--", "wasmtime", "/tmp/app.wasm",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LLDBArguments = %#v, want %#v", got, want)
	}
}

func TestLoadModuleEmbeddedExternalAndValidation(t *testing.T) {
	clang, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang is unavailable")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "fixture.c")
	wasm := filepath.Join(dir, "fixture.wasm")
	if err := os.WriteFile(src, []byte("int add(int a, int b) { return a + b; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(clang, "--target=wasm32-unknown-unknown", "-O0", "-g", "-nostdlib",
		"-Wl,--no-entry", "-Wl,--export=add", "-o", wasm, src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile WASI fixture on %s/%s: %v\n%s", runtime.GOOS, runtime.GOARCH, err, out)
	}
	raw, err := os.ReadFile(wasm)
	if err != nil {
		t.Fatal(err)
	}
	// Reject 64-bit pointer size for W32 WASI debugging.
	raw64, err := wasmdebug.SetDebuggerRecord(raw, debugabi.NewRecord(8, debugabi.ByteOrderLittle))
	if err != nil {
		t.Fatal(err)
	}
	raw64, _, err = wasmdebug.EnsureBuildID(raw64)
	if err != nil {
		t.Fatal(err)
	}
	wasm64 := filepath.Join(dir, "fixture64.wasm")
	if err := os.WriteFile(wasm64, raw64, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadModule(wasm64, nil); err == nil || !strings.Contains(err.Error(), "W32 profile") {
		t.Fatalf("LoadModule(64-bit) = %v, want W32 error", err)
	}

	// Valid embedded W32 artifact.
	raw32, err := wasmdebug.SetDebuggerRecord(raw, debugabi.NewRecord(4, debugabi.ByteOrderLittle))
	if err != nil {
		t.Fatal(err)
	}
	raw32, _, err = wasmdebug.EnsureBuildID(raw32)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wasm, raw32, 0o644); err != nil {
		t.Fatal(err)
	}
	bundle, err := LoadModule(wasm, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Index.Artifact != "embedded" {
		t.Fatalf("artifact mode = %q, want embedded", bundle.Index.Artifact)
	}

	// Valid external W32 artifact + matching sidecar.
	sidecar := filepath.Join(dir, "fixture.debug.wasm")
	if err := os.WriteFile(sidecar, raw32, 0o644); err != nil {
		t.Fatal(err)
	}
	extMain, err := wasmdebug.Externalize(raw32, "fixture.debug.wasm")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wasm, extMain, 0o644); err != nil {
		t.Fatal(err)
	}
	bundle, err = LoadModule(wasm, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bundle.Index.Artifact != "external" || bundle.SymbolsPath != sidecar {
		t.Fatalf("external bundle = %q %q", bundle.Index.Artifact, bundle.SymbolsPath)
	}
}
