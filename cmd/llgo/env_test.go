package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func isolateEnvTest(t *testing.T) string {
	t.Helper()
	envFile := filepath.Join(t.TempDir(), "llgo-env")
	t.Setenv("LLGOENV", envFile)
	for _, k := range []string{
		"GOOS", "GOARCH", "LLGO_CACHE", "LLGO_TARGET", "LLGO_GC", "LLGO_SCHEDULER", "LLGO_CRT",
	} {
		t.Setenv(k, "")
	}
	return envFile
}

func runEnvTest(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errBuf bytes.Buffer
	code := runCLI(append([]string{"env"}, args...), nil, &out, &errBuf)
	return code, out.String(), errBuf.String()
}

func TestEnvJSONOutputAndFiltering(t *testing.T) {
	envFile := isolateEnvTest(t)

	code, out, errOut := runEnvTest(t, "-json")
	if code != 0 || errOut != "" {
		t.Fatalf("llgo env -json exited %d stderr=%q", code, errOut)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("invalid JSON from llgo env -json: %v\n%s", err, out)
	}
	for _, key := range []string{
		"GOOS", "GOARCH", "GOROOT", "LLGOENV", "LLGO_ROOT", "LLGO_CACHE",
		"LLGO_CLANG", "LLGO_TARGET", "LLGO_TRIPLE", "LLGO_GC", "LLGO_SCHEDULER", "LLGO_CRT",
	} {
		if _, ok := got[key]; !ok {
			t.Fatalf("llgo env -json missing key %q in %v", key, got)
		}
	}
	if got["GOOS"] != runtime.GOOS || got["GOARCH"] != runtime.GOARCH {
		t.Fatalf("GOOS/GOARCH = %s/%s, want %s/%s", got["GOOS"], got["GOARCH"], runtime.GOOS, runtime.GOARCH)
	}
	if got["LLGOENV"] != envFile {
		t.Fatalf("LLGOENV = %q, want %q", got["LLGOENV"], envFile)
	}

	// Positional subset with -json.
	code, out, errOut = runEnvTest(t, "-json", "GOOS", "GOARCH")
	if code != 0 || errOut != "" {
		t.Fatalf("llgo env -json GOOS GOARCH exited %d stderr=%q", code, errOut)
	}
	var subset map[string]string
	if err := json.Unmarshal([]byte(out), &subset); err != nil {
		t.Fatalf("invalid subset JSON: %v\n%s", err, out)
	}
	if len(subset) != 2 || subset["GOOS"] != runtime.GOOS || subset["GOARCH"] != runtime.GOARCH {
		t.Fatalf("unexpected subset JSON: %v", subset)
	}

	// Positional raw values without -json.
	code, out, errOut = runEnvTest(t, "GOOS", "GOARCH")
	if code != 0 || errOut != "" {
		t.Fatalf("llgo env GOOS GOARCH exited %d stderr=%q", code, errOut)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 2 || lines[0] != runtime.GOOS || lines[1] != runtime.GOARCH {
		t.Fatalf("raw positional output = %q, want [%q %q]", out, runtime.GOOS, runtime.GOARCH)
	}
}

func TestEnvTargetResolution(t *testing.T) {
	isolateEnvTest(t)

	// Built-in bare-metal preset works without external target JSON files.
	code, out, errOut := runEnvTest(t, "-json", "-target=thumbv7em-none-eabihf")
	if code != 0 || errOut != "" {
		t.Fatalf("llgo env -target=thumbv7em-none-eabihf exited %d stderr=%q", code, errOut)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("unmarshal target json: %v\n%s", err, out)
	}
	if m["LLGO_TARGET"] != "thumbv7em-none-eabihf" {
		t.Fatalf("LLGO_TARGET = %q, want thumbv7em-none-eabihf", m["LLGO_TARGET"])
	}
	if m["GOOS"] != "none" || m["GOARCH"] != "arm" {
		t.Fatalf("GOOS/GOARCH = %s/%s, want none/arm", m["GOOS"], m["GOARCH"])
	}
	if m["LLGO_TRIPLE"] != "thumbv7em-none-eabihf" {
		t.Fatalf("LLGO_TRIPLE = %q, want thumbv7em-none-eabihf", m["LLGO_TRIPLE"])
	}
	if m["LLGO_CPU"] != "cortex-m4" {
		t.Fatalf("LLGO_CPU = %q, want cortex-m4", m["LLGO_CPU"])
	}
	if m["LLGO_GC"] != "none" || m["LLGO_SCHEDULER"] != "none" || m["LLGO_CRT"] != "none" {
		t.Fatalf("GC/SCHEDULER/CRT = %q/%q/%q, want none/none/none", m["LLGO_GC"], m["LLGO_SCHEDULER"], m["LLGO_CRT"])
	}

	// Named target JSON (wasi) resolved from repo targets/.
	code, out, errOut = runEnvTest(t, "-json", "-target=wasi", "LLGO_TARGET", "GOOS", "GOARCH", "LLGO_TRIPLE", "LLGO_GC", "LLGO_SCHEDULER", "LLGO_CRT")
	if code != 0 || errOut != "" {
		t.Fatalf("llgo env -target=wasi exited %d stderr=%q", code, errOut)
	}
	var wasi map[string]string
	if err := json.Unmarshal([]byte(out), &wasi); err != nil {
		t.Fatalf("unmarshal wasi json: %v\n%s", err, out)
	}
	if wasi["LLGO_TARGET"] != "wasi" || wasi["GOOS"] != "wasip1" || wasi["GOARCH"] != "wasm" ||
		wasi["LLGO_TRIPLE"] != "wasm32-unknown-wasip1" || wasi["LLGO_GC"] != "linear" ||
		wasi["LLGO_SCHEDULER"] != "stackless" || wasi["LLGO_CRT"] != "none" {
		t.Fatalf("unexpected wasi env: %v", wasi)
	}

	// Explicit custom JSON file path.
	customJSON := filepath.Join(t.TempDir(), "custom-board.json")
	if err := os.WriteFile(customJSON, []byte(`{
		"goos": "none",
		"goarch": "riscv32",
		"llvm-target": "riscv32-unknown-none-elf",
		"cpu": "generic-rv32",
		"gc": "tiny",
		"scheduler": "none",
		"crt-mode": "none"
	}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = runEnvTest(t, "-target="+customJSON, "GOOS", "GOARCH", "LLGO_TRIPLE", "LLGO_GC", "LLGO_CRT")
	if code != 0 || errOut != "" {
		t.Fatalf("custom target json exited %d stderr=%q", code, errOut)
	}
	gotLines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	wantLines := []string{"none", "riscv32", "riscv32-unknown-none-elf", "tiny", "none"}
	if strings.Join(gotLines, ",") != strings.Join(wantLines, ",") {
		t.Fatalf("custom target values = %v, want %v", gotLines, wantLines)
	}

	// Unknown target fails cleanly with non-zero exit code.
	code, _, errOut = runEnvTest(t, "-target=does-not-exist-target-xyz")
	if code == 0 || !strings.Contains(errOut, "llgo env:") {
		t.Fatalf("expected error for unknown target, code=%d stderr=%q", code, errOut)
	}
}

func TestEnvWriteUnsetAndChanged(t *testing.T) {
	envFile := isolateEnvTest(t)
	customCache := filepath.Join(t.TempDir(), "custom-cache")

	// Write overrides atomically to isolated LLGOENV file.
	code, out, errOut := runEnvTest(t, "-w", "GOOS=linux", "GOARCH=amd64", "LLGO_CACHE="+customCache, "LLGO_GC=bdwgc")
	if code != 0 || out != "" || errOut != "" {
		t.Fatalf("llgo env -w exited %d stdout=%q stderr=%q", code, out, errOut)
	}
	raw, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read written env file: %v", err)
	}
	for _, line := range []string{"GOARCH=amd64", "GOOS=linux", "LLGO_CACHE=" + customCache, "LLGO_GC=bdwgc"} {
		if !strings.Contains(string(raw), line+"\n") {
			t.Fatalf("env file missing %q:\n%s", line, string(raw))
		}
	}

	// Verify effective values reflect persisted overrides.
	code, out, errOut = runEnvTest(t, "-json", "GOOS", "GOARCH", "LLGO_CACHE", "LLGO_GC", "LLGO_TRIPLE")
	if code != 0 || errOut != "" {
		t.Fatalf("llgo env -json exited %d stderr=%q", code, errOut)
	}
	var eff map[string]string
	if err := json.Unmarshal([]byte(out), &eff); err != nil {
		t.Fatalf("unmarshal eff: %v", err)
	}
	if eff["GOOS"] != "linux" || eff["GOARCH"] != "amd64" || eff["LLGO_CACHE"] != customCache ||
		eff["LLGO_GC"] != "bdwgc" || eff["LLGO_TRIPLE"] != "x86_64-unknown-linux-gnu" {
		t.Fatalf("unexpected effective values after -w: %v", eff)
	}

	// Process environment variable takes precedence over persisted file override.
	t.Setenv("LLGO_GC", "precise")
	code, out, errOut = runEnvTest(t, "LLGO_GC")
	if code != 0 || errOut != "" || strings.TrimSpace(out) != "precise" {
		t.Fatalf("process env precedence failed: code=%d out=%q err=%q", code, out, errOut)
	}
	t.Setenv("LLGO_GC", "")

	// -changed prints only variables differing from defaults.
	code, out, errOut = runEnvTest(t, "-changed", "-json", "LLGO_CACHE", "LLGO_GC", "LLGO_SCHEDULER")
	if code != 0 || errOut != "" {
		t.Fatalf("llgo env -changed -json exited %d stderr=%q", code, errOut)
	}
	var changed map[string]string
	if err := json.Unmarshal([]byte(out), &changed); err != nil {
		t.Fatalf("unmarshal changed: %v", err)
	}
	if changed["LLGO_CACHE"] != customCache || changed["LLGO_GC"] != "bdwgc" {
		t.Fatalf("expected LLGO_CACHE and LLGO_GC in -changed, got %v", changed)
	}
	if _, ok := changed["LLGO_SCHEDULER"]; ok {
		t.Fatalf("unchanged LLGO_SCHEDULER should not appear in -changed: %v", changed)
	}

	// -changed in text mode prints KEY="VALUE" lines for changed variables only.
	code, out, errOut = runEnvTest(t, "-changed", "LLGO_GC", "LLGO_SCHEDULER")
	if code != 0 || errOut != "" {
		t.Fatalf("llgo env -changed text exited %d stderr=%q", code, errOut)
	}
	if strings.TrimSpace(out) != `LLGO_GC="bdwgc"` {
		t.Fatalf("llgo env -changed text = %q, want %q", strings.TrimSpace(out), `LLGO_GC="bdwgc"`)
	}

	// Unset persisted overrides with -u.
	code, out, errOut = runEnvTest(t, "-u", "LLGO_GC", "LLGO_CACHE")
	if code != 0 || out != "" || errOut != "" {
		t.Fatalf("llgo env -u exited %d stdout=%q stderr=%q", code, out, errOut)
	}
	code, out, errOut = runEnvTest(t, "-changed", "-json", "LLGO_CACHE", "LLGO_GC")
	if code != 0 || errOut != "" {
		t.Fatalf("llgo env -changed after -u exited %d stderr=%q", code, errOut)
	}
	var afterUnset map[string]string
	if err := json.Unmarshal([]byte(out), &afterUnset); err != nil {
		t.Fatalf("unmarshal after unset: %v", err)
	}
	if len(afterUnset) != 0 {
		t.Fatalf("expected empty -changed map after -u, got %v", afterUnset)
	}

	// Unsetting a key that is not set is a clean no-op.
	code, _, errOut = runEnvTest(t, "-u", "LLGO_GC")
	if code != 0 || errOut != "" {
		t.Fatalf("idempotent -u exited %d stderr=%q", code, errOut)
	}

	// Persisting LLGO_ROOT resolves named target JSONs from that root.
	customRoot := filepath.Join(t.TempDir(), "custom-root")
	targetsDir := filepath.Join(customRoot, "targets")
	if err := os.MkdirAll(targetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetsDir, "wasi.json"), []byte(`{"goos":"wasip1","goarch":"wasm","llvm-target":"wasm32-unknown-wasip1"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetsDir, "sample-board.json"), []byte(`{"goos":"none","goarch":"arm","llvm-target":"thumbv6m-none-eabi","cpu":"cortex-m0","gc":"none","scheduler":"none","crt-mode":"none"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LLGO_ROOT", "")
	if code, _, errOut = runEnvTest(t, "-w", "LLGO_ROOT="+customRoot); code != 0 || errOut != "" {
		t.Fatalf("llgo env -w LLGO_ROOT exited %d stderr=%q", code, errOut)
	}
	code, out, errOut = runEnvTest(t, "-json", "-target=sample-board", "LLGO_ROOT", "LLGO_TARGET", "LLGO_TRIPLE", "LLGO_CPU")
	if code != 0 || errOut != "" {
		t.Fatalf("llgo env -target=sample-board exited %d stderr=%q", code, errOut)
	}
	var customRes map[string]string
	if err := json.Unmarshal([]byte(out), &customRes); err != nil {
		t.Fatalf("unmarshal sample-board: %v\n%s", err, out)
	}
	if customRes["LLGO_ROOT"] != customRoot || customRes["LLGO_TARGET"] != "sample-board" ||
		customRes["LLGO_TRIPLE"] != "thumbv6m-none-eabi" || customRes["LLGO_CPU"] != "cortex-m0" {
		t.Fatalf("unexpected sample-board resolution: %v", customRes)
	}
}

func TestEnvValidationErrors(t *testing.T) {
	isolateEnvTest(t)

	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantErr  string
	}{
		{"w_and_u", []string{"-w", "-u", "GOOS=linux"}, 2, "cannot use -w with -u"},
		{"w_and_json", []string{"-w", "-json", "GOOS=linux"}, 2, "cannot use -w with -json"},
		{"u_and_changed", []string{"-u", "-changed", "GOOS"}, 2, "cannot use -u with -json"},
		{"w_and_target", []string{"-w", "-target=wasi", "GOOS=linux"}, 2, "cannot use -w with -json"},
		{"w_no_args", []string{"-w"}, 2, "requires at least one NAME=VALUE"},
		{"u_no_args", []string{"-u"}, 2, "requires at least one variable name"},
		{"w_missing_eq", []string{"-w", "GOOS"}, 2, "must be NAME=VALUE"},
		{"w_empty_key", []string{"-w", "=linux"}, 2, "must be NAME=VALUE"},
		{"w_dup_key", []string{"-w", "GOOS=linux", "GOOS=darwin"}, 2, "multiple values for key GOOS"},
		{"w_unknown_key", []string{"-w", "NO_SUCH_VAR=1"}, 1, "unknown llgo environment variable"},
		{"w_readonly_llgoenv", []string{"-w", "LLGOENV=/tmp/other"}, 1, "LLGOENV cannot be modified"},
		{"w_readonly_triple", []string{"-w", "LLGO_TRIPLE=x86_64-unknown-linux-gnu"}, 1, "LLGO_TRIPLE cannot be modified"},
		{"w_newline_val", []string{"-w", "GOOS=linux\nGOARCH=amd64"}, 1, "invalid control character"},
		{"u_invalid_eq", []string{"-u", "GOOS=linux"}, 2, "invalid variable name"},
		{"u_unknown_key", []string{"-u", "NO_SUCH_VAR"}, 1, "unknown llgo environment variable"},
		{"u_readonly_key", []string{"-u", "LLGOENV"}, 1, "LLGOENV cannot be modified"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errOut := runEnvTest(t, tc.args...)
			if code != tc.wantCode {
				t.Fatalf("args=%v exited %d, want %d (stderr=%q)", tc.args, code, tc.wantCode, errOut)
			}
			if !strings.Contains(errOut, tc.wantErr) {
				t.Fatalf("args=%v stderr=%q, want substring %q", tc.args, errOut, tc.wantErr)
			}
		})
	}

	// LLGOENV=off disables -w and -u cleanly while allowing reads.
	t.Run("llgoenv_off", func(t *testing.T) {
		t.Setenv("LLGOENV", "off")
		if code, _, errOut := runEnvTest(t, "-w", "GOOS=linux"); code != 1 || !strings.Contains(errOut, "LLGOENV=off") {
			t.Fatalf("-w with LLGOENV=off: code=%d err=%q", code, errOut)
		}
		if code, _, errOut := runEnvTest(t, "-u", "GOOS"); code != 1 || !strings.Contains(errOut, "LLGOENV=off") {
			t.Fatalf("-u with LLGOENV=off: code=%d err=%q", code, errOut)
		}
		if code, out, errOut := runEnvTest(t, "LLGOENV"); code != 0 || errOut != "" || strings.TrimSpace(out) != "off" {
			t.Fatalf("read LLGOENV=off: code=%d out=%q err=%q", code, out, errOut)
		}
	})
}

func TestEnvHelpDocumentsFlags(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"help", "env"}, nil, &out, &errBuf); code != 0 || errBuf.Len() != 0 {
		t.Fatalf("llgo help env exited %d stderr=%q", code, errBuf.String())
	}
	for _, want := range []string{"-json", "-target", "-changed", "-w", "-u"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("llgo help env missing %q:\n%s", want, out.String())
		}
	}
}
