package build

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/env"
)

func TestEmscriptenStdoutErrno(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(runtime.GOROOT(), "src", "syscall", "tables_js.go"))
	if err != nil {
		t.Fatal(err)
	}
	js, err := os.ReadFile(filepath.Join(env.LLGoRuntimeDir(), "internal", "clite", "emscripten", "_wrap", "stdout_js.js"))
	if err != nil {
		t.Fatal(err)
	}
	constants := make(map[string]string)
	for _, match := range regexp.MustCompile(`(?m)^\s*(E[A-Z0-9]+)\s+Errno\s*=\s*(\w+)`).FindAllStringSubmatch(string(src), -1) {
		constants[match[1]] = match[2]
	}
	_, errnoByCode, ok := strings.Cut(string(src), "var errnoByCode =")
	if !ok {
		t.Fatal("syscall.errnoByCode not found")
	}
	std := regexp.MustCompile(`"([A-Z0-9]+)"\s*:\s*(E[A-Z0-9]+),`).FindAllStringSubmatch(errnoByCode, -1)
	if len(std) == 0 {
		t.Fatal("syscall.errnoByCode has no recognized entries")
	}
	bridge := make(map[string]string)
	for _, match := range regexp.MustCompile(`'([A-Z0-9]+)':\s*(\d+),`).FindAllStringSubmatch(string(js), -1) {
		bridge[match[1]] = match[2]
	}
	for _, entry := range std {
		code, value := entry[1], constants[entry[2]]
		// Go also declares aliases such as EWOULDBLOCK = EAGAIN.
		if alias, ok := constants[value]; ok {
			value = alias
		}
		if value == "" || bridge[code] != value {
			t.Errorf("stdout errno %s = %q, want Go's %q", code, bridge[code], value)
		}
	}
}

func TestEmscriptenHostProbeRetry(t *testing.T) {
	for _, test := range []struct {
		diag string
		want bool
	}{
		{"wasm-ld: error: undefined symbol: _emval_incref", true},
		{"error: undefined symbol: $llgoBrowserFS", true},
		{"error: undefined symbol: userFunction", false},
		{"wasm_fs.js: unrelated syntax error", false},
		{"wasm-ld: error: undefined symbol: " + emscriptenSchedulerMarker + "\nerror: undefined symbol: _emval_incref", false},
	} {
		if got := missingEmscriptenBrowserHost(test.diag); got != test.want {
			t.Errorf("retry for %q = %t, want %t", test.diag, got, test.want)
		}
	}
}
