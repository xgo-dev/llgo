package main

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/browser"
	"github.com/xgo-dev/llgo/internal/browserdebug"
	"github.com/xgo-dev/llgo/internal/debuggers/session"
	"github.com/xgo-dev/llgo/internal/firmware"
	"github.com/xgo-dev/llgo/internal/wasmdebug"
	"github.com/xgo-dev/llgo/internal/wasmworkers"
	"github.com/xgo-dev/llgo/target"
)

func buildMinimalTestWasm(sections ...struct {
	name string
	data []byte
}) []byte {
	out := []byte{0x00, 'a', 's', 'm', 0x01, 0x00, 0x00, 0x00}
	appendUvarint := func(b []byte, v uint64) []byte {
		var tmp [binary.MaxVarintLen64]byte
		n := binary.PutUvarint(tmp[:], v)
		return append(b, tmp[:n]...)
	}
	for _, s := range sections {
		var payload []byte
		payload = appendUvarint(payload, uint64(len(s.name)))
		payload = append(payload, s.name...)
		payload = append(payload, s.data...)
		out = append(out, 0) // custom section ID
		out = appendUvarint(out, uint64(len(payload)))
		out = append(out, payload...)
	}
	return out
}

func writeMinimalTestELF32(t *testing.T, path string, loadAddr uint32, payload []byte) {
	t.Helper()
	// 52-byte ELF32 header + 32-byte PT_LOAD program header + payload.
	const ehdrSize = 52
	const phdrSize = 32
	const dataOff = ehdrSize + phdrSize
	buf := make([]byte, dataOff+len(payload))
	copy(buf[0:4], []byte{0x7f, 'E', 'L', 'F'})
	buf[4] = byte(elf.ELFCLASS32)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	binary.LittleEndian.PutUint16(buf[16:18], uint16(elf.ET_EXEC))
	binary.LittleEndian.PutUint16(buf[18:20], uint16(elf.EM_ARM))
	binary.LittleEndian.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	binary.LittleEndian.PutUint32(buf[24:28], loadAddr)
	binary.LittleEndian.PutUint32(buf[28:32], ehdrSize) // e_phoff
	binary.LittleEndian.PutUint16(buf[40:42], ehdrSize) // e_ehsize
	binary.LittleEndian.PutUint16(buf[42:44], phdrSize) // e_phentsize
	binary.LittleEndian.PutUint16(buf[44:46], 1)        // e_phnum

	// PT_LOAD program header
	ph := buf[ehdrSize:]
	binary.LittleEndian.PutUint32(ph[0:4], uint32(elf.PT_LOAD))
	binary.LittleEndian.PutUint32(ph[4:8], dataOff)
	binary.LittleEndian.PutUint32(ph[8:12], loadAddr)
	binary.LittleEndian.PutUint32(ph[12:16], loadAddr)
	binary.LittleEndian.PutUint32(ph[16:20], uint32(len(payload)))
	binary.LittleEndian.PutUint32(ph[20:24], uint32(len(payload)))
	binary.LittleEndian.PutUint32(ph[24:28], uint32(elf.PF_R|elf.PF_X))
	binary.LittleEndian.PutUint32(ph[28:32], 4)

	copy(buf[dataOff:], payload)
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatalf("write minimal ELF: %v", err)
	}
}

func TestCLIToolingFlagParsingAndValidation(t *testing.T) {
	t.Run("size_msan_stack_esp_flags", func(t *testing.T) {
		var fl cliFlags
		fs := flag.NewFlagSet("build", flag.ContinueOnError)
		fl.bind(fs)
		args := []string{
			"-size", "-size-format=json", "-size-level=package",
			"-debug-artifact=host",
			"-obin", "-ohex", "-oimg", "-ouf2", "-ozip",
			"-emulator", "-port=/dev/ttyUSB0", "-baudrate=921600",
			"-force-esp-clang", "-msan", "-pthread-stack-size=4MB",
		}
		if err := fs.Parse(args); err != nil {
			t.Fatalf("fs.Parse: %v", err)
		}
		cfg, err := fl.toBuildConfig(t.TempDir())
		if err != nil {
			t.Fatalf("toBuildConfig: %v", err)
		}
		if !fl.wantsSizeReport() || fl.sizeFormat != "json" || fl.sizeLevel != "package" {
			t.Fatalf("size flags mismatch: report=%v fmt=%q level=%q", fl.wantsSizeReport(), fl.sizeFormat, fl.sizeLevel)
		}
		if cfg.DebugArtifact != build.DebugArtifactHost || !cfg.MSan || !cfg.ForceEspClang || cfg.PthreadStackSize != 4<<20 {
			t.Fatalf("unexpected cfg: %+v", cfg)
		}
		fmts := fl.requestedOutFormats()
		if !fmts.Bin || !fmts.Hex || !fmts.Img || !fmts.UF2 || !fmts.Zip {
			t.Fatalf("expected all firmware formats enabled: %+v", fmts)
		}
		if !fl.emulator || fl.port != "/dev/ttyUSB0" || fl.baudRate != 921600 {
			t.Fatalf("unexpected device flags: emul=%v port=%q baud=%d", fl.emulator, fl.port, fl.baudRate)
		}
	})

	t.Run("aliases_and_rejections", func(t *testing.T) {
		var fl cliFlags
		fs := flag.NewFlagSet("build", flag.ContinueOnError)
		fl.bind(fs)
		if err := fs.Parse([]string{"-force-espclang", "-goroutine-stack-size=512KB"}); err != nil {
			t.Fatalf("parse aliases: %v", err)
		}
		cfg, err := fl.toBuildConfig(t.TempDir())
		if err != nil {
			t.Fatalf("toBuildConfig: %v", err)
		}
		if !cfg.ForceEspClang || cfg.PthreadStackSize != 512<<10 {
			t.Fatalf("aliases not applied: esp=%v stack=%d", cfg.ForceEspClang, cfg.PthreadStackSize)
		}

		for _, badArgs := range [][]string{
			{"build", "-size-format=xml", "."},
			{"build", "-size-level=symbol", "."},
			{"build", "-debug-artifact=bogus", "."},
			{"build", "-debug-artifact=none", "-ldflags=-w=false", "."},
			{"build", "-debug-artifact=external", "-ldflags=-w", "."},
			{"build", "-debug-artifact=host", "-target=wasi", "."},
			{"build", "-wasm-strip=bogus", "."},
			{"build", "-wasm-fs=bogus", "."},
			{"build", "-pthread-stack-size=5TB", "."},
			{"build", "-baudrate=-1", "."},
			{"build", "-msan", "-asan", "."},
			{"build", "-msan", "-race", "."},
			{"run", "-browser", "."},
		} {
			var out, errBuf bytes.Buffer
			if code := runCLI(badArgs, nil, &out, &errBuf); code == 0 {
				t.Errorf("runCLI(%q) unexpectedly succeeded", badArgs)
			}
		}
	})
}

func TestWasmDebugArtifactStripAndWorkersTooling(t *testing.T) {
	t.Run("wasm_external_and_embedded_debug_artifact", func(t *testing.T) {
		spec := &target.Spec{Name: "js/wasm", GOOS: "js", GOARCH: "wasm", Triple: "wasm32-unknown-emscripten"}
		spec.Finalize()
		dir := t.TempDir()
		wasmPath := filepath.Join(dir, "app.wasm")
		raw := buildMinimalTestWasm(
			struct {
				name string
				data []byte
			}{".debug_info", []byte("fake-dwarf-info-payload")},
			struct {
				name string
				data []byte
			}{"name", []byte{0x01, 0x00}},
			struct {
				name string
				data []byte
			}{"producers", []byte{0x00}},
			struct {
				name string
				data []byte
			}{"target_features", []byte{0x00}},
		)
		if err := os.WriteFile(wasmPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}

		var stderr bytes.Buffer
		arts, err := finalizeDebugArtifact(wasmPath, spec, build.Config{
			Mode:          build.ModeExe,
			DebugArtifact: build.DebugArtifactExternal,
		}, build.LDFlagsSpec{}, true, &stderr)
		if err != nil {
			t.Fatalf("finalizeDebugArtifact(external): %v", err)
		}
		sidecar := wasmPath + ".debug"
		if len(arts) != 1 || arts[0].Path != sidecar {
			t.Fatalf("expected external debug artifact %q, got %+v", sidecar, arts)
		}
		mainBytes, err := os.ReadFile(wasmPath)
		if err != nil {
			t.Fatal(err)
		}
		sideBytes, err := os.ReadFile(sidecar)
		if err != nil {
			t.Fatal(err)
		}
		extURL, hasURL, err := wasmdebug.ExternalURL(mainBytes)
		if err != nil || !hasURL || extURL != "app.wasm.debug" {
			t.Fatalf("ExternalURL = (%q, %v, %v), want (app.wasm.debug, true, nil)", extURL, hasURL, err)
		}
		hasMainDWARF, _ := wasmdebug.HasDWARF(mainBytes)
		hasSideDWARF, _ := wasmdebug.HasDWARF(sideBytes)
		if hasMainDWARF || !hasSideDWARF {
			t.Fatalf("HasDWARF(main=%v, side=%v), want (false, true)", hasMainDWARF, hasSideDWARF)
		}
		idMain, okMain, _ := wasmdebug.BuildID(mainBytes)
		idSide, okSide, _ := wasmdebug.BuildID(sideBytes)
		if !okMain || !okSide || !bytes.Equal(idMain, idSide) {
			t.Fatalf("build_id mismatch between main (%v) and sidecar (%v)", okMain, okSide)
		}

		// Re-run in embedded mode: sidecar must be removed and debugger record attached.
		if err := os.WriteFile(wasmPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := finalizeDebugArtifact(wasmPath, spec, build.Config{
			Mode:          build.ModeExe,
			DebugArtifact: build.DebugArtifactEmbedded,
		}, build.LDFlagsSpec{}, false, &stderr); err != nil {
			t.Fatalf("finalizeDebugArtifact(embedded): %v", err)
		}
		if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
			t.Fatalf("expected stale sidecar %s removed, stat err=%v", sidecar, err)
		}
		embBytes, _ := os.ReadFile(wasmPath)
		if _, ok, err := wasmdebug.DebuggerRecord(embBytes); err != nil || !ok {
			t.Fatalf("embedded module missing debugger ABI record: ok=%v err=%v", ok, err)
		}

		// Strip metadata via -wasm-strip=all.
		fl := &cliFlags{resolvedWasmStrip: wasmworkers.StripAll}
		if _, err := finalizePostLinkArtifacts(wasmPath, spec, build.Config{Mode: build.ModeExe}, fl, &stderr, nil, false); err != nil {
			t.Fatalf("finalizePostLinkArtifacts(wasm-strip=all): %v", err)
		}
		strippedBytes, _ := os.ReadFile(wasmPath)
		if has, _ := wasmdebug.HasDWARF(strippedBytes); has {
			t.Fatal("expected DWARF stripped by -wasm-strip=all")
		}
		if bytes.Contains(strippedBytes, []byte("producers")) {
			t.Fatal("expected producers section stripped by -wasm-strip=all")
		}
		if !bytes.Contains(strippedBytes, []byte("target_features")) {
			t.Fatal("expected target_features preserved by -wasm-strip=all")
		}
	})

	t.Run("wasm_workers_and_fs_config", func(t *testing.T) {
		newSpec := func(linker string) *target.Spec {
			s := &target.Spec{
				Name:         "emscripten",
				GOOS:         "js",
				GOARCH:       "wasm",
				Triple:       "wasm32-unknown-emscripten",
				WasmProfile:  "j32",
				WasmProvider: "emscripten",
				Linker:       linker,
			}
			s.Finalize()
			return s
		}

		// Multi-worker Emscripten with emcc and full FS attaches worker build tags, -pthread, and browser FS hooks.
		specWorkers := newSpec("emcc")
		flWorkers := &cliFlags{wasmStrip: "debug", wasmFS: "full"}
		cfgWorkers := build.Config{Mode: build.ModeExe}
		envWorkers := map[string]string{wasmworkers.EnvVar: "4"}
		if err := flWorkers.applyWasmTooling(specWorkers, &cfgWorkers, build.LDFlagsSpec{}, envWorkers, "/fake/root", false); err != nil {
			t.Fatalf("applyWasmTooling(workers=4, fs=full): %v", err)
		}
		if !slices.Contains(cfgWorkers.BuildTags, wasmworkers.WorkerBuildTag) {
			t.Fatalf("expected %s build tag in %v", wasmworkers.WorkerBuildTag, cfgWorkers.BuildTags)
		}
		if !slices.Contains(specWorkers.CFlags, "-pthread") {
			t.Fatalf("expected -pthread in spec.CFlags: %v", specWorkers.CFlags)
		}
		if !slices.Contains(specWorkers.LDFlags, "--js-library") {
			t.Fatalf("expected --js-library for emcc in spec.LDFlags: %v", specWorkers.LDFlags)
		}
		if flWorkers.resolvedWasmStrip != wasmworkers.StripDebug || flWorkers.resolvedWasmFS != wasmworkers.FSFull {
			t.Fatalf("resolved wasm modes mismatch: strip=%s fs=%s", flWorkers.resolvedWasmStrip, flWorkers.resolvedWasmFS)
		}

		// Multi-worker Emscripten with -wasm-fs=none must be rejected cleanly.
		flBad := &cliFlags{wasmFS: "none"}
		cfgBad := build.Config{Mode: build.ModeExe}
		if err := flBad.applyWasmTooling(newSpec("emcc"), &cfgBad, build.LDFlagsSpec{}, envWorkers, "/fake/root", false); err == nil {
			t.Fatal("expected error for multi-worker Emscripten with -wasm-fs=none")
		}

		// Single-worker Emscripten with emcc and -wasm-fs=none injects -sFILESYSTEM=0.
		specNoFS := newSpec("emcc")
		flNoFS := &cliFlags{wasmFS: "none"}
		cfgNoFS := build.Config{Mode: build.ModeExe}
		if err := flNoFS.applyWasmTooling(specNoFS, &cfgNoFS, build.LDFlagsSpec{}, nil, "/fake/root", false); err != nil {
			t.Fatalf("applyWasmTooling(fs=none): %v", err)
		}
		if !slices.Contains(specNoFS.LDFlags, "-sFILESYSTEM=0") {
			t.Fatalf("expected -sFILESYSTEM=0 in spec.LDFlags: %v", specNoFS.LDFlags)
		}

		// Raw wasm-ld (default when Linker is empty or wasm-ld) must NEVER receive emcc-only flags.
		for _, ldName := range []string{"", "wasm-ld"} {
			specLD := newSpec(ldName)
			flLD := &cliFlags{}
			cfgLD := build.Config{Mode: build.ModeExe}
			if err := flLD.applyWasmTooling(specLD, &cfgLD, build.LDFlagsSpec{}, nil, "/fake/root", false); err != nil {
				t.Fatalf("applyWasmTooling(linker=%q): %v", ldName, err)
			}
			for _, f := range specLD.LDFlags {
				if f == "--pre-js" || f == "--js-library" || strings.HasPrefix(f, "-s") {
					t.Fatalf("raw wasm-ld (linker=%q) unexpectedly received emcc flag %q in %v", ldName, f, specLD.LDFlags)
				}
			}
		}
	})
}

func TestFirmwareEmittersAndEmulatorCommand(t *testing.T) {
	dir := t.TempDir()
	elfPath := filepath.Join(dir, "blink.elf")
	payload := []byte{0x00, 0x20, 0x00, 0x20, 0x09, 0x00, 0x00, 0x08, 0xde, 0xad, 0xbe, 0xef}
	writeMinimalTestELF32(t, elfPath, 0x08000000, payload)

	spec := &target.Spec{
		Name:         "pico-test",
		GOOS:         "none",
		GOARCH:       "arm",
		Triple:       "thumbv6m-none-eabi",
		UF2FamilyID:  "0xe48bff56",
		BinaryFormat: "uf2",
		Emulator:     `fake-emu --port={port} --baud={baudrate} --uf2="{uf2}" --elf="{out}"`,
	}
	spec.Finalize()

	outs, arts, err := emitFirmwareOutputs(elfPath, spec, firmware.OutFormats{
		Bin: true,
		Hex: true,
		UF2: true,
	}, io.Discard)
	if err != nil {
		t.Fatalf("emitFirmwareOutputs: %v", err)
	}
	if len(arts) != 3 {
		t.Fatalf("expected 3 firmware artifacts, got %d (%+v)", len(arts), arts)
	}
	binData, err := os.ReadFile(outs.Bin)
	if err != nil || !bytes.Equal(binData, payload) {
		t.Fatalf("bin output mismatch: err=%v got=%x want=%x", err, binData, payload)
	}
	hexData, err := os.ReadFile(outs.Hex)
	if err != nil || !strings.HasPrefix(string(hexData), ":") {
		t.Fatalf("hex output invalid: err=%v data=%q", err, hexData)
	}
	uf2Data, err := os.ReadFile(outs.UF2)
	if err != nil || len(uf2Data) < 512 || string(uf2Data[:4]) != "UF2\n" {
		t.Fatalf("uf2 output invalid: err=%v len=%d", err, len(uf2Data))
	}

	nrfSpec := &target.Spec{Name: "nrf-test", GOOS: "none", GOARCH: "arm", Triple: "thumbv7em-none-eabihf", BinaryFormat: "nrf-dfu"}
	nrfSpec.Finalize()
	nrfOuts, nrfArts, err := emitFirmwareOutputs(elfPath, nrfSpec, firmware.OutFormats{Zip: true}, io.Discard)
	if err != nil {
		t.Fatalf("emitFirmwareOutputs(nrf-dfu zip): %v", err)
	}
	if len(nrfArts) != 1 {
		t.Fatalf("expected 1 nrf zip artifact, got %d", len(nrfArts))
	}
	zipData, err := os.ReadFile(nrfOuts.Zip)
	if err != nil || len(zipData) < 4 || string(zipData[:2]) != "PK" {
		t.Fatalf("zip output invalid: err=%v len=%d", err, len(zipData))
	}

	// Verify aliasing safety when output path already has .uf2 extension.
	aliasPath := filepath.Join(dir, "alias.uf2")
	writeMinimalTestELF32(t, aliasPath, 0x08000000, payload)
	aliasOuts, _, err := emitFirmwareOutputs(aliasPath, spec, firmware.OutFormats{Bin: true, UF2: true}, io.Discard)
	if err != nil {
		t.Fatalf("emitFirmwareOutputs(aliased): %v", err)
	}
	if data, err := os.ReadFile(aliasOuts.UF2); err != nil || string(data[:4]) != "UF2\n" {
		t.Fatalf("aliased uf2 invalid: err=%v", err)
	}
	if data, err := os.ReadFile(aliasOuts.Bin); err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("aliased bin invalid: err=%v", err)
	}

	cmd, err := buildEmulatorCommand(spec, elfPath, []string{"--arg1"}, "/dev/ttyACM0", 57600, "/llgo-root", "", nil, io.Discard)
	if err != nil {
		t.Fatalf("buildEmulatorCommand: %v", err)
	}
	joined := strings.Join(cmd.Args, " ")
	for _, want := range []string{"fake-emu", "--port=/dev/ttyACM0", "--baud=57600", "blink.uf2", "blink.elf", "--arg1"} {
		if !strings.Contains(joined, want) {
			t.Errorf("emulator args %q missing %q", joined, want)
		}
	}
}

func TestBrowserRunServerAndCrosscompileHooks(t *testing.T) {
	t.Run("browser_run_server_headers", func(t *testing.T) {
		dir := t.TempDir()
		wasmPath := filepath.Join(dir, "demo.wasm")
		wasmBytes := buildMinimalTestWasm()
		if err := os.WriteFile(wasmPath, wasmBytes, 0o644); err != nil {
			t.Fatal(err)
		}

		origWait := waitBrowserRunServer
		t.Cleanup(func() { waitBrowserRunServer = origWait })

		var gotCOOP, gotCOEP string
		var gotBody []byte
		waitBrowserRunServer = func(_ context.Context, srv *browser.RunServer) error {
			resp, err := http.Get(srv.URL + "/demo.wasm")
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			gotCOOP = resp.Header.Get("Cross-Origin-Opener-Policy")
			gotCOEP = resp.Header.Get("Cross-Origin-Embedder-Policy")
			gotBody, err = io.ReadAll(resp.Body)
			return err
		}

		var out, errBuf bytes.Buffer
		if code := runBrowserServerForRun(wasmPath, &out, &errBuf); code != 0 {
			t.Fatalf("runBrowserServerForRun failed (%d): %s", code, errBuf.String())
		}
		if !strings.Contains(out.String(), "http://127.0.0.1:") {
			t.Fatalf("expected loopback URL in output: %q", out.String())
		}
		if gotCOOP != "same-origin" || gotCOEP != "require-corp" {
			t.Fatalf("missing COOP/COEP headers: coop=%q coep=%q", gotCOOP, gotCOEP)
		}
		if !bytes.Equal(gotBody, wasmBytes) {
			t.Fatalf("served wasm bytes mismatch")
		}
	})

	t.Run("offline_esp_clang_and_linux_sysroot", func(t *testing.T) {
		fakeRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(fakeRoot, "targets"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fakeRoot, "targets", "wasi.json"), []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fakeRoot, "go.mod"), []byte("module github.com/xgo-dev/llgo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		espBinDir := filepath.Join(fakeRoot, "crosscompile", "clang", "bin")
		if err := os.MkdirAll(espBinDir, 0o755); err != nil {
			t.Fatal(err)
		}
		fakeClang := filepath.Join(espBinDir, "clang")
		if runtime.GOOS == "windows" {
			fakeClang += ".exe"
		}
		if err := os.WriteFile(fakeClang, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		spec := &target.Spec{Name: "esp32", GOOS: "none", GOARCH: "xtensa", Triple: "xtensa-esp32-elf"}
		spec.Finalize()
		cfg := build.Config{Target: spec, ForceEspClang: true, CacheDir: t.TempDir()}
		t.Setenv("LLGO_ROOT", fakeRoot)
		gotClang, err := configureCrossCompileToolchain(&cfg, map[string]string{"LLGO_ROOT": fakeRoot}, fakeRoot)
		if err != nil {
			t.Fatalf("configureCrossCompileToolchain(esp): %v", err)
		}
		if gotClang != fakeClang || cfg.Toolchain == nil || cfg.Toolchain.Native == nil || cfg.Toolchain.Native.EspClang != fakeClang {
			t.Fatalf("expected esp-clang %q, got override=%q tc=%+v", fakeClang, gotClang, cfg.Toolchain)
		}

		// Linux cross-compilation sysroot lookup (offline via LLGO_LINUX_SYSROOT).
		crossArch := "arm64"
		if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" {
			crossArch = "amd64"
		}
		linSpec, err := target.Resolve("linux", crossArch, "")
		if err != nil {
			t.Fatal(err)
		}
		fakeSysroot := t.TempDir()
		linCfg := build.Config{Target: linSpec}
		fileEnv := map[string]string{"LLGO_ROOT": fakeRoot, "LLGO_LINUX_SYSROOT": fakeSysroot}
		if _, err := configureCrossCompileToolchain(&linCfg, fileEnv, fakeRoot); err != nil {
			t.Fatalf("configureCrossCompileToolchain(linux sysroot): %v", err)
		}
		wantCanonical, _ := filepath.EvalSymlinks(fakeSysroot)
		wantCanonical, _ = filepath.Abs(wantCanonical)
		if linCfg.Toolchain == nil || linCfg.Toolchain.Native == nil || linCfg.Toolchain.Native.SDKPath != wantCanonical {
			t.Fatalf("expected linux sysroot %q, got %+v", wantCanonical, linCfg.Toolchain)
		}
	})
}

func TestCLIToolingEndToEndBuildRunTestDebug(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("host E2E tooling test requires darwin or linux")
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not found")
	}

	modDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/clitooling\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mainSrc := `package main

import (
	"fmt"
	"runtime"
	"strings"
)

func main() {
	done := make(chan string, 1)
	go func() {
		_, f, l, ok := runtime.Caller(0)
		done <- fmt.Sprintf("ok=%v:%v:%d", ok, strings.HasSuffix(f, "main.go"), l)
	}()
	fmt.Println(<-done)
}
`
	testSrc := `package main

import "testing"

func TestSmoke(t *testing.T) {
	if 1+1 != 2 {
		t.Fatal("math broken")
	}
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(mainSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "main_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(modDir)

	// 1. `llgo build -size -size-format=json -size-level=package -ldflags=-compressdwarf=false`
	outBin := filepath.Join(t.TempDir(), "app")
	var bOut, bErr bytes.Buffer
	if code := runCLI([]string{
		"build", "-O1", "-cache-dir=" + cacheDir,
		"-size", "-size-format=json", "-size-level=package",
		"-ldflags=-compressdwarf=false", "-pthread-stack-size=4MB",
		"-o", outBin, ".",
	}, nil, &bOut, &bErr); code != 0 {
		t.Fatalf("llgo build -size failed (%d): %s", code, bErr.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(bOut.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid JSON size report %q: %v", bOut.String(), err)
	}
	if parsed["level"] != "package" {
		t.Fatalf("JSON size report level = %v, want package", parsed["level"])
	}

	// 2. `llgo run -size` writes program output to stdout and size report to stderr.
	var rOut, rErr bytes.Buffer
	if code := runCLI([]string{
		"run", "-O1", "-cache-dir=" + cacheDir, "-size", ".",
	}, nil, &rOut, &rErr); code != 0 {
		t.Fatalf("llgo run -size failed (%d): %s", code, rErr.String())
	}
	if got := strings.TrimSpace(rOut.String()); got != "ok=true:true:12" {
		t.Fatalf("llgo run stdout = %q, want %q", got, "ok=true:true:12")
	}
	if !strings.Contains(rErr.String(), "Total") && !strings.Contains(rErr.String(), "flash") && !strings.Contains(rErr.String(), "code") {
		t.Fatalf("expected size report on stderr, got %q", rErr.String())
	}

	// 3. `llgo test -size -size-format=json` emits JSON size report on stderr while test passes.
	var tOut, tErr bytes.Buffer
	if code := runCLI([]string{
		"test", "-O1", "-cache-dir=" + cacheDir, "-size", "-size-format=json", ".",
	}, nil, &tOut, &tErr); code != 0 {
		t.Fatalf("llgo test -size failed (%d): %s\n%s", code, tOut.String(), tErr.String())
	}
	var testSize map[string]any
	if err := json.Unmarshal(tErr.Bytes(), &testSize); err != nil {
		t.Fatalf("invalid JSON size report from llgo test: %q (%v)", tErr.String(), err)
	}

	// 4. `llgo debug` builds with DWARF and routes to session.Run with passthrough args.
	origSession := runDebugSessionFunc
	t.Cleanup(func() { runDebugSessionFunc = origSession })
	var gotSess session.Config
	runDebugSessionFunc = func(cfg session.Config, _ io.Reader, _, _ io.Writer) error {
		gotSess = cfg
		return nil
	}
	var dOut, dErr bytes.Buffer
	if code := runCLI([]string{
		"debug", "-cache-dir=" + cacheDir, "-backend=lldb",
		"-source-map=/from=/to", ".", "--", "-b", "-o", "run",
	}, nil, &dOut, &dErr); code != 0 {
		t.Fatalf("llgo debug failed (%d): %s", code, dErr.String())
	}
	if gotSess.Options.Backend != session.BackendLLDB || !slices.Equal(gotSess.DebuggerArgs, []string{"-b", "-o", "run"}) {
		t.Fatalf("unexpected debug session config: %+v", gotSess)
	}
	_ = browserdebug.IndexVersion

	// 5. `llgo build -pclntab=external -pclntab-load=required` CLI E2E.
	reqBin := filepath.Join(t.TempDir(), "reqbin")
	var pOut, pErr bytes.Buffer
	if code := runCLI([]string{
		"build", "-O1", "-cache-dir=" + cacheDir,
		"-ldflags=-s -w", "-pclntab=external", "-pclntab-load=required",
		"-o", reqBin, ".",
	}, nil, &pOut, &pErr); code != 0 {
		t.Fatalf("llgo build -pclntab-load=required failed (%d): %s", code, pErr.String())
	}
	runOut, err := exec.Command(reqBin).CombinedOutput()
	if err != nil || strings.TrimSpace(string(runOut)) != "ok=true:true:12" {
		t.Fatalf("required bin run = (%q, %v)", runOut, err)
	}
}
