package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/target"
)

func TestRunCrossValidateTarget(t *testing.T) {
	mustResolve := func(goos, goarch string) *target.Spec {
		t.Helper()
		spec, err := target.Resolve(goos, goarch, "")
		if err != nil {
			t.Fatalf("target.Resolve(%s, %s): %v", goos, goarch, err)
		}
		return spec
	}

	wasiWithEmu := mustResolve("wasip1", "wasm")
	wasiWithEmu.Name = "wasi"
	wasiWithEmu.Emulator = `wasmer run "{}"`

	jsWithEmu := mustResolve("js", "wasm")
	jsWithEmu.Name = "emscripten"
	jsWithEmu.Emulator = `node runner.mjs "{}"`

	bareEmu := &target.Spec{Name: "cortex-m-qemu", GOOS: "none", GOARCH: "arm", Triple: "thumbv7m-none-eabi", Emulator: "qemu-system-arm -kernel {}"}
	bareEmu.Finalize()

	bareFlash := &target.Spec{Name: "pico", GOOS: "none", GOARCH: "arm", Triple: "thumbv6m-none-eabi", FlashMethod: "msd"}
	bareFlash.Finalize()

	bareNone := &target.Spec{Name: "custom-mcu", GOOS: "none", GOARCH: "arm", Triple: "thumbv7m-none-eabi"}
	bareNone.Finalize()

	cases := []struct {
		name     string
		spec     *target.Spec
		fl       runCLIFlags
		hostOS   string
		hostArch string
		wantErr  string
	}{
		{
			name:     "native_host_allowed",
			spec:     mustResolve("darwin", "arm64"),
			hostOS:   "darwin",
			hostArch: "arm64",
		},
		{
			name:     "cross_os_rejected",
			spec:     mustResolve("linux", "amd64"),
			hostOS:   "darwin",
			hostArch: "arm64",
			wantErr:  `cannot execute cross-compiled target linux/amd64 on darwin/arm64 host`,
		},
		{
			name:     "same_os_darwin_amd64_on_arm64_allowed_for_rosetta",
			spec:     mustResolve("darwin", "amd64"),
			hostOS:   "darwin",
			hostArch: "arm64",
		},
		{
			name:     "same_os_linux_386_on_amd64_allowed",
			spec:     mustResolve("linux", "386"),
			hostOS:   "linux",
			hostArch: "amd64",
		},
		{
			name:     "same_os_linux_arm64_on_amd64_allowed_for_binfmt",
			spec:     mustResolve("linux", "arm64"),
			hostOS:   "linux",
			hostArch: "amd64",
		},
		{
			name:     "same_os_windows_amd64_on_arm64_allowed",
			spec:     mustResolve("windows", "amd64"),
			hostOS:   "windows",
			hostArch: "arm64",
		},
		{
			name:     "cross_os_with_exec_allowed",
			spec:     mustResolve("linux", "amd64"),
			fl:       runCLIFlags{execProg: "qemu-x86_64"},
			hostOS:   "darwin",
			hostArch: "arm64",
		},
		{
			name:     "js_wasm_browser_default_allowed",
			spec:     mustResolve("js", "wasm"),
			hostOS:   "darwin",
			hostArch: "arm64",
		},
		{
			name:     "js_wasm_explicit_browser_allowed",
			spec:     mustResolve("js", "wasm"),
			fl:       runCLIFlags{browser: true},
			hostOS:   "darwin",
			hostArch: "arm64",
		},
		{
			name:     "js_wasm_emscripten_emulator_allowed",
			spec:     jsWithEmu,
			hostOS:   "darwin",
			hostArch: "arm64",
		},
		{
			name:     "wasi_target_emulator_allowed",
			spec:     wasiWithEmu,
			hostOS:   "darwin",
			hostArch: "arm64",
		},
		{
			name:     "wasip1_bare_env_without_runner_rejected",
			spec:     mustResolve("wasip1", "wasm"),
			hostOS:   "darwin",
			hostArch: "arm64",
			wantErr:  `-target=wasi`,
		},
		{
			name:     "wasip1_with_exec_allowed",
			spec:     mustResolve("wasip1", "wasm"),
			fl:       runCLIFlags{execProg: "wasmtime"},
			hostOS:   "darwin",
			hostArch: "arm64",
		},
		{
			name:     "bare_metal_emulator_allowed",
			spec:     bareEmu,
			hostOS:   "darwin",
			hostArch: "arm64",
		},
		{
			name:     "bare_metal_flash_allowed",
			spec:     bareFlash,
			hostOS:   "darwin",
			hostArch: "arm64",
		},
		{
			name:     "bare_metal_without_runner_rejected",
			spec:     bareNone,
			hostOS:   "darwin",
			hostArch: "arm64",
			wantErr:  `without an emulator or flash method`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRunTarget(tc.spec, &tc.fl, tc.hostOS, tc.hostArch)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateRunTarget unexpectedly failed: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateRunTarget succeeded, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestRunCrossExecErrorAnnotation(t *testing.T) {
	amd64Spec, err := target.Resolve("darwin", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	arm64Spec, err := target.Resolve("darwin", "arm64", "")
	if err != nil {
		t.Fatal(err)
	}
	execErr := errors.New("fork/exec /tmp/app: bad CPU type in executable")

	gotForeign := formatRunExecError(amd64Spec, "", "/tmp/app", execErr, "darwin", "arm64")
	for _, want := range []string{
		"cannot execute darwin/amd64 binary on darwin/arm64 host",
		"bad CPU type in executable",
		`use "llgo build" or pass -exec <runner>`,
	} {
		if !strings.Contains(gotForeign, want) {
			t.Fatalf("foreign-arch exec error %q missing %q", gotForeign, want)
		}
	}

	gotNative := formatRunExecError(arm64Spec, "", "/tmp/app", execErr, "darwin", "arm64")
	if gotNative != "llgo run: exec /tmp/app: "+execErr.Error() {
		t.Fatalf("native exec error = %q", gotNative)
	}

	gotWithExec := formatRunExecError(amd64Spec, "rosetta", "/tmp/app", execErr, "darwin", "arm64")
	if gotWithExec != "llgo run: exec /tmp/app: "+execErr.Error() {
		t.Fatalf("-exec error = %q", gotWithExec)
	}
}

func TestCLIRunCrossTargetFailsFastBeforeLink(t *testing.T) {
	t.Setenv("LLGOENV", "off")
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/crossrun\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	crossGOOS, crossGOARCH := "linux", "amd64"
	if runtime.GOOS == "linux" {
		crossGOOS, crossGOARCH = "darwin", "arm64"
	}
	t.Setenv("GOOS", crossGOOS)
	t.Setenv("GOARCH", crossGOARCH)

	var out, errBuf bytes.Buffer
	code := runCLI([]string{"-C", modDir, "run", "."}, nil, &out, &errBuf)
	if code != 1 {
		t.Fatalf("cross llgo run exited %d, want 1 (stderr=%q)", code, errBuf.String())
	}
	want := "cannot execute cross-compiled target " + crossGOOS + "/" + crossGOARCH
	if !strings.Contains(errBuf.String(), want) || !strings.Contains(errBuf.String(), "llgo build") || !strings.Contains(errBuf.String(), "-exec") {
		t.Fatalf("unexpected cross llgo run diagnostic: %q", errBuf.String())
	}
}
