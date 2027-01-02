// Package ccov measures line coverage of the repository's own C sources with
// clang's source-based coverage (llvm-cov).
//
// The Go coverage gate (`go test -cover ./pkg/esp/...`) only counts Go
// statements. This package is the C counterpart: host harnesses in src/
// include the C file they measure, stub the hardware side and are built with
// -fprofile-instr-generate -fcoverage-mapping; llvm-cov then reports line
// coverage of each measured file.
//
// A harness only measures the host-compilable slice of its target: an
// `#if defined(__riscv)` branch that the host preprocessor removes has no
// line entries in the coverage map. Owned C files without a host-compilable
// path (register drivers against fixed SoC addresses, startup and board glue)
// are listed in cExcluded with the reason; TestCScope requires every owned C
// file to be either a harness target or documented there, so a new C file
// cannot silently skip the gate.
//
// Set ESP_SKIP_C_COV=1 to skip the harnesses (the check script runs the
// package test sweeps that way and runs the C gate once explicitly).
// Set ESP_REQUIRE_C_COV=1 to fail instead of skip when no clang/llvm-cov
// toolchain is found.
package ccov

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// cHarness describes one host C coverage harness in src/<name>.c.
type cHarness struct {
	name    string   // harness source is src/<name>.c
	min     float64  // minimum line coverage for every target
	targets []string // repo-relative paths of the C files the harness exercises
	flags   []string // extra clang flags for this harness
}

// cExcluded lists owned C files that are intentionally outside the host
// coverage gate, with the reason.
type cExclusion struct {
	path   string
	reason string
}

var cHarnesses = []cHarness{
	{
		name:    "arena_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/arena.c"},
		flags:   []string{"-DESPRADIO_HOST_TEST"},
	},
	{
		name:    "esp_timer_shim_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/esp_timer_shim.c"},
		flags:   []string{"-DESPRADIO_HOST_TEST", "-Ihost_inc"},
	},
	{
		name:    "lib_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/lib.c"},
		flags:   []string{"-DESPRADIO_HOST_TEST"},
	},
	{
		name:    "netif_pure_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/_pure/netif_pure.c"},
		flags:   []string{"-DESPRADIO_HOST_TEST"},
	},
	{
		name:    "osi_pure_test",
		min:     90,
		targets: []string{"pkg/esp/internal/radio/_pure/osi_pure.c"},
		flags:   []string{"-DESPRADIO_HOST_TEST"},
	},
	{
		// Host build of mmio.c: the four volatile 32-bit accessors and the
		// weak-clock fallback of llgo_mmio_cycles (the Xtensa/RISC-V CSR
		// branches are preprocessed out on the host).
		name:    "mmio_test",
		min:     90,
		targets: []string{"pkg/esp/internal/mmio/mmio.c"},
		// HAVE_CYCLE installs a strong llgoRiscv32Cycle so the host build of
		// llgo_mmio_cycles links: an undefined weak function declaration is
		// a hard link error on Mach-O, unlike ELF.
		flags: []string{"-DHAVE_CYCLE"},
	},
	{
		// Host console forwarding plus scripted SYSTIMER MMIO snapshots.
		name:    "esp32c3_emu_test",
		min:     90,
		targets: []string{"targets/device/esp/esp32c3-emu.c"},
	},
}

var cExcluded = []cExclusion{
	{path: "pkg/esp/internal/radio/c3_hal.c", reason: "C3 Wi-Fi clock, interrupt threshold and scan glue; requires SoC MMIO and vendor archives"},
	{path: "pkg/esp/internal/radio/c3_isr_base.c", reason: "C3 interrupt matrix routing through ROM and MMIO"},
	{path: "pkg/esp/internal/radio/c3_phy_adapter.c", reason: "C3 PHY calibration and modem clock setup through ROM, MMIO and vendor archives"},
	{path: "pkg/esp/internal/radio/c3_trap.c", reason: "C3 RISC-V trap entry and fixed-address interrupt register handling"},
	{path: "pkg/esp/internal/radio/isr.c", reason: "C3 hardware ISR dispatch and publication using RISC-V fences"},
	{path: "pkg/esp/internal/radio/netif.c", reason: "ROM pointer restoration and vendor callbacks; host-tested RX/TX logic is in netif_pure.c"},
	{path: "pkg/esp/internal/radio/osi.c", reason: "Vendor OSI table and SoC callbacks; host-tested queue and event logic is in osi_pure.c"},
	{path: "pkg/esp/internal/radio/radio.c", reason: "C3 Wi-Fi hardware bring-up and vendor PHY/Wi-Fi calls"},
	{path: "pkg/esp/internal/radio/entropy_c3.c", reason: "C3 hardware entropy: SAR ADC RNG window and RNG_DATA register pacing on fixed SoC MMIO/analog-I2C addresses; no host path"},
	{path: "pkg/esp/internal/vendortask/task_c3.c", reason: "RV32 context switch (naked assembly) and fixed-address C3 fiber stack pool allocation; depends on the RV32 ABI/stack layout, no host path"},
	{path: "pkg/esp/tls/tls_baremetal.c", reason: "mbedTLS 4.1.1 adapter over pkg/esp/lwip sockets and the C3 radio entropy provider; requires the prebuilt RV32/RV32F/Xtensa mbedTLS archives and bare-metal SoC glue, no host path"},
	{
		path:   "pkg/esp/chipinfo/chipinfo_esp32c3.c",
		reason: "bare-metal SPI flash RDID sequence on fixed SoC MMIO addresses, RISC-V CSR interrupt masking and ROM cache calls; no host path",
	},
	{
		path:   "pkg/esp/chipinfo/chipinfo_esp32s3.c",
		reason: "bare-metal SPI flash RDID sequence on fixed SoC MMIO addresses and ROM cache calls; no host path",
	},
	{
		path:   "pkg/esp/chipinfo/chipinfo_esp32s31.c",
		reason: "bare-metal SPI flash RDID sequence on fixed SoC MMIO addresses and ROM cache calls; no host path",
	},
	{
		path:   "targets/device/esp/esp32c3.c",
		reason: "board bring-up: startup clock/PLL, USB-Serial/JTAG console, watchdog and trap glue on fixed SoC MMIO addresses",
	},
	{
		path:   "targets/device/esp/esp32c3-flash.c",
		reason: "flash-boot (XIP) SYSTIMER clock: register polling on fixed SoC MMIO addresses",
	},
	{
		path:   "targets/device/esp/esp32c3-flash-appdesc.c",
		reason: "const esp_app_desc_t data (no executable code); the linker script places it at image offset 0x20",
	},
	{
		path:   "targets/device/esp/esp32s3.c",
		reason: "board bring-up: startup, USB-Serial/JTAG console, watchdog and trap glue on fixed SoC MMIO addresses",
	},
	{
		path:   "targets/device/esp/esp32s3-psram.c",
		reason: "PSRAM bring-up and cache configuration on fixed SoC MMIO addresses",
	},
	{
		path:   "targets/device/esp/esp32s31.c",
		reason: "board bring-up: startup, USB-Serial/JTAG console, watchdog and trap glue on fixed SoC MMIO addresses",
	},
	{
		path:   "targets/device/esp/esp32s31-f.c",
		reason: "FPU enable (mstatus.FS) in C constructors: RISC-V CSR access, no host path",
	},
	{
		path:   "targets/device/esp/esp32s31-flash-appdesc.c",
		reason: "const esp_app_desc_t data (no executable code); the linker script places it at image offset 0x20",
	},
	{
		path:   "targets/device/esp/esp32s31-psram.c",
		reason: "PSRAM bring-up and cache configuration on fixed SoC MMIO addresses",
	},
	{
		path:   "pkg/esp/core1/core1_esp32s31.c",
		reason: "core-1 entry asm, static stack and CLIC trap vector on fixed SoC addresses; the runner loop calls exported Go (llgoCore1Main), no host path",
	},
	{
		path:   "pkg/esp/core1/core1_esp32s3.c",
		reason: "core-1 entry asm, static stack, IPI vector and windowed-ABI setup on fixed SoC addresses; the runner loop calls exported Go, no host path",
	},
	{
		path:   "pkg/esp/pm/pm_s3.c",
		reason: "ROM ets_update_cpu_frequency call at a fixed Xtensa ROM address; no host path",
	},
	{
		path:   "pkg/esp/pm/pm_s31.c",
		reason: "ROM ets_update_cpu_frequency call at a fixed RISC-V ROM address; no host path",
	},
	{
		path:   "pkg/esp/pm/pm_c3.c",
		reason: "C3 ROM ets_update_cpu_frequency call at a fixed RISC-V ROM address (0x40000588); no host path",
	},
	{
		path:   "pkg/esp/sleep/sleep_s3.c",
		reason: "S3 light-sleep clock switch: BBPLL setup, ROM regi2c writes and analog calibration on fixed SoC MMIO/ROM addresses; no host path",
	},
	{
		path:   "pkg/esp/sleep/sleep_c3.c",
		reason: "C3 light-sleep clock switch: XTAL park, BBPLL setup and ROM regi2c writes on fixed SoC MMIO/ROM addresses; no host path",
	},
	{
		path:   "pkg/esp/sleep/sleep_s31.c",
		reason: "S31 cache-safe PSRAM bus clock switch: IRAM naked entry, SRAM scratch stack, RISC-V CSR masking and ROM cache stub table calls on fixed SoC addresses; the divider/threshold logic is host-tested in sleep_mspi_test.go, no host path for the frozen-cache asm",
	},
	{
		path:   "pkg/esp/internal/flash/flash_esp32c3.c",
		reason: "IRAM-resident flash driver calling ROM spiflash/cache primitives at fixed addresses with RISC-V CSR interrupt masking; no host path",
	},
	{
		path:   "pkg/esp/internal/flash/flash_esp32s3.c",
		reason: "IRAM-resident flash driver calling ROM spiflash/cache primitives at fixed addresses; no host path",
	},
	{
		path:   "pkg/esp/internal/flash/flash_esp32s31.c",
		reason: "IRAM-resident flash driver calling ROM spiflash/cache primitives at fixed addresses with RISC-V CSR interrupt masking; no host path",
	},
	{
		path:   "pkg/esp/espnow/espnow_glue_esp32c3.c",
		reason: "C3/S31 ESP-NOW glue over the vendor libespnow.a stack and esp_wifi/esp_now headers; callbacks copy into a static SPSC ring and require radio/ROM linking, no host path",
	},
	{path: "pkg/esp/opus/opus_glue.c", reason: "Opus handle-table/glue over the prebuilt bare-metal fixed-point archive; requires a target codec archive and bare-metal allocation, no host path"},
	{path: "pkg/esp/wakenet/wn_glue.c", reason: "WakeNet engine glue over the prebuilt esp-sr archives; requires the target codec archives, flash model partition and S31 core1/PSRAM, no host path"},
	{path: "pkg/esp/internal/espsr/espsr_shims.c", reason: "Weak dev-runtime shims and _sbrk pool for the prebuilt esp-sr archives; target ABI/allocator only, no host path"},
	{path: "pkg/esp/internal/espsr/scripts/shim_heapcaps.c", reason: "Build-time heap_caps pool shim compiled into the prebuilt esp-sr archive; needs IDF/esp-dl headers and target ABI"},
	{path: "pkg/esp/internal/espsr/scripts/shim_s3.c", reason: "Build-time S3 IDF/FreeRTOS/C++ runtime shim compiled into the prebuilt esp-sr archive; target ABI only"},
	{path: "pkg/esp/internal/espsr/scripts/p4_wrap_stubs.c", reason: "Build-time esp32p4 PIE kernel wrap stubs compiled into the prebuilt esp-sr archive; target ABI only"},
	{path: "pkg/esp/internal/espsr/scripts/stubs_misc.c", reason: "Build-time misc dead-path and AES stubs compiled into the prebuilt esp-sr archive; target ABI only"},
	{path: "pkg/esp/lwip/altcp.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/altcp_alloc.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/altcp_tcp.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/api_lib.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/api_msg.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/def.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/dhcp.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/dhcps.c", reason: "lwIP SoftAP DHCP server over raw UDP PCB; exercised by C3 integration, no host harness"},
	{path: "pkg/esp/lwip/dns.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/err.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/etharp.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/ethernet.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/icmp.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/if_api.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/inet_chksum.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/init.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/ip.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/ip4.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/ip4_addr.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/ip4_frag.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/mem.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/memp.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/net_glue.c", reason: "lwIP socket ABI glue over the bare-metal stack; exercised by C3 integration, no host harness"},
	{path: "pkg/esp/lwip/netbuf.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/netdb.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/netif.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/netif_wifi.c", reason: "lwIP Wi-Fi netif/DHCP bridge over dev radio netif hooks; requires bare-metal Wi-Fi integration, no host harness"},
	{path: "pkg/esp/lwip/netifapi.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/pbuf.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/psram_heap.c", reason: "lwIP C3/S3 allocation pool/radio-arena adapter; depends on the bare-metal radio arena, PSRAM window and target memory layout, no host harness"},
	{path: "pkg/esp/lwip/sockets.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/stats.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/sys.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/sys_arch.c", reason: "lwIP OSAL adapter over dev radio OSAL; depends on stackful vendor task and bare-metal critical sections, no host harness"},
	{path: "pkg/esp/lwip/tcp.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/tcp_in.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/tcp_out.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/tcpip.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/timeouts.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/udp.c", reason: "vendored lwIP 2.2.0 source; requires bare-metal OSAL/SoC integration and is validated by C3 hardware/emulation, no host harness"},
	{path: "pkg/esp/lwip/wrap.c", reason: "lwIP init wrapper for the bare-metal stack; exercised by C3 integration, no host harness"},
}

type toolchain struct {
	clang    string
	profdata string
	cov      string
}

// findToolchain locates a clang and the llvm-profdata/llvm-cov tools matching
// it. It skips the test when no usable LLVM installation is available.
func findToolchain(t *testing.T) toolchain {
	t.Helper()
	var candidates []string
	if cc := os.Getenv("CC"); cc != "" {
		candidates = append(candidates, cc)
	}
	for _, name := range []string{"llvm-profdata", "clang"} {
		if p, err := exec.LookPath(name); err == nil {
			if name == "clang" {
				candidates = append(candidates, p)
			} else {
				candidates = append(candidates, filepath.Join(filepath.Dir(p), "clang"))
			}
		}
	}
	candidates = append(candidates, "clang")
	for _, c := range candidates {
		if c == "" {
			continue
		}
		clang, err := exec.LookPath(c)
		if err != nil {
			continue
		}
		dir := filepath.Dir(clang)
		pd := sibling(dir, "llvm-profdata")
		cv := sibling(dir, "llvm-cov")
		if pd != "" && cv != "" {
			return toolchain{clang: clang, profdata: pd, cov: cv}
		}
	}
	if os.Getenv("ESP_REQUIRE_C_COV") == "1" {
		t.Fatal("clang/llvm-profdata/llvm-cov not found; ESP_REQUIRE_C_COV=1 requires the C coverage harness")
	}
	t.Skip("clang/llvm-profdata/llvm-cov not found; skipping C coverage harness")
	return toolchain{}
}

func sibling(dir, name string) string {
	p := filepath.Join(dir, name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

type covSummary struct {
	Data []struct {
		Files []struct {
			Filename string `json:"filename"`
			Summary  struct {
				Lines struct {
					Count   int64   `json:"count"`
					Covered int64   `json:"covered"`
					Percent float64 `json:"percent"`
				} `json:"lines"`
			} `json:"summary"`
		} `json:"files"`
	} `json:"data"`
}

type covResult struct {
	covered int64
	count   int64
	percent float64
}

// writeC3EmuHostInclude redirects only the SYSTIMER addresses and its status
// read. Keep all production statements and their original line locations for
// llvm-cov; fail if the MMIO expressions drift instead of testing stale code.
func writeC3EmuHostInclude(t *testing.T, dir, target string) {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "..", "..", target))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(data)
	for _, operand := range [][2]string{
		{"(volatile uint32_t *)0x60023000u", "&regs[0]"},
		{"(volatile uint32_t *)0x60023004u", "&regs[1]"},
		{"(volatile uint32_t *)0x60023040u", "&regs[0x40 / 4]"},
		{"(volatile uint32_t *)0x60023044u", "&regs[0x44 / 4]"},
		{"if (*op &", "if (timer_poll(op) &"},
	} {
		if strings.Count(source, operand[0]) != 1 {
			t.Fatalf("C3 emulator MMIO operand not unique: %q", operand[0])
		}
		source = strings.Replace(source, operand[0], operand[1], 1)
	}
	include := filepath.Join(dir, target)
	if err := os.MkdirAll(filepath.Dir(include), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(include, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
}

// runCovHarness compiles src/<name>.c with coverage instrumentation, runs it,
// and returns line coverage keyed by the repo-relative target path.
func runCovHarness(t *testing.T, tc toolchain, h cHarness) map[string]covResult {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, h.name)
	src := filepath.Join("src", h.name+".c")
	args := []string{"-O0", "-g", "-fprofile-instr-generate", "-fcoverage-mapping",
		"-Wno-unused-function", "-Wno-unused-variable", "-Wno-unused-but-set-variable",
		"-Wno-unused-parameter", "-Wno-deprecated-declarations"}
	args = append(args, h.flags...)
	if h.name == "esp32c3_emu_test" {
		writeC3EmuHostInclude(t, dir, h.targets[0])
		args = append(args, "-I", dir)
	}
	args = append(args, src, "-o", bin)
	if out, err := exec.Command(tc.clang, args...).CombinedOutput(); err != nil {
		t.Fatalf("compile %s: %v\n%s", src, err, out)
	}
	profraw := filepath.Join(dir, h.name+".profraw")
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), "LLVM_PROFILE_FILE="+profraw)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("run %s: %v\n%s", h.name, err, out)
	}
	profdata := filepath.Join(dir, h.name+".profdata")
	if out, err := exec.Command(tc.profdata, "merge", "-sparse", profraw, "-o", profdata).CombinedOutput(); err != nil {
		t.Fatalf("llvm-profdata merge: %v\n%s", err, out)
	}
	out, err := exec.Command(tc.cov, "export", bin, "-instr-profile="+profdata).Output()
	if err != nil {
		t.Fatalf("llvm-cov export: %v", err)
	}
	var rep covSummary
	if err := json.Unmarshal(out, &rep); err != nil {
		t.Fatalf("parse llvm-cov export: %v", err)
	}
	res := map[string]covResult{}
	for _, d := range rep.Data {
		for _, f := range d.Files {
			name := filepath.ToSlash(filepath.Clean(f.Filename))
			for _, target := range h.targets {
				if name == target || strings.HasSuffix(name, "/"+target) {
					res[target] = covResult{
						covered: f.Summary.Lines.Covered,
						count:   f.Summary.Lines.Count,
						percent: f.Summary.Lines.Percent,
					}
				}
			}
		}
	}
	return res
}

// skipC reports whether the coverage harnesses are skipped in this run.
func skipC(t *testing.T) bool {
	if os.Getenv("ESP_SKIP_C_COV") == "1" {
		t.Skip("ESP_SKIP_C_COV=1: the check script runs the C coverage step explicitly")
		return true
	}
	return false
}

// TestCCoverage runs every host C harness and gates each target file on line
// coverage.
func TestCCoverage(t *testing.T) {
	if skipC(t) {
		return
	}
	tc := findToolchain(t)
	for _, h := range cHarnesses {
		h := h
		t.Run(h.name, func(t *testing.T) {
			res := runCovHarness(t, tc, h)
			for _, target := range h.targets {
				r, ok := res[target]
				if !ok {
					t.Errorf("%s: no coverage data for %s", h.name, target)
					continue
				}
				t.Logf("%-46s %4d/%-4d %6.1f%%", target, r.covered, r.count, r.percent)
				if r.percent < h.min {
					t.Errorf("%s: %s line coverage %.1f%% < %.0f%%", h.name, target, r.percent, h.min)
				}
			}
		})
	}
}

// ownedCFiles enumerates the C sources that belong to this repository's own
// ESP support: everything under pkg/esp (except the harness sources in
// ccov/src) and the device target C files.
func ownedCFiles(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..", "..", "..")
	var files []string
	collect := func(dir string) {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				// Build products under the ignored espsr scripts/obj tree are
				// generated archive inputs, not owned C sources.
				if rel, err := filepath.Rel(root, path); err == nil &&
					strings.Contains(filepath.ToSlash(rel), "espsr/scripts/obj") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".c") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			if strings.Contains(rel, "/ccov/src/") {
				return nil
			}
			files = append(files, rel)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	collect(filepath.Join(root, "pkg", "esp"))
	collect(filepath.Join(root, "targets", "device", "esp"))
	sort.Strings(files)
	return files
}

// TestCScope enforces the coverage scope contract: every owned C file is
// either a target of a host harness or listed in cExcluded with a reason.
func TestCScope(t *testing.T) {
	tested := map[string]string{}
	for _, h := range cHarnesses {
		for _, target := range h.targets {
			if prev, ok := tested[target]; ok {
				t.Errorf("%s is targeted by both %s and %s", target, prev, h.name)
			}
			tested[target] = h.name
			if _, err := os.Stat(filepath.Join("..", "..", "..", "..", target)); err != nil {
				t.Errorf("%s: target %s does not exist: %v", h.name, target, err)
			}
		}
	}
	excluded := map[string]string{}
	for _, ex := range cExcluded {
		if ex.reason == "" {
			t.Errorf("exclusion %s has no reason", ex.path)
		}
		if _, err := os.Stat(filepath.Join("..", "..", "..", "..", ex.path)); err != nil {
			t.Errorf("exclusion %s does not exist: %v", ex.path, err)
		}
		if prev, ok := excluded[ex.path]; ok {
			t.Errorf("exclusion %s is duplicated (reasons %q and %q)", ex.path, prev, ex.reason)
		}
		if h, ok := tested[ex.path]; ok {
			t.Errorf("%s is both a target of %s and excluded", ex.path, h)
		}
		excluded[ex.path] = ex.reason
	}
	var missing []string
	for _, f := range ownedCFiles(t) {
		if _, ok := tested[f]; ok {
			continue
		}
		if _, ok := excluded[f]; ok {
			continue
		}
		missing = append(missing, f)
	}
	if len(missing) > 0 {
		t.Errorf("%d owned C file(s) are neither host-tested nor documented as excluded:\n  %s",
			len(missing), strings.Join(missing, "\n  "))
	}
}
