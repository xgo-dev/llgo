package cl_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"go/ast"
	gobuild "go/build"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qiniu/x/test"
	"github.com/xgo-dev/llgo/cl/cltest"
	"github.com/xgo-dev/llgo/internal/build"
	"github.com/xgo-dev/llgo/internal/env"
	"github.com/xgo-dev/llgo/internal/firmware"
	"golang.org/x/tools/go/gcexportdata"
)

// TestBaremetalWallTimeHookSelection pins the wall-clock wiring for every
// target combination, in the style of internal/build's sync/time backend
// matrix: the RV32 fiber-scheduler baremetal targets compile the cycle-clock
// time hooks (real wall+mono in time.Now, live SetWallTime) and carry the
// wall anchor in internal/runtime's clock file, while nogc, xtensa, non-llgo
// and pre-go1.23 baremetal builds keep their degenerate hooks (epoch-zero
// wall, no-op SetWallTime), and hosted and wasm keep their OS clock with the
// documented no-op. Every selected hook file must declare SetWallTime so the
// runtime/wallclock package's linkname pull links on every combination, and
// every combination must type-check: file-selection checks cannot see a
// missing package-level provider (any selected file may name a symbol no
// selected file defines), which is exactly how a hook file can pass while
// its build fails at link time.
func TestBaremetalWallTimeHookSelection(t *testing.T) {
	libDir := filepath.Join(env.LLGoRuntimeDir(), "internal", "lib", "runtime")
	for _, test := range []struct {
		name, goos, goarch string
		tags               []string
		releaseMinor       int // when nonzero, pin gobuild release tags at go1.<N>
		wantFiles          []string
		omit               []string
	}{
		{
			// The live-clock fiber target: real wall+mono in time.Now and a
			// SetWallTime that re-anchors the wall clock.
			name: "esp32s31 fiber takes live wall clock hooks", goos: "linux", goarch: "arm",
			tags:      []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "esp32s31", "esp"},
			wantFiles: []string{"time_fiber_baremetal_llgo.go"},
			omit:      []string{"time_baremetal_llgo.go", "time_baremetal_legacy_llgo.go", "time_heap_common_llgo.go"},
		},
		{
			// Same hooks for the esp32c3 and generic fiber targets: the file
			// compiles, but the chip gate (BaremetalCycleClock=false) keeps
			// time.Now at the zero instant and SetWallTime a no-op there.
			name: "esp32c3 fiber compiles wall hooks behind the chip gate", goos: "linux", goarch: "arm",
			tags:      []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "esp32c3", "esp"},
			wantFiles: []string{"time_fiber_baremetal_llgo.go"},
			omit:      []string{"time_baremetal_llgo.go", "time_baremetal_legacy_llgo.go", "time_heap_common_llgo.go"},
		},
		{
			name: "generic riscv32 fiber compiles wall hooks behind the chip gate", goos: "linux", goarch: "arm",
			tags:      []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32"},
			wantFiles: []string{"time_fiber_baremetal_llgo.go"},
			omit:      []string{"time_baremetal_llgo.go", "time_baremetal_legacy_llgo.go", "time_heap_common_llgo.go"},
		},
		{
			// nogc drops the whole fiber scheduler, wall clock included.
			name: "riscv32 baremetal nogc keeps degenerate wall hooks", goos: "linux", goarch: "arm",
			tags:      []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "nogc"},
			wantFiles: []string{"time_baremetal_llgo.go"},
			omit:      []string{"time_fiber_baremetal_llgo.go", "time_baremetal_legacy_llgo.go", "time_heap_common_llgo.go"},
		},
		{
			// xtensa keeps the pthread fallback scheduler and degenerate hooks.
			// The xtensa tag matches the real target chain (targets/xtensa.json).
			name: "xtensa baremetal keeps degenerate wall hooks", goos: "linux", goarch: "arm",
			tags:      []string{"llgo", "baremetal", "tinygo.xtensa", "xtensa", "esp32"},
			wantFiles: []string{"time_baremetal_llgo.go"},
			omit:      []string{"time_fiber_baremetal_llgo.go", "time_baremetal_legacy_llgo.go", "time_heap_common_llgo.go"},
		},
		{
			// Non-llgo baremetal keeps the degenerate hooks too.
			name: "riscv32 baremetal without llgo keeps degenerate wall hooks", goos: "linux", goarch: "arm",
			tags:      []string{"baremetal", "tinygo.riscv", "tinygo.riscv32"},
			wantFiles: []string{"time_baremetal_llgo.go"},
			omit:      []string{"time_fiber_baremetal_llgo.go", "time_baremetal_legacy_llgo.go", "time_heap_common_llgo.go"},
		},
		{
			// Before go1.23 the baremetal wall hooks are the legacy stubs, and
			// nanotime comes from the matching legacy provider.
			name: "pre-go1.23 baremetal keeps legacy wall hooks", goos: "linux", goarch: "arm",
			tags:         []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "esp32s31", "esp"},
			releaseMinor: 22,
			wantFiles:    []string{"time_baremetal_legacy_llgo.go", "nanotime_baremetal_legacy_llgo.go"},
			omit:         []string{"time_fiber_baremetal_llgo.go", "time_baremetal_llgo.go", "time_heap_common_llgo.go"},
		},
		{
			// Hosted keeps its OS clock; the baremetal hook files stay out.
			name: "hosted darwin keeps OS clock wall hooks", goos: "darwin", goarch: "arm64",
			tags:      []string{"llgo"},
			wantFiles: []string{"time_heap_common_llgo.go"},
			omit:      []string{"time_fiber_baremetal_llgo.go", "time_baremetal_llgo.go", "time_baremetal_legacy_llgo.go"},
		},
		{
			name: "hosted linux keeps OS clock wall hooks", goos: "linux", goarch: "amd64",
			tags:      []string{"llgo"},
			wantFiles: []string{"time_heap_common_llgo.go"},
			omit:      []string{"time_fiber_baremetal_llgo.go", "time_baremetal_llgo.go", "time_baremetal_legacy_llgo.go"},
		},
		{
			name: "wasm keeps OS clock wall hooks", goos: "js", goarch: "wasm",
			// llgo.wasm.gc.linear is the real wasm build's GC tag; without it
			// the package has no Alloc provider and cannot link.
			tags:      []string{"llgo", "llgo.wasm.gc.linear"},
			wantFiles: []string{"time_heap_common_llgo.go"},
			omit:      []string{"time_fiber_baremetal_llgo.go", "time_baremetal_llgo.go", "time_baremetal_legacy_llgo.go"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := gobuild.Default
			ctx.GOOS = test.goos
			ctx.GOARCH = test.goarch
			ctx.BuildTags = test.tags
			if test.releaseMinor != 0 {
				tags := make([]string, 0, test.releaseMinor)
				for minor := 1; minor <= test.releaseMinor; minor++ {
					tags = append(tags, fmt.Sprintf("go1.%d", minor))
				}
				ctx.ReleaseTags = tags
			}
			pkg, err := ctx.ImportDir(libDir, 0)
			if err != nil {
				t.Fatal(err)
			}
			selected := make(map[string]bool, len(pkg.GoFiles))
			for _, name := range pkg.GoFiles {
				selected[filepath.Base(name)] = true
			}
			if !selected[test.wantFiles[0]] {
				t.Errorf("%s was not selected; GoFiles=%v", test.wantFiles[0], pkg.GoFiles)
			}
			for _, name := range test.wantFiles[1:] {
				if !selected[name] {
					t.Errorf("%s was not selected; GoFiles=%v", name, pkg.GoFiles)
				}
			}
			for _, name := range test.omit {
				if selected[name] {
					t.Errorf("%s was unexpectedly selected", name)
				}
			}
			// The wallclock package's linkname pull must resolve on every
			// combination: the selected hook file declares the def-side
			// runtime.SetWallTime rename.
			src, err := os.ReadFile(filepath.Join(libDir, test.wantFiles[0]))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(src), "//go:linkname SetWallTime runtime.SetWallTime") {
				t.Errorf("%s lost the runtime.SetWallTime linkname", test.wantFiles[0])
			}
			// And the selection must compile: the checks above pass for any
			// file that gobuild picks, even when it calls a hook no selected
			// file provides, which only surfaces at link time.
			typecheckRuntimeSelection(t, ctx, libDir)
		})
	}

	// The wall anchor itself lives in internal/runtime's clock file, compiled
	// only for the fiber targets: nogc drops the file, and with it the clock
	// ring, exactly like the sync/time matrix in internal/build pins.
	coreDir := filepath.Join(env.LLGoRuntimeDir(), "internal", "runtime")
	for _, test := range []struct {
		name         string
		tags         []string
		wantClockSrc bool
	}{
		{
			name:         "esp32s31 compiles the wall anchor",
			tags:         []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "esp32s31", "esp"},
			wantClockSrc: true,
		},
		{
			name:         "esp32c3 compiles the wall anchor behind the chip gate",
			tags:         []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "esp32c3", "esp"},
			wantClockSrc: true,
		},
		{
			name:         "generic riscv32 compiles the wall anchor behind the chip gate",
			tags:         []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32"},
			wantClockSrc: true,
		},
		{
			name:         "nogc drops the wall anchor",
			tags:         []string{"llgo", "baremetal", "tinygo.riscv", "tinygo.riscv32", "nogc"},
			wantClockSrc: false,
		},
	} {
		t.Run("clock/"+test.name, func(t *testing.T) {
			ctx := gobuild.Default
			ctx.GOOS = "linux"
			ctx.GOARCH = "arm"
			ctx.BuildTags = test.tags
			pkg, err := ctx.ImportDir(coreDir, 0)
			if err != nil {
				t.Fatal(err)
			}
			selected := slices.ContainsFunc(pkg.GoFiles, func(name string) bool {
				return filepath.Base(name) == "clock_fiber_baremetal.go"
			})
			if selected != test.wantClockSrc {
				t.Errorf("clock_fiber_baremetal.go selected=%v, want %v; GoFiles=%v", selected, test.wantClockSrc, pkg.GoFiles)
			}
		})
	}

	// The public API package must stay buildable by the upstream toolchain:
	// user code (and every fixture's export-data build) type-checks it with
	// gc, which knows nothing about the runtime.SetWallTime implementation.
	t.Run("wallclock package builds under gc", func(t *testing.T) {
		pkgDir := filepath.Join(env.LLGoRuntimeDir(), "wallclock")
		cmd := exec.Command("go", "build", "./...")
		cmd.Dir = pkgDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("gc build of runtime/wallclock failed: %v\n%s", err, out)
		}
		src, err := os.ReadFile(filepath.Join(pkgDir, "wallclock.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), "//go:linkname setWallTime runtime.SetWallTime") {
			t.Error("wallclock.go lost the runtime.SetWallTime pull declaration")
		}
	})
}

// runtimePkgPath is lib/runtime's import path inside the runtime module.
const runtimePkgPath = "github.com/xgo-dev/llgo/runtime/internal/lib/runtime"

// typecheckRuntimeSelection type-checks the lib/runtime files go/build
// selects under ctx, resolving the package's dependencies from gc export
// data built with the real toolchain. Those dependencies keep the
// toolchain's go1.x release tags rather than ctx.ReleaseTags — only go1.26+
// dependency files are affected, and the check targets lib/runtime's own
// symbol set — so every package-level name the selection uses must come
// from the selection itself or from a real import, exactly what a link
// needs and what file-selection checks cannot see.
func typecheckRuntimeSelection(t *testing.T, ctx gobuild.Context, libDir string) {
	t.Helper()
	pkg, err := ctx.ImportDir(libDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "list", "-e", "-export", "-deps",
		"-tags", strings.Join(ctx.BuildTags, ","),
		"-f", "{{.ImportPath}}\t{{.Export}}",
		"./internal/lib/runtime")
	cmd.Dir = env.LLGoRuntimeDir()
	cmd.Env = append(os.Environ(),
		"GOOS="+ctx.GOOS, "GOARCH="+ctx.GOARCH, "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -export failed: %v\n%s", err, out)
	}
	fset := token.NewFileSet()
	imports := exportImporter{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		path, file, ok := strings.Cut(line, "\t")
		if !ok || file == "" || path == "unsafe" || path == runtimePkgPath {
			continue
		}
		f, err := os.Open(file)
		if err != nil {
			t.Fatalf("open export data for %s: %v", path, err)
		}
		archive, err := gcexportdata.NewReader(f)
		if err != nil {
			f.Close()
			t.Fatalf("archive %s: %v", path, err)
		}
		_, err = gcexportdata.Read(archive, fset, imports, path)
		f.Close()
		if err != nil {
			t.Fatalf("read export data for %s: %v", path, err)
		}
	}
	var files []*ast.File
	for _, name := range pkg.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Join(libDir, name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		files = append(files, f)
	}
	conf := types.Config{
		Importer: imports,
	}
	var errs []error
	conf.Error = func(err error) { errs = append(errs, err) }
	err = types.NewChecker(&conf, fset, types.NewPackage(runtimePkgPath, "runtime"), nil).Files(files)
	if len(errs) == 0 {
		if err != nil {
			t.Errorf("selection does not type-check: %v", err)
		}
		return
	}
	for _, err := range errs {
		t.Errorf("selection does not type-check: %v", err)
	}
}

// exportImporter resolves lib/runtime's imports from the export data the
// go list call in typecheckRuntimeSelection produced.
type exportImporter map[string]*types.Package

func (m exportImporter) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	if p, ok := m[path]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("no export data for %s", path)
}

// espEmuTarget describes one baremetal ESP target esp-emu boots from a
// ROM-loaded SRAM app image. The XIP flash targets boot through the ESP-IDF
// second-stage bootloader instead and keep their own helpers below.
type espEmuTarget struct {
	target     string      // llgo target name, e.g. "esp32c3-basic"
	emuArg     string      // esp-emu --chip value
	imageID    uint16      // chip id recorded in the ESP image header
	flashOff   int         // app image offset inside the merged flash dump
	ramWindows [][2]uint64 // physical RAM windows an allocated section may occupy
	// console is the esp-emu --console value; empty means usb-jtag, the
	// console the S3 and S31 demos print to. The C3 demo console is UART0
	// (auto lets the emulator follow the firmware's console choice).
	console string
}

var (
	// The ESP32-C3 boots the app image from flash offset 0x0. Its 400 KiB
	// SRAM maps as two disjoint windows: the data bus sees the low 256 KiB
	// and the instruction bus maps the 256 KiB directly above it, below the
	// 16 KiB ICACHE (targets/esp32c3.memory.ld).
	esp32c3BasicTarget = espEmuTarget{
		target:  "esp32c3-basic",
		emuArg:  "esp32c3",
		imageID: 0x0005,
		ramWindows: [][2]uint64{
			{0x3fc80000, 0x3fca0000},
			{0x403a0000, 0x403e0000},
		},
		console: "auto",
	}
	// The ESP32-S31 baremetal target maps one 512 KiB DIRAM window for code
	// and data, and esp-emu boots the app image from flash offset 0x2000.
	esp32s31BasicTarget = espEmuTarget{
		target:     "esp32s31-basic",
		emuArg:     "esp32s31",
		imageID:    0x0020,
		flashOff:   0x2000,
		ramWindows: [][2]uint64{{0x2f000000, 0x2f080000}},
	}
)

// The flash (XIP) variant boots through the ESP-IDF second-stage bootloader.
const (
	s31XIPWindowBase    = 0x40000000
	s31XIPBootloaderOff = 0x2000
	s31XIPPartitionOff  = 0x8000
	s31XIPAppOff        = 0x10000
)

// TestS31XIPReflectSmoke runs the flash (XIP) target through the ESP-IDF
// second-stage bootloader under esp-emu. reflectmkfn exercises the libffi
// closure bridge, whose trampolines execute from SRAM allocated at runtime —
// exactly the path the SRAM-only layout cannot fit. The test needs the
// bootloader and partition table binaries of any ESP-IDF build for esp32s31
// (docker run espressif/idf:latest idf.py build); their paths come through
// LLGO_S31_XIP_BOOTLOADER and LLGO_S31_XIP_PARTTABLE.
func TestS31XIPReflectSmoke(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}
	bootloader := os.Getenv("LLGO_S31_XIP_BOOTLOADER")
	parttable := os.Getenv("LLGO_S31_XIP_PARTTABLE")
	if bootloader == "" || parttable == "" {
		t.Skip("flash (XIP) boot assets not configured; set LLGO_S31_XIP_BOOTLOADER and LLGO_S31_XIP_PARTTABLE")
	}

	elfPath := buildS31ELFWithTarget(t, "esp32s31-flash", "./_testgo/reflectmkfn", t.TempDir())
	assertS31CacheSyncWrap(t, elfPath)

	appImg := filepath.Join(t.TempDir(), "app.bin")
	if err := firmware.ConvertFormats("esp32s31", "", map[string]string{
		"out": elfPath,
		"bin": appImg,
	}); err != nil {
		t.Fatalf("app image generation failed: %v", err)
	}
	assertS31XIPImage(t, appImg)

	imgPath := filepath.Join(t.TempDir(), "flash.bin")
	mergeS31XIPFlash(t, bootloader, parttable, appImg, imgPath)
	raw := runS31XIPImage(t, emu, imgPath, "reflectmkfn ok")
	if !strings.Contains(s31XIPAppOutput(t, raw), "reflectmkfn ok") {
		t.Fatalf("missing reflectmkfn marker\n%s", espOutputTail(raw))
	}
}

// TestS31XIPFmtConsole runs the fmtall golden fixture on the flash (XIP)
// target. fmt reaches the USB-Serial/JTAG console through os.Stdout →
// syscall.Write → internal/runtime/syscall/linux.Syscall6, whose baremetal
// arm answer routes to the C library's write() — a path hexpkg and
// reflectmkfn never exercise (builtin println and no output respectively),
// which is why a broken fmt console went unnoticed until the first fmt XIP
// run. The runtime golden pins the routing together with fmt's formatting.
func TestS31XIPFmtConsole(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}
	bootloader := os.Getenv("LLGO_S31_XIP_BOOTLOADER")
	parttable := os.Getenv("LLGO_S31_XIP_PARTTABLE")
	if bootloader == "" || parttable == "" {
		t.Skip("flash (XIP) boot assets not configured; set LLGO_S31_XIP_BOOTLOADER and LLGO_S31_XIP_PARTTABLE")
	}

	elfPath := buildS31ELFWithTarget(t, "esp32s31-flash", "./_testgo/fmtall", t.TempDir())
	appImg := filepath.Join(t.TempDir(), "app.bin")
	if err := firmware.ConvertFormats("esp32s31", "", map[string]string{
		"out": elfPath,
		"bin": appImg,
	}); err != nil {
		t.Fatalf("app image generation failed: %v", err)
	}
	assertS31XIPImage(t, appImg)

	_, expected, err := cltest.ReadGolden(filepath.Join("_testgo/fmtall", "expect.txt"))
	if err != nil {
		t.Fatal("ReadGolden failed:", err)
	}

	imgPath := filepath.Join(t.TempDir(), "flash.bin")
	mergeS31XIPFlash(t, bootloader, parttable, appImg, imgPath)
	raw := runS31XIPImage(t, emu, imgPath, goldenExitKey(string(expected)))

	filtered := s31XIPAppOutput(t, raw)
	if test.Diff(t, filepath.Join("_testgo/fmtall", "expect.txt.new"),
		normalizeGoldenOutput(filtered), normalizeGoldenOutput(string(expected))) {
		t.Fatal("unexpected output")
	}
}

// s31XIPAppOutput returns the application output from a merged-flash run:
// everything after the bootloader's "Loaded app from partition" line with
// CRLF line endings and emulator log lines removed. Besides log filtering,
// cltest.FilterEmulatorOutput also carries the truncation semantics of
// cutting everything up to and including the ROM's "entry 0x…" boot line;
// in this XIP flow that line precedes the marker above, so the explicit
// marker scan drives the cut.
func s31XIPAppOutput(t *testing.T, raw string) string {
	t.Helper()
	lines := strings.Split(raw, "\n")
	for i, line := range lines {
		if strings.Contains(line, "Loaded app from partition") {
			return filterEspEmuOutput(cltest.FilterEmulatorOutput(strings.Join(lines[i+1:], "\n")))
		}
	}
	t.Fatalf("bootloader log marker not found\n%s", espOutputTail(raw))
	return ""
}

// assertS31XIPImage checks the app image the bootloader will parse: the
// writable segment first with the app descriptor at image offset 0x20,
// exactly two mapped segments, and every mapped segment holding its data at
// the file offset its virtual address maps to (offset in the image file must
// equal VMA-0x40000000, modulo the MMU page size, since the app partition is
// 64 KiB aligned).
func assertS31XIPImage(t *testing.T, imgPath string) {
	t.Helper()
	img, err := os.ReadFile(imgPath)
	if err != nil {
		t.Fatal(err)
	}
	if img[0] != 0xE9 {
		t.Fatalf("not an ESP image: magic %#x", img[0])
	}
	const appDescMagic = 0xABCD5432
	if got := binary.LittleEndian.Uint32(img[0x20:]); got != appDescMagic {
		t.Fatalf("app descriptor magic at image offset 0x20: got %#x", got)
	}
	off := 24
	maps := 0
	for seg := 0; seg < int(img[1]); seg++ {
		if off+8 > len(img) {
			t.Fatalf("segment %d header past end of image", seg)
		}
		addr := binary.LittleEndian.Uint32(img[off:])
		length := binary.LittleEndian.Uint32(img[off+4:])
		off += 8
		if off+int(length) > len(img) {
			t.Fatalf("segment %d data past end of image", seg)
		}
		if addr >= s31XIPWindowBase {
			maps++
			if want := addr - s31XIPWindowBase; uint32(off) != want {
				t.Fatalf("mapped segment %d data at file offset %#x, virtual address %#x maps %#x", seg, off, addr, want)
			}
		}
		off += int(length)
	}
	if maps != 2 {
		t.Fatalf("bootloader expects exactly 2 mapped segments, image has %d", maps)
	}
}

// mergeS31XIPFlash assembles the 4 MiB flash dump: bootloader, partition
// table and the application at their ESP-IDF default offsets.
func mergeS31XIPFlash(t *testing.T, bootloader, parttable, appImg, imgPath string) {
	t.Helper()
	flash := make([]byte, 4*1024*1024)
	for i := range flash {
		flash[i] = 0xFF
	}
	for _, place := range []struct {
		off int
		src string
	}{
		{s31XIPBootloaderOff, bootloader},
		{s31XIPPartitionOff, parttable},
		{s31XIPAppOff, appImg},
	} {
		data, err := os.ReadFile(place.src)
		if err != nil {
			if os.IsNotExist(err) && place.off != s31XIPAppOff {
				t.Skipf("missing S31 XIP image component %s (see cl/testdata/s31-xip/README.md)", place.src)
			}
			t.Fatalf("read %s: %v", place.src, err)
		}
		if place.off+len(data) > len(flash) {
			t.Fatalf("%s overflows the 4 MiB flash image", place.src)
		}
		copy(flash[place.off:], data)
	}
	if err := os.WriteFile(imgPath, flash, 0o644); err != nil {
		t.Fatal(err)
	}
}

// runS31XIPImage boots the merged flash under esp-emu. The XIP application
// drives USB-Serial/JTAG outside the ROM console selector, so the console
// must be pinned to usb-jtag. A clean baremetal exit shows up as the
// semihost EBREAK with the PC inside the flash window; a crash would print
// a Guru Meditation dump instead. Returns the raw emulator output.
func runS31XIPImage(t *testing.T, emu, imgPath, exitOn string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, emu,
		"--chip", "esp32s31", "--firmware", imgPath,
		"--timeout", "15s", "--console", "usb-jtag")
	if exitOn != "" {
		cmd.Args = append(cmd.Args, "--exit-on", exitOn)
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		t.Fatalf("esp-emu failed: %v\n%s", err, espOutputTail(buf.String()))
	}
	out := buf.String()
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "fatal error" || strings.HasPrefix(line, "fatal error:") || strings.HasPrefix(line, "panic:") {
			t.Fatalf("emulator runtime failure: %s\n%s", line, espOutputTail(out))
		}
	}
	if !strings.Contains(out, "Loaded app from partition") {
		t.Fatalf("bootloader did not load the app\n%s", espOutputTail(out))
	}
	// The EBREAK line only exists on emulator releases that still terminate
	// the emulation on the exit EBREAK; an --exit-on run ends before any
	// EBREAK happens.
	if exitOn == "" && !strings.Contains(out, "EBREAK at PC=0x4") {
		t.Fatalf("application did not exit cleanly through the semihost EBREAK\n%s", espOutputTail(out))
	}
	return out
}

// TestS31ReflectSmoke runs the reflect fixtures the S31 baremetal target must
// execute under esp-emu, then asserts the linked image keeps the SRAM-only
// layout legal and the fence.i cache-sync wrapper actually linked. The C3
// embed suite covers the remaining embedded targets.
func TestS31ReflectSmoke(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}

	reflectElf := buildESPEmuELF(t, esp32s31BasicTarget, "./_testgo/reflect", t.TempDir())
	assertESPRAMLayout(t, esp32s31BasicTarget, reflectElf)
	assertS31CacheSyncWrap(t, reflectElf)
	runESPEmuImage(t, emu, esp32s31BasicTarget, reflectElf, []string{
		"call.slice 9 6", "call.func", "101", "call.closure", "201", "call.method", "202", "reflect ok",
	})

	for _, tc := range []struct {
		pkg    string
		want   []string
		golden bool
	}{
		{pkg: "./_testgo/reflectmkfn", want: []string{"reflectmkfn ok"}},
		{pkg: "./_testrt/reflectclosureenv", want: []string{"ok"}},
		{pkg: "./_testrt/ptrtothislazy", want: []string{"ok"}},
		// The time and starvation fixtures exercise the cycle-clock paths end
		// to end: scheduler parking, deadline wake, goroutine round trips and
		// the handoff yield. They compare the full golden like
		// TestS31XIPFmtConsole, which turns wake and release order into a
		// hard assertion instead of a marker scan. The timer fixtures add the
		// callback timer list on top of the sleeper list: deadline-ordered
		// delivery, refire, reset and the goroutine-context callback.
		{pkg: "./_testgo/timesleep", golden: true},
		{pkg: "./_testgo/sleepgoroutine", golden: true},
		{pkg: "./_testgo/timerafter", golden: true},
		{pkg: "./_testgo/timertick", golden: true},
		{pkg: "./_testgo/timerfunc", golden: true},
		// The time_* fixtures pin the user-visible timer semantics: deadline
		// order with select's default arm (time_after), ticker stop (time_tick),
		// NewTimer Stop/Reset return values and delivery (time_stop), and the
		// collector's reachability of objects held only through the pending
		// timer record (time_gckeep).
		{pkg: "./_testgo/time_after", golden: true},
		{pkg: "./_testgo/time_tick", golden: true},
		{pkg: "./_testgo/time_stop", golden: true},
		{pkg: "./_testgo/time_gckeep", golden: true},
		// time_wall pins the settable wall clock: SetWallTime re-anchors the
		// RTC-less wall domain while time.Since and sleep lengths stay on the
		// monotonic cycle domain. Its assertions are backend-agnostic relations
		// (field ranges, wall advance, Since isolation), so the golden would
		// be reusable on hosted too, where SetWallTime is a documented no-op
		// in front of the real OS clock. Hosted does not run this fixture
		// today (see the ignore list in compile_test.go).
		{pkg: "./_testgo/time_wall", golden: true},
		{pkg: "./_testgo/mutexstarve", golden: true},
		// lockcore pins the runtime.LockCore contract on the RV32 baremetal
		// targets: single-hart scheduler, every id trivially succeeds (the
		// esp32s31-idf FreeRTOS pin has its own demo, _demo/esp-idf-lockcore).
		{pkg: "./_testgo/lockcore", golden: true},
		// Too close to the C3 IRAM ceiling to keep running there once the
		// vendored memmove/division shims landed; the 512 KiB S31 SRAM has
		// room, so the Value.Convert coverage stays on a baremetal target.
		// The fixture is assert-based (panics on any mismatch); the trailing
		// println marks a full pass and doubles as the --exit-on key.
		{pkg: "./_testgo/reflectconv", want: []string{"reflectconv ok"}},
	} {
		t.Run(filepath.Base(tc.pkg), func(t *testing.T) {
			elfPath := buildESPEmuELF(t, esp32s31BasicTarget, tc.pkg, t.TempDir())
			if tc.golden {
				runESPEmuGolden(t, emu, esp32s31BasicTarget, elfPath, filepath.Join(tc.pkg, "expect.txt"))
				return
			}
			runESPEmuImage(t, emu, esp32s31BasicTarget, elfPath, tc.want)
		})
	}
}

// runESPEmuGolden boots the ELF under esp-emu and compares the filtered app
// output with the named expect.txt, the full-golden flow of
// TestS31XIPFmtConsole applied to the SRAM target.
func runESPEmuGolden(t *testing.T, emu string, tgt espEmuTarget, elfPath, golden string) {
	t.Helper()
	_, expected, err := cltest.ReadGolden(golden)
	if err != nil {
		t.Fatal("ReadGolden failed:", err)
	}
	raw := runEspEmuFirmware(t, emu, tgt, elfPath, goldenExitKey(string(expected)))
	filtered := filterEspEmuOutput(cltest.FilterEmulatorOutput(raw))
	if test.Diff(t, filepath.Join(filepath.Dir(golden), "expect.txt.new"),
		normalizeGoldenOutput(filtered), normalizeGoldenOutput(string(expected))) {
		t.Fatal("unexpected output")
	}
}

// goldenExitKey returns the last non-empty line of a fixture golden: the
// string handed to esp-emu --exit-on so the emulator ends the run as soon
// as the fixture's final expected line reached the UART.
func goldenExitKey(expected string) string {
	expected = strings.ReplaceAll(expected, "\r\n", "\n")
	lines := strings.Split(expected, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// findEspEmu locates the emulator binary; ESP_EMU overrides the PATH lookup.
func findEspEmu() (string, bool) {
	if p := os.Getenv("ESP_EMU"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, true
		}
	}
	p, err := exec.LookPath("esp-emu")
	return p, err == nil
}

// buildESPEmuELF builds pkg for an esp-emu target. Target builds default to
// no embedded function-info tables, which keeps the SRAM-only images inside
// the S31 budget.
func buildESPEmuELF(t *testing.T, tgt espEmuTarget, pkg, dir string) string {
	return buildTargetELF(t, tgt.target, pkg, dir)
}

// buildS31ELFWithTarget builds pkg for the named esp32s31 target.
func buildS31ELFWithTarget(t *testing.T, target, pkg, dir string) string {
	return buildTargetELF(t, target, pkg, dir)
}

func buildTargetELF(t *testing.T, target, pkg, dir string) string {
	t.Helper()
	elfPath := filepath.Join(dir, "app.elf")
	conf := build.NewDefaultConf(build.ModeBuild)
	conf.Target = target
	conf.OutFile = elfPath
	if _, err := build.Do([]string{pkg}, conf); err != nil {
		t.Fatalf("build %s failed: %v", pkg, err)
	}
	return elfPath
}

type espSegment struct {
	addr uint32
	data []byte
}

// parseESPImage returns the entry point, the flashable segments and every
// allocated section range of the linked ELF.
func parseESPImage(t *testing.T, elfPath string) (uint32, []espSegment, [][2]uint64) {
	t.Helper()
	f, err := elf.Open(elfPath)
	if err != nil {
		t.Fatalf("open %s: %v", elfPath, err)
	}
	defer f.Close()
	var segs []espSegment
	var ranges [][2]uint64
	for _, s := range f.Sections {
		if s.Size == 0 || s.Flags&elf.SHF_ALLOC == 0 {
			continue
		}
		ranges = append(ranges, [2]uint64{s.Addr, s.Addr + s.Size})
		switch s.Type {
		case elf.SHT_PROGBITS, elf.SHT_INIT_ARRAY, elf.SHT_PREINIT_ARRAY, elf.SHT_FINI_ARRAY:
		default:
			// NOBITS sections occupy RAM but are not flashed.
			continue
		}
		data, err := s.Data()
		if err != nil {
			t.Fatalf("read section %s: %v", s.Name, err)
		}
		for len(data)%4 != 0 {
			data = append(data, 0)
		}
		segs = append(segs, espSegment{addr: uint32(s.Addr), data: data})
	}
	slices.SortFunc(segs, func(a, b espSegment) int { return cmp.Compare(a.addr, b.addr) })
	return uint32(f.Entry), segs, ranges
}

// assertESPRAMLayout verifies that the whole allocated footprint stays
// inside the target's physical RAM windows without section overlaps and that
// the heap markers are consistent with the linker script.
func assertESPRAMLayout(t *testing.T, tgt espEmuTarget, elfPath string) {
	t.Helper()
	_, _, ranges := parseESPImage(t, elfPath)
	slices.SortFunc(ranges, func(a, b [2]uint64) int { return cmp.Compare(a[0], b[0]) })
	inWindow := func(addr uint64) ([2]uint64, bool) {
		for _, w := range tgt.ramWindows {
			if addr >= w[0] && addr < w[1] {
				return w, true
			}
		}
		return [2]uint64{}, false
	}
	for i, r := range ranges {
		_, startOK := inWindow(r[0])
		_, endOK := inWindow(r[1] - 1)
		if !startOK || !endOK {
			t.Fatalf("section [%#x, %#x) escapes the %s RAM windows", r[0], r[1], tgt.target)
		}
		if i > 0 && r[0] < ranges[i-1][1] {
			t.Fatalf("section [%#x, %#x) overlaps a section ending at %#x", r[0], r[1], ranges[i-1][1])
		}
	}

	f, err := elf.Open(elfPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	symsyms, err := f.Symbols()
	if err != nil {
		t.Fatal(err)
	}
	syms := make(map[string]uint64)
	for _, s := range symsyms {
		syms[s.Name] = s.Value
	}
	heapStart, okStart := syms["_heapStart"]
	heapEnd, okEnd := syms["_heapEnd"]
	if !okStart || !okEnd || heapStart >= heapEnd {
		t.Fatalf("heap markers inconsistent: _heapStart=%#x(%v) _heapEnd=%#x(%v)",
			heapStart, okStart, heapEnd, okEnd)
	}
	heapWindow, ok := inWindow(heapStart)
	if !ok || heapEnd > heapWindow[1] {
		t.Fatalf("heap [%#x, %#x) escapes the %s RAM windows", heapStart, heapEnd, tgt.target)
	}
	if stack, ok := syms["__stack"]; ok {
		if _, inside := inWindow(stack); !inside {
			t.Fatalf("__stack=%#x escapes the %s RAM windows", stack, tgt.target)
		}
	}
}

// assertS31CacheSyncWrap verifies the linked __wrap___clear_cache is the
// fence.i stub rather than the compiler-rt baremetal abort, so dynamically
// generated code stays instruction-cache coherent.
func assertS31CacheSyncWrap(t *testing.T, elfPath string) {
	t.Helper()
	f, err := elf.Open(elfPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	syms, err := f.Symbols()
	if err != nil {
		t.Fatal(err)
	}
	var wrapAddr uint64
	for _, s := range syms {
		if s.Name == "__wrap___clear_cache" {
			wrapAddr = s.Value
		}
	}
	if wrapAddr == 0 {
		t.Fatal("__wrap___clear_cache is not linked; the cache-sync wrapper is missing")
	}
	for _, s := range f.Sections {
		if s.Type != elf.SHT_PROGBITS || wrapAddr < s.Addr || wrapAddr >= s.Addr+s.Size {
			continue
		}
		data, err := s.Data()
		if err != nil {
			t.Fatal(err)
		}
		code := data[wrapAddr-s.Addr:]
		if !bytes.HasPrefix(code, []byte{0x0f, 0x10, 0x00, 0x00}) {
			t.Fatalf("__wrap___clear_cache does not start with fence.i: % x", code[:min(8, len(code))])
		}
		return
	}
	t.Fatal("__wrap___clear_cache is outside any PROGBITS section")
}

// TestTinygogcAllocatorWrapSet pins the baremetal collector's C allocation
// wrap set. llgo rewrites the Go-side references to malloc, calloc, realloc
// and free into __wrap_* calls only for the names gc_link.go declares, so a
// deallocator missing from the set splits an allocation pair across two
// allocators: the buffer comes from the collector's heap and the release goes
// to the platform's. On ESP-IDF the platform free then reads collector memory
// as TLSF block metadata and aborts the chip (assert failed: block_next
// (!block_is_last)); time.After inside a select was the first shape to reach
// it, because the select state and chanWaiter records are the only
// c.Malloc/c.Free pair in the runtime. The declared set and the exported
// wrappers must therefore match exactly, and the set must keep free beside
// the allocators.
func TestTinygogcAllocatorWrapSet(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(env.LLGoRuntimeDir(), "internal", "runtime", "tinygogc", "gc_link.go"))
	if err != nil {
		t.Fatal(err)
	}
	wrapped := func(pattern string) []string {
		var names []string
		for _, m := range regexp.MustCompile(pattern).FindAllStringSubmatch(string(data), -1) {
			names = append(names, m[1])
		}
		slices.Sort(names)
		return names
	}
	declared := wrapped(`--wrap=([A-Za-z_][A-Za-z0-9_]*)`)
	exported := wrapped(`(?m)^//export __wrap_([A-Za-z0-9_]+)$`)
	if !slices.Equal(declared, exported) {
		t.Fatalf("gc_link.go declares --wrap names %v but exports wrappers %v; a name in one set and not the other keeps binding the platform symbol on that side", declared, exported)
	}
	for _, alloc := range []string{"malloc", "calloc", "realloc"} {
		if slices.Contains(declared, alloc) && !slices.Contains(declared, "free") {
			t.Fatalf("gc_link.go wraps %s but not free: a buffer allocated in the collector heap is then released by the platform allocator (declared: %v)", alloc, declared)
		}
	}
}

// buildESPEmuFlashImage writes the ESP image format esp-emu loads: a v1
// image with the target's chip id and an appended SHA-256, merged into a
// 4 MiB flash dump at the target's boot offset.
func buildESPEmuFlashImage(t *testing.T, tgt espEmuTarget, elfPath, imgPath string) {
	t.Helper()
	if tgt.emuArg == "esp32s3" {
		// The esp32s3 layout places the flash-mapped IROM/DROM sections at
		// 64 KiB MMU page offsets and patches their page addresses into the
		// RAM image; the firmware converter builds that image and pads it
		// to the 4 MiB flash dump the emulator loads.
		if err := firmware.ConvertFormats("esp32s3", "", map[string]string{
			"out": elfPath,
			"img": imgPath,
		}); err != nil {
			t.Fatalf("esp32s3 image generation failed: %v", err)
		}
		return
	}
	entry, segs, _ := parseESPImage(t, elfPath)
	csum := byte(0xEF)
	for _, sg := range segs {
		for _, b := range sg.data {
			csum ^= b
		}
	}
	var img bytes.Buffer
	hdr := []byte{0xE9, byte(len(segs)), 2, 0x1F}
	hdr = binary.LittleEndian.AppendUint32(hdr, entry)
	hdr = append(hdr, 0xEE, 0, 0, 0)
	hdr = binary.LittleEndian.AppendUint16(hdr, tgt.imageID)
	hdr = append(hdr, 0)
	hdr = append(hdr, make([]byte, 8)...)
	hdr = append(hdr, 1)
	img.Write(hdr)
	for _, sg := range segs {
		img.Write(binary.LittleEndian.AppendUint32(nil, sg.addr))
		img.Write(binary.LittleEndian.AppendUint32(nil, uint32(len(sg.data))))
		img.Write(sg.data)
	}
	for img.Len()%16 != 15 {
		img.WriteByte(0)
	}
	img.WriteByte(csum)
	sum := sha256.Sum256(img.Bytes())
	img.Write(sum[:])

	flash := make([]byte, 4*1024*1024)
	copy(flash[tgt.flashOff:], img.Bytes())
	if err := os.WriteFile(imgPath, flash, 0o644); err != nil {
		t.Fatal(err)
	}
}

// runEspEmuFirmware images the ELF and boots it under esp-emu. It rejects
// the baremetal runtime's fatal/panic output in the raw stream and returns
// the unfiltered output for the caller's assertions. A non-empty exitOn is
// handed to --exit-on: esp-emu 1.4.0 stopped terminating the emulation on
// the firmware's semihosting exit EBREAK (GH #85) and raises it as a guest
// exception instead, so the run ends through the last line the fixture
// expects; 1.2.0 exits through the flag the same way.
func runEspEmuFirmware(t *testing.T, emu string, tgt espEmuTarget, elfPath, exitOn string) string {
	t.Helper()
	imgPath := filepath.Join(t.TempDir(), "flash.bin")
	buildESPEmuFlashImage(t, tgt, elfPath, imgPath)

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, emu, "--chip", tgt.emuArg, "--firmware", imgPath, "--timeout", "15s")
	if exitOn != "" {
		cmd.Args = append(cmd.Args, "--exit-on", exitOn)
	}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		t.Fatalf("esp-emu failed: %v\n%s", err, espOutputTail(buf.String()))
	}
	// Emulators can exit successfully after a runtime trap, so the unfiltered
	// output is checked before any filter can discard diagnostics. Unlike the
	// shared harness, which scans only run-only goldens, this scans every
	// runnable fixture on purpose: esp-emu reports no distinguishable process
	// exit for guest traps, and a fixture whose expected lines happen to
	// precede a fatal error would otherwise compare clean.
	for line := range strings.SplitSeq(buf.String(), "\n") {
		line = strings.TrimSpace(line)
		if line == "fatal error" || strings.HasPrefix(line, "fatal error:") || strings.HasPrefix(line, "panic:") {
			t.Fatalf("emulator runtime failure: %s\n%s", line, espOutputTail(buf.String()))
		}
	}
	return buf.String()
}

// runESPEmuImage boots the ELF under esp-emu and requires the wanted
// markers in the filtered output.
func runESPEmuImage(t *testing.T, emu string, tgt espEmuTarget, elfPath string, want []string) {
	t.Helper()
	// The last marker doubles as the --exit-on key. esp-emu matches a single
	// UART line against the needle, so the key must be the fixture's own
	// final line and must not also occur in the boot banner: a short numeric
	// marker like "202" matches the ROM's "esp32s31-20251218" build line and
	// would end the run during boot. Marker lists therefore end in a
	// distinctive terminal line; suites whose last line cannot be safe stay
	// timeout-ended, where the containment assertions are unaffected by the
	// fault report a non-EBREAK-terminating emulator appends after the
	// guest's exit.
	exitOn := ""
	if len(want) > 0 {
		exitOn = want[len(want)-1]
	}
	filtered := cltest.FilterEmulatorOutput(runEspEmuFirmware(t, emu, tgt, elfPath, exitOn))
	for _, w := range want {
		if !strings.Contains(filtered, w) {
			t.Fatalf("missing output marker %q\n%s", w, espOutputTail(filtered))
		}
	}
}

// espEmuLogLine matches the emulator's own log lines. esp-emu reports the
// semihost exit after the guest output while QEMU stays silent, so suite
// comparisons must not see them.
var espEmuLogLine = regexp.MustCompile(`^\[(INFO|WARN|ERROR|DEBUG|TRACE)(\s|])`)

// filterEspEmuOutput strips esp-emu's log lines from filtered app output.
func filterEspEmuOutput(output string) string {
	var kept []string
	for line := range strings.SplitSeq(output, "\n") {
		if !espEmuLogLine.MatchString(line) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

func TestFilterEspEmuOutput(t *testing.T) {
	input := strings.Join([]string{
		"[INFO  cli::run] Starting emulation (chip=esp32s31)",
		"[WARN] no host console attached",
		"[ERROR machine] simulated bus fault",
		"hello from app",
		"ESP-ROM:esp32s31-20251218",
		"",
	}, "\n")
	want := strings.Join([]string{
		"hello from app",
		"ESP-ROM:esp32s31-20251218",
		"",
	}, "\n")
	if got := filterEspEmuOutput(input); got != want {
		t.Fatalf("filterEspEmuOutput() = %q, want %q", got, want)
	}
}

func espOutputTail(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > 20 {
		lines = lines[len(lines)-20:]
	}
	return strings.Join(lines, "\n")
}

// requireEspBlobFiles skips a link test when the closed-source ESP-IDF
// archives it links have not been extracted into pkg/esp/internal/blobs
// (they are gitignored and produced by the blob scripts).
func requireEspBlobFiles(t *testing.T, relPaths ...string) {
	t.Helper()
	root := env.LLGoROOT()
	for _, rel := range relPaths {
		if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
			t.Skipf("ESP-IDF blob archive %s is not extracted", rel)
		}
	}
}

// TestS31BTOnlyLink builds a program that imports only pkg/esp/bt for the
// S31 flash profile. A BT-only link must resolve every symbol the bluedroid
// glue references from its own archives; pulling in a WiFi-only hook here is
// a link failure, the shape of the cnx_*_timeout / llgo_pp_inst_fill
// regression that host tests cannot see. The IDF v6.1.1 archives carry the
// single-float ABI, so the flash profile is the hard-float esp32s31-f-flash.
func TestS31BTOnlyLink(t *testing.T) {
	requireEmbedTest(t)
	requireEspBlobFiles(t,
		"pkg/esp/internal/blobs/esp32s31/_lib/libbluedroid_btdm.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libidf_heap.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libidf_log.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libidf_libc.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libidf_soc.a",
	)
	buildTargetELF(t, "esp32s31-f-flash", "./testdata/esp-link/bt", t.TempDir())
}

// TestS31WifiLink links the WiFi + ESP-NOW radio stack on the S31 flash
// profile: the S31 radio wrappers, the IDF net80211/pp/core/espnow archives
// and the bluedroid OSAL they share.
func TestS31WifiLink(t *testing.T) {
	requireEmbedTest(t)
	requireEspBlobFiles(t,
		"pkg/esp/internal/blobs/esp32s31/_lib/libnet80211.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libpp.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libcore.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libespnow.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libwpa_supplicant.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libregulatory.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libidf_heap.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libidf_log.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libidf_libc.a",
		"pkg/esp/internal/blobs/esp32s31/_lib/libidf_soc.a",
	)
	buildTargetELF(t, "esp32s31-f-flash", "./testdata/esp-link/wifi-espnow", t.TempDir())
}

// TestC3WifiLink links the ESP32-C3 WiFi stack with the lwIP backend, the C3
// radio wrappers and the IDF v6.1.1 C3 archives.
func TestC3WifiLink(t *testing.T) {
	requireEmbedTest(t)
	requireEspBlobFiles(t,
		"pkg/esp/internal/blobs/esp32c3/_lib/libcore.a",
		"pkg/esp/internal/blobs/esp32c3/_lib/libespnow.a",
		"pkg/esp/internal/blobs/esp32c3/_lib/libmesh.a",
		"pkg/esp/internal/blobs/esp32c3/_lib/libnet80211.a",
		"pkg/esp/internal/blobs/esp32c3/_lib/libpp.a",
		"pkg/esp/internal/blobs/esp32c3/_lib/libsmartconfig.a",
		"pkg/esp/internal/blobs/esp32c3/_lib/libwapi.a",
		"pkg/esp/internal/blobs/esp32c3/_lib/libphy.a",
		"pkg/esp/internal/blobs/esp32c3/_lib/libcoexist.a",
		"pkg/esp/internal/blobs/esp32c3/_lib/libwpa_supplicant.a",
		"pkg/esp/internal/blobs/esp32c3/_lib/libregulatory.a",
	)
	buildTargetELF(t, "esp32c3-flash", "./testdata/esp-link/c3-wifi", t.TempDir())
}

// esp32s31ConsoleTarget is the full esp32s31 profile: its device C sends the
// Go console to the USB-Serial/JTAG console, which is what the demo goldens
// capture.
var esp32s31ConsoleTarget = espEmuTarget{
	target:     "esp32s31",
	emuArg:     "esp32s31",
	imageID:    0x0020,
	flashOff:   0x2000,
	ramWindows: [][2]uint64{{0x2f000000, 0x2f080000}},
}

// buildDemoELF builds a _demo program in its own module directory. The
// caller must pass an absolute demoDir so paths resolved before the chdir
// stay valid afterwards.
func buildDemoELF(t *testing.T, target, demoDir string) string {
	t.Helper()
	elfPath := filepath.Join(t.TempDir(), "app.elf")
	conf := build.NewDefaultConf(build.ModeBuild)
	conf.Target = target
	conf.OutFile = elfPath
	t.Chdir(demoDir)
	if _, err := build.Do([]string{"."}, conf); err != nil {
		t.Fatalf("build %s failed: %v", demoDir, err)
	}
	return elfPath
}

// filterEspEmuDemoOutput keeps the marker-bounded application window,
// stripping CRLF line endings, emulator log lines and the non-golden
// bm-bench measurement lines, matching the README comparison pipeline.
func filterEspEmuDemoOutput(raw, start, end string) string {
	var kept []string
	inWindow := false
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, start) {
			inWindow = true
		}
		if !inWindow {
			continue
		}
		if !espEmuLogLine.MatchString(line) && !strings.HasPrefix(line, "bm-bench") {
			kept = append(kept, line)
		}
		if strings.HasPrefix(line, end) {
			break
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, "\n") + "\n"
}

// runEspEmuDemoGolden boots a full esp32s31 demo image on the USB-Serial/JTAG
// console and compares the marker-bounded output with its golden file.
func runEspEmuDemoGolden(t *testing.T, emu string, tgt espEmuTarget, elfPath, goldenPath, start, end string) {
	t.Helper()
	_, expected, err := cltest.ReadGolden(goldenPath)
	if err != nil {
		t.Fatal("ReadGolden failed:", err)
	}
	imgPath := filepath.Join(t.TempDir(), "flash.bin")
	buildESPEmuFlashImage(t, tgt, elfPath, imgPath)

	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	console := tgt.console
	if console == "" {
		console = "usb-jtag"
	}
	cmd := exec.CommandContext(ctx, emu,
		"--chip", tgt.emuArg, "--firmware", imgPath,
		"--console", console, "--timeout", "90s",
		"--exit-on", end)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		t.Fatalf("esp-emu failed: %v\n%s", err, espOutputTail(buf.String()))
	}
	raw := buf.String()
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "fatal error" || strings.HasPrefix(line, "fatal error:") || strings.HasPrefix(line, "panic:") {
			t.Fatalf("emulator runtime failure: %s\n%s", line, espOutputTail(raw))
		}
	}
	filtered := filterEspEmuDemoOutput(raw, start, end)
	if test.Diff(t, goldenPath+".new", normalizeGoldenOutput(filtered), normalizeGoldenOutput(string(expected))) {
		t.Fatal("unexpected output")
	}
}

// TestS31PeriphGolden runs _demo/esp-baremetal-periph under esp-emu and pins
// the gpio/i2c/spi/uart/adc/i2s/touch/temp register sequence and the model's
// deterministic answers against its golden file.
func TestS31PeriphGolden(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}
	demoDir, err := filepath.Abs(filepath.Join("..", "_demo", "esp-baremetal-periph"))
	if err != nil {
		t.Fatal(err)
	}
	goldenPath := filepath.Join(demoDir, "golden", "esp32s31.txt")
	elfPath := buildDemoELF(t, "esp32s31", demoDir)
	runEspEmuDemoGolden(t, emu, esp32s31ConsoleTarget, elfPath, goldenPath,
		"esp-baremetal-periph:", "esp-baremetal-periph: done")
}

// TestS31InitSmokeGolden runs _demo/esp-init-smoke under esp-emu and pins the
// package-init and var-init shape checks against its golden file.
func TestS31InitSmokeGolden(t *testing.T) {
	requireEmbedTest(t)
	emu, ok := findEspEmu()
	if !ok {
		t.Skip("esp-emu is not available; set ESP_EMU to the emulator path")
	}
	demoDir, err := filepath.Abs(filepath.Join("..", "_demo", "esp-init-smoke"))
	if err != nil {
		t.Fatal(err)
	}
	goldenPath := filepath.Join(demoDir, "golden", "esp32s31.txt")
	elfPath := buildDemoELF(t, "esp32s31", demoDir)
	runEspEmuDemoGolden(t, emu, esp32s31ConsoleTarget, elfPath, goldenPath,
		"esp-init-smoke:", "smoke done")
}
