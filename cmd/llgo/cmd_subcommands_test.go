package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/debuggers/session"
	"github.com/xgo-dev/llgo/internal/flash"
	"github.com/xgo-dev/llgo/internal/monitor"
	"github.com/xgo-dev/llgo/target"
)

func TestCLIHelpListsNewSubcommands(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"help"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("llgo help failed (%d): %s", code, errBuf.String())
	}
	for _, cmd := range []string{"flash", "monitor", "wasmpack", "debug", "gdb", "lldb"} {
		if !strings.Contains(out.String(), cmd) {
			t.Errorf("llgo help missing subcommand %q:\n%s", cmd, out.String())
		}
		var subOut, subErr bytes.Buffer
		if code := runCLI([]string{"help", cmd}, nil, &subOut, &subErr); code != 0 {
			t.Errorf("llgo help %s failed (%d): %s", cmd, code, subErr.String())
		}
		if !strings.Contains(subOut.String(), "usage: llgo "+cmd) {
			t.Errorf("llgo help %s missing usage header:\n%s", cmd, subOut.String())
		}
	}
}

func TestFlashAndMonitorSubcommandsAndPCLNSymbolize(t *testing.T) {
	dir := t.TempDir()
	boardJSON := filepath.Join(dir, "board.json")
	boardSpec := `{
		"llvm-target": "thumbv7em-none-eabihf",
		"goos": "none",
		"goarch": "arm",
		"flash-method": "command",
		"flash-command": "echo flash {bin} {port} {baudrate}",
		"serial-port": ["2e8a:000a"]
	}`
	if err := os.WriteFile(boardJSON, []byte(boardSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	elfPath := filepath.Join(dir, "fw.elf")
	writeMinimalTestELF32(t, elfPath, 0x08000000, []byte{1, 2, 3, 4})

	origFlash := runFlashFunc
	origMonitor := runMonitorFunc
	t.Cleanup(func() {
		runFlashFunc = origFlash
		runMonitorFunc = origMonitor
	})

	var gotFlash flash.Options
	var gotMonitor monitor.Options
	runFlashFunc = func(_ context.Context, opts flash.Options) error {
		gotFlash = opts
		return nil
	}
	runMonitorFunc = func(_ context.Context, opts monitor.Options) error {
		gotMonitor = opts
		return nil
	}

	var out, errBuf bytes.Buffer
	code := runCLI([]string{
		"flash", "-target=" + boardJSON, "-elf=" + elfPath,
		"-port=/dev/ttyACM0", "-baudrate=921600", "-method=command", "-monitor",
	}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo flash failed (%d): %s", code, errBuf.String())
	}
	if gotFlash.ELF != elfPath || gotFlash.Port != "/dev/ttyACM0" || gotFlash.BaudRate != 921600 || gotFlash.Method != "command" {
		t.Fatalf("unexpected flash opts: %+v", gotFlash)
	}
	if gotMonitor.Executable != elfPath || gotMonitor.Port != "/dev/ttyACM0" || gotMonitor.BaudRate != 921600 {
		t.Fatalf("chained monitor opts mismatch: %+v", gotMonitor)
	}

	// Standalone `llgo monitor` with target lookup and explicit .pclntab sidecar.
	gotMonitor = monitor.Options{}
	pclnPath := filepath.Join(dir, "fw.elf.pclntab")
	code = runCLI([]string{
		"monitor", "-target=" + boardJSON, "-port=/dev/ttyUSB1",
		"-baudrate=57600", "-pclntab=" + pclnPath, "-reconnect", "-quiet", elfPath,
	}, strings.NewReader(""), &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo monitor failed (%d): %s", code, errBuf.String())
	}
	if gotMonitor.Spec == nil || !slices.Contains(gotMonitor.Spec.SerialPort, "2e8a:000a") {
		t.Fatalf("monitor Spec.SerialPort not populated from target: %+v", gotMonitor.Spec)
	}
	if gotMonitor.Executable != elfPath || gotMonitor.PCLNTab != pclnPath || !gotMonitor.Reconnect || !gotMonitor.Quiet {
		t.Fatalf("unexpected monitor opts: %+v", gotMonitor)
	}

	// Verify crash symbolization stream through internal/monitor.
	sym := monitor.SymbolizerFunc(func(addr uint64) (monitor.Location, bool) {
		if addr == 0x8001234 {
			return monitor.Location{FuncName: "main.boom", File: "main.go", Line: 42}, true
		}
		return monitor.Location{}, false
	})
	var symOut bytes.Buffer
	if err := monitor.SymbolizeStream(strings.NewReader("panic: fault at 0x08001234\r\n"), &symOut, sym); err != nil {
		t.Fatalf("monitor.SymbolizeStream: %v", err)
	}
	if !strings.Contains(symOut.String(), "main.boom (main.go:42)") {
		t.Fatalf("expected symbolized panic line, got %q", symOut.String())
	}
}

func TestDebugGDBLLDBSubcommandsAndRouting(t *testing.T) {
	darwinSpec, _ := target.Resolve("darwin", "arm64", "")
	embSpec := &target.Spec{Name: "cortex-m4", GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf"}
	embSpec.Finalize()
	wasiSpec := &target.Spec{Name: "wasi", GOOS: "wasip1", GOARCH: "wasm", Triple: "wasm32-unknown-wasip1"}
	wasiSpec.Finalize()
	jsSpec := &target.Spec{Name: "js/wasm", GOOS: "js", GOARCH: "wasm", Triple: "wasm32-unknown-emscripten"}
	jsSpec.Finalize()

	routeCases := []struct {
		name        string
		backend     string
		spec        *target.Spec
		wantRoute   debugRoute
		wantBackend session.Backend
		wantErr     bool
	}{
		{"native_lldb", "lldb", darwinSpec, debugRouteNative, session.BackendLLDB, false},
		{"native_gdb", "gdb", darwinSpec, debugRouteNative, session.BackendGDB, false},
		{"embedded_auto", "auto", embSpec, debugRouteNative, session.BackendGDB, false},
		{"wasi_auto", "auto", wasiSpec, debugRouteWasi, session.BackendLLDB, false},
		{"wasi_explicit", "wasmtime", wasiSpec, debugRouteWasi, session.BackendLLDB, false},
		{"browser_auto", "auto", jsSpec, debugRouteBrowser, "", false},
		{"browser_explicit", "browser", jsSpec, debugRouteBrowser, "", false},
		{"browser_on_native", "browser", darwinSpec, 0, "", true},
		{"wasmtime_on_native", "wasmtime", darwinSpec, 0, "", true},
		{"gdb_on_wasm", "gdb", wasiSpec, 0, "", true},
		{"bogus_backend", "windbg", darwinSpec, 0, "", true},
	}
	for _, tc := range routeCases {
		r, be, err := resolveDebugRoute(tc.backend, tc.spec)
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err=%v wantErr=%v", tc.name, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && (r != tc.wantRoute || be != tc.wantBackend) {
			t.Errorf("%s: got (%v, %v), want (%v, %v)", tc.name, r, be, tc.wantRoute, tc.wantBackend)
		}
	}

	origGDB, origLLDB := runGDBFunc, runLLDBFunc
	t.Cleanup(func() {
		runGDBFunc = origGDB
		runLLDBFunc = origLLDB
	})
	var gdbPath string
	var gdbArgs []string
	runGDBFunc = func(configured string, _ *target.Spec, args []string, _ io.Reader, _, _ io.Writer) error {
		gdbPath, gdbArgs = configured, slices.Clone(args)
		return nil
	}
	var lldbPath string
	var lldbArgs []string
	runLLDBFunc = func(configured string, _ *target.Spec, args []string, _ io.Reader, _, _ io.Writer) error {
		lldbPath, lldbArgs = configured, slices.Clone(args)
		return nil
	}

	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"gdb", "-gdb=/custom/gdb", "--", "./app", "-ex", "bt"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("llgo gdb failed (%d): %s", code, errBuf.String())
	}
	if gdbPath != "/custom/gdb" || !slices.Equal(gdbArgs, []string{"./app", "-ex", "bt"}) {
		t.Fatalf("unexpected gdb invocation: path=%q args=%v", gdbPath, gdbArgs)
	}
	if code := runCLI([]string{"lldb", "-lldb=/custom/lldb", "--", "./app", "-o", "bt"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("llgo lldb failed (%d): %s", code, errBuf.String())
	}
	if lldbPath != "/custom/lldb" || !slices.Equal(lldbArgs, []string{"./app", "-o", "bt"}) {
		t.Fatalf("unexpected lldb invocation: path=%q args=%v", lldbPath, lldbArgs)
	}
	if code := runCLI([]string{"gdb"}, nil, &out, &errBuf); code == 0 {
		t.Fatal("llgo gdb without executable unexpectedly succeeded")
	}
	if code := runCLI([]string{"lldb"}, nil, &out, &errBuf); code == 0 {
		t.Fatal("llgo lldb without executable unexpectedly succeeded")
	}
}
