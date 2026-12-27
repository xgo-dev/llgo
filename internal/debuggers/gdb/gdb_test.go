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

package gdb

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func TestGDBSourceCommandEscapesPath(t *testing.T) {
	backslashPath := `source a\\b\"c.py`
	if runtime.GOOS == "windows" {
		backslashPath = `source a/b\"c.py`
	}
	for _, test := range []struct{ path, want string }{
		{`a\b"c.py`, backslashPath},
		{`a b/quoted"c.py`, `source a\ b/quoted\"c.py`},
	} {
		if got := gdbSourceCommand(test.path); got != test.want {
			t.Errorf("gdbSourceCommand(%q) = %q, want %q", test.path, got, test.want)
		}
	}
}

func TestCommandArgsAndExtractPlugin(t *testing.T) {
	dir := t.TempDir()
	pluginPath, schemaPath, err := ExtractPlugin(dir)
	if err != nil {
		t.Fatalf("ExtractPlugin: %v", err)
	}
	if _, err := os.Stat(pluginPath); err != nil {
		t.Fatalf("missing extracted plugin: %v", err)
	}
	schemaBytes, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("missing extracted schema: %v", err)
	}
	if !strings.Contains(string(schemaBytes), `"runtime_layout_version": 3`) {
		t.Fatalf("extracted schema missing v3 layout: %s", schemaBytes)
	}

	got := CommandArgs(pluginPath, []string{"-q", "./program"})
	if len(got) != 4 || got[0] != "-ex" || !strings.HasPrefix(got[1], "source ") || got[2] != "-q" || got[3] != "./program" {
		t.Fatalf("CommandArgs = %q", got)
	}

	first := PluginSource()
	first[0] = 'X'
	if bytes.Equal(first, PluginSource()) {
		t.Fatal("PluginSource returned shared mutable storage")
	}
}

func TestCandidatesForTarget(t *testing.T) {
	spec := &target.Spec{GDB: []string{"arm-none-eabi-gdb", "gdb-multiarch"}}
	tc := &toolchain.NativeToolchain{EspClang: filepath.Join("/opt", "esp", "bin", "xtensa-esp-elf-clang")}
	got := CandidatesForTarget(spec, tc)
	wantEsp := filepath.Join("/opt", "esp", "bin", "xtensa-esp-elf-gdb")
	if !slices.Equal(got, []string{"arm-none-eabi-gdb", "gdb-multiarch", wantEsp}) {
		t.Fatalf("CandidatesForTarget = %q", got)
	}
}

func TestFindGDBPrecedenceAndVersion(t *testing.T) {
	newGDB := writeFakeGDB(t, "GNU gdb (GDB) 15.1", true, "")
	oldGDB := writeFakeGDB(t, "GNU gdb (GDB) 11.2", true, "")
	noPyGDB := writeFakeGDB(t, "GNU gdb (GDB) 15.1", false, "")

	got, err := findGDBFrom(newGDB, oldGDB, []string{oldGDB}, nil)
	if err != nil || got != newGDB {
		t.Fatalf("configured GDB = %q, %v; want %q", got, err, newGDB)
	}
	if _, err := findGDBFrom(oldGDB, "", nil, nil); err == nil || !strings.Contains(err.Error(), "version 12 or newer") {
		t.Fatalf("old configured GDB error = %v", err)
	}
	if _, err := findGDBFrom(noPyGDB, "", nil, nil); err == nil || !strings.Contains(err.Error(), "Python support") {
		t.Fatalf("no-python GDB error = %v", err)
	}
	got, err = findGDBFrom("", "", []string{oldGDB, noPyGDB, newGDB}, nil)
	if err != nil || got != newGDB {
		t.Fatalf("candidate GDB = %q, %v; want %q", got, err, newGDB)
	}
}

func TestRunEmbedsPluginAndSchema(t *testing.T) {
	fake := writeFakeGDB(t, "GNU gdb (Ubuntu 15.0.50) 15.0.50", true, `
for arg in "$@"; do
  case "$arg" in
    source\ *) plugin=${arg#source } ;;
  esac
done
test -f "$plugin"
schema=$(dirname "$plugin")/llgo_debugger_schema_v1.json
grep -q '"contract": "llgo.debugger"' "$schema"
grep -q '"runtime_layout_version": 3' "$schema"
grep -q 'class LLGoStatus' "$plugin"
printf 'LLGO_FAKE_GDB_OK\n'
`)
	var stdout, stderr bytes.Buffer
	if err := Run(fake, nil, []string{"-q", "debug.out"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("Run() error: %v; stderr=%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "LLGO_FAKE_GDB_OK") {
		t.Fatalf("Run() output = %q", stdout.String())
	}
}

func TestLiveGDBAvailabilityGracefulSkip(t *testing.T) {
	path, err := Find("", nil)
	if err != nil {
		t.Skipf("live GDB with Python not installed: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if err := Run(path, nil, []string{"-q", "-nx", "-ex", "llgo status", "-ex", "quit"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("live GDB plugin load failed: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "Not an LLGo target") {
		t.Fatalf("unexpected live GDB llgo status output: %q", stdout.String())
	}
}

func writeFakeGDB(t *testing.T, version string, hasPython bool, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake shell debugger is Unix-only")
	}
	path := filepath.Join(t.TempDir(), "gdb")
	pyResp := "exit 1"
	if hasPython {
		pyResp = "printf '%s\\n' '" + pythonProbeSentinel + "'\n  exit 0"
	}
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  printf '%s\n' '` + version + `'
  exit 0
fi
if [ "$1" = "-q" ] && [ "$2" = "-nx" ]; then
  ` + pyResp + `
fi
` + body
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}
