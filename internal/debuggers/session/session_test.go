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

package session

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestBackendRoutingAndTargetClassification(t *testing.T) {
	hostSpec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	cortexSpec, err := target.Resolve("", "", "cortex-m-qemu")
	if err != nil {
		t.Fatal(err)
	}
	wasiSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		spec     *target.Spec
		wantKind TargetKind
		wantBack Backend
		wantErr  bool
	}{
		{name: "nil native", spec: nil, wantKind: TargetNative, wantBack: BackendLLDB},
		{name: "host native", spec: hostSpec, wantKind: TargetNative, wantBack: BackendLLDB},
		{name: "embedded qemu", spec: cortexSpec, wantKind: TargetEmbedded, wantBack: BackendGDB},
		{name: "wasi rejected", spec: wasiSpec, wantKind: TargetWasm, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kind := ClassifyTarget(tc.spec)
			if kind != tc.wantKind {
				t.Fatalf("ClassifyTarget() = %v, want %v", kind, tc.wantKind)
			}
			got, err := SelectBackend(BackendAuto, kind)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("SelectBackend(auto, %v) unexpectedly succeeded with %q", kind, got)
				}
				return
			}
			if err != nil || got != tc.wantBack {
				t.Fatalf("SelectBackend(auto, %v) = (%q, %v), want (%q, nil)", kind, got, err, tc.wantBack)
			}
		})
	}

	if err := (Options{Backend: "unknown"}).Validate(); err == nil {
		t.Fatal("unknown backend was accepted")
	}
	if schema, err := SchemaInfo(); err != nil || schema.RuntimeLayoutVersion != 3 {
		t.Fatalf("SchemaInfo() = (%+v, %v)", schema, err)
	}
}

func TestValidateTargetCrossHostRequiresRemote(t *testing.T) {
	otherOS := "linux"
	if runtime.GOOS == "linux" {
		otherOS = "darwin"
	}
	crossSpec, err := target.Resolve(otherOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateTarget(crossSpec, BackendLLDB, Options{}); err == nil || !strings.Contains(err.Error(), "-remote") {
		t.Fatalf("cross-host launch without remote error = %v", err)
	}
	if err := ValidateTarget(crossSpec, BackendLLDB, Options{Remote: ":3333"}); err != nil {
		t.Fatalf("cross-host launch with remote failed: %v", err)
	}
}

func TestSessionPlanningAndDebuggerArguments(t *testing.T) {
	remote, err := MakeServerPlan(nil, "program", Options{Remote: ":1234"})
	if err != nil || remote.Address != "127.0.0.1:1234" || len(remote.Command) != 0 {
		t.Fatalf("remote plan = (%+v, %v)", remote, err)
	}

	openocd, err := MakeServerPlan(&target.Spec{
		Name:             "board",
		GOOS:             "none",
		OpenOCDInterface: "cmsis-dap",
		OpenOCDTransport: "swd",
		OpenOCDTarget:    "stm32f4x",
		OpenOCDCommands:  []string{"set CPUTAPID 0x2ba01477"},
	}, "program.elf", Options{})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(openocd.Command, " ")
	for _, want := range []string{
		"openocd", "gdb_port pipe", "interface/cmsis-dap.cfg",
		"transport select swd", "set CPUTAPID 0x2ba01477", "target/stm32f4x.cfg",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("OpenOCD command %q missing %q", joined, want)
		}
	}
	if !openocd.Load || !openocd.Stdio || !openocd.OpenOCD {
		t.Fatalf("unexpected OpenOCD plan flags: %+v", openocd)
	}
	openocd.Address = "127.0.0.1:1234"

	gdbArgs, err := DebuggerArguments(BackendGDB, "program.elf", []string{"-q"}, openocd)
	if err != nil {
		t.Fatal(err)
	}
	joinedGDB := " " + strings.Join(gdbArgs, " ") + " "
	for _, want := range []string{"target extended-remote 127.0.0.1:1234", "monitor reset halt", " load ", " -q "} {
		if !strings.Contains(joinedGDB, want) {
			t.Fatalf("GDB arguments %q missing %q", joinedGDB, want)
		}
	}

	loadArgs, err := DebuggerArguments(BackendLLDB, "dir with space/program.elf", []string{"-o", "quit"}, openocd)
	wantLoadArgs := []string{
		"dir with space/program.elf",
		"-o", "gdb-remote 127.0.0.1:1234",
		"-o", "process plugin packet monitor reset halt",
		"-o", `target modules load --file "dir with space/program.elf" --slide 0 --load`,
		"-o", "process plugin packet monitor reset halt",
		"-o", "quit",
	}
	if err != nil || !reflect.DeepEqual(loadArgs, wantLoadArgs) {
		t.Fatalf("LLDB load arguments = %q, %v; want %q", loadArgs, err, wantLoadArgs)
	}

	command, err := ParseServerCommand("server -kernel {} -port {debug-port}", filepath.Join("dir with space", "program.elf"), 4321)
	if err != nil || len(command) != 5 || command[2] != filepath.Join("dir with space", "program.elf") || command[4] != "4321" {
		t.Fatalf("ParseServerCommand() = (%v, %v)", command, err)
	}
	if _, err := parseShellCommand(`server "unterminated`); err == nil {
		t.Fatal("unterminated quote was accepted")
	}

	cmdPart, dbgPart := SplitDebuggerArgs([]string{"-target=board", ".", "--", "-q", "-ex", "run"})
	if strings.Join(cmdPart, " ") != "-target=board ." || strings.Join(dbgPart, " ") != "-q -ex run" {
		t.Fatalf("SplitDebuggerArgs() = (%v, %v)", cmdPart, dbgPart)
	}
}

func TestExplicitRemoteImageLoadingAndArtifactExtension(t *testing.T) {
	if _, err := MakeServerPlan(nil, "app.elf", Options{Load: true}); err == nil {
		t.Fatal("-load without a remote server was accepted")
	}
	board := &target.Spec{Name: "board", GOOS: "none"}
	for _, tc := range []struct {
		name string
		spec *target.Spec
		opts Options
	}{
		{name: "existing remote", opts: Options{Remote: ":3333"}},
		{name: "target remote", spec: board, opts: Options{Remote: ":3333"}},
		{name: "custom server", spec: board, opts: Options{Server: "server --image {} --port {debug-port}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, load := range []bool{false, true} {
				opts := tc.opts
				opts.Load = load
				plan, err := MakeServerPlan(tc.spec, "app.elf", opts)
				if err != nil || plan.Load != load {
					t.Fatalf("MakeServerPlan() = (%+v, %v), want Load=%t", plan, err, load)
				}
			}
		})
	}

	if got := ArtifactExtension(&target.Spec{GOOS: "windows"}); got != ".exe" {
		t.Errorf("ArtifactExtension(windows) = %q, want .exe", got)
	}
	if got := ArtifactExtension(&target.Spec{GOOS: "wasip1", GOARCH: "wasm"}); got != ".wasm" {
		t.Errorf("ArtifactExtension(wasi) = %q, want .wasm", got)
	}
	if got := ArtifactExtension(&target.Spec{GOOS: "none", Triple: "thumbv7m-none-eabi"}); got != ".elf" {
		t.Errorf("ArtifactExtension(embedded) = %q, want .elf", got)
	}
}

func TestRunGDBSessionStartsConfiguredServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a POSIX shell")
	}
	t.Setenv("LLGO_DEBUG_SERVER_HELPER", "1")
	capture := filepath.Join(t.TempDir(), "gdb-arguments")
	t.Setenv("LLGO_DEBUG_GDB_CAPTURE", capture)
	gdbPath := writeFakeGDB(t)
	template := fmt.Sprintf("%s -test.run=^TestDebugServerHelper$ -- {debug-port}", strconv.Quote(os.Args[0]))

	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Artifact: filepath.Join(t.TempDir(), "program.elf"),
		Target: &target.Spec{
			Name:        "test-target",
			GOOS:        "none",
			DebugServer: template,
			GDB:         []string{gdbPath},
		},
		Options: Options{Backend: BackendGDB},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run() error: %v; stderr=%s", err, stderr.String())
	}
	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	args := string(data)
	if !strings.Contains(args, "target remote 127.0.0.1:") || !strings.Contains(args, "program.elf") {
		t.Fatalf("GDB arguments missing artifact and remote target: %q", args)
	}
}

func TestRunNativeLLDBSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a POSIX shell")
	}
	capture := filepath.Join(t.TempDir(), "lldb-arguments")
	t.Setenv("LLGO_DEBUG_LLDB_CAPTURE", capture)
	fakeLLDB := writeFakeLLDB(t)
	artifact := filepath.Join(t.TempDir(), "program")
	if err := os.WriteFile(artifact, []byte("placeholder"), 0700); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	err := Run(Config{
		Artifact:     artifact,
		DebuggerArgs: []string{"-o", "quit"},
		Options:      Options{Backend: BackendAuto, LLDBPath: fakeLLDB},
	}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run() error: %v; stderr=%s", err, stderr.String())
	}
	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "command script import") || !strings.Contains(got, artifact) {
		t.Fatalf("LLDB arguments missing plugin import or artifact: %q", got)
	}
}

func TestDebugServerHelper(t *testing.T) {
	if os.Getenv("LLGO_DEBUG_SERVER_HELPER") != "1" {
		return
	}
	separator := -1
	for i, arg := range os.Args {
		if arg == "--" {
			separator = i
			break
		}
	}
	if separator < 0 || separator+1 >= len(os.Args) {
		t.Fatal("missing helper port")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:"+os.Args[separator+1])
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		_ = connection.Close()
	}
}

func writeFakeGDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gdb")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo 'GNU gdb (GDB) 15.1'
  exit 0
fi
if [ "$1" = "-q" ] && [ "$2" = "-nx" ]; then
  echo 'LLGO_GDB_PY_OK'
  exit 0
fi
printf '%s\n' "$@" > "$LLGO_DEBUG_GDB_CAPTURE"
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeFakeLLDB(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "lldb")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo 'lldb version 19.1.0'
  exit 0
fi
printf '%s\n' "$@" > "$LLGO_DEBUG_LLDB_CAPTURE"
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}
