# cwrap — host C coverage harnesses for pkg/esp glue

`pkg/esp` carries a few dozen hand-written C glue files (under `*/_wrap/`,
`*/glue/` and `espsr/scripts/`) that adapt the Go API to ESP-IDF/Bluedroid/lwIP
and the bare-metal SoCs. The Go coverage gate in `pkg/esp/check.sh` does not
measure them, so this package adds a second gate: every owned C file is either
compiled and executed on the host with clang source-based coverage (at least
90% line coverage) or listed as excluded with a reason.

The vendored C trees (`lwip/_src`, `nimble/_src`, `mbedtls/_src`, …) and the
prebuilt archives are not owned code and are not measured.

## How the gate works

`pkg/esp/check.sh` runs

```
ESP_SKIP_C_COV=0 ESP_REQUIRE_C_COV=1 go test -count=1 -v ./pkg/esp/internal/cwrap/ \
    -run '^(TestCScope|TestCCoverage)$'
```

in both quick and full mode. `ESP_SKIP_C_COV=1` (exported for the package test
sweeps so the harnesses run once) makes the tests skip. `ESP_REQUIRE_C_COV=1`
turns a missing clang/llvm-profdata/llvm-cov toolchain into a failure instead
of a skip, so a CI machine without LLVM cannot report a green run that never
measured anything.

`TestCScope` scans `pkg/esp` for owned C files (`*/_wrap/*.c`, `*/_wrap_s31/*.c`,
`*/glue/*.c`, `*/espsr/scripts/*.c`, `targets/device/esp/*.c`, skipping the
harness sources in `src/`) and fails when a file is neither a harness target
nor a `cExcluded` entry (or when an exclusion is duplicated, missing on disk,
or has an empty reason).

`TestCCoverage` runs every harness in `manifest.go`:

1. `clang -O0 -g -fprofile-instr-generate -fcoverage-mapping` compiles
   `src/<name>.c` (which `#include`s the glue C file directly, plus host stubs
   for the ROM/IDF/lwIP symbols it calls) into a temporary binary.
2. The binary runs; on success `llvm-profdata merge -sparse` turns the raw
   profile into an indexed one and `llvm-cov export` reports per-file line
   counts.
3. The summary for each target path is checked against `h.min` (90%).

The toolchain is discovered from `PATH`: the directory holding `llvm-profdata`
must also contain a matching `clang` and `llvm-cov` (Homebrew LLVM works; Apple
clang's profile format is not compatible with Homebrew `llvm-profdata`).
Install with `brew install llvm` and put `/opt/homebrew/opt/llvm/bin` on
`PATH`.

## Host-tested glue (24 files, all >= 90% line coverage)

| harness | target |
| --- | --- |
| `arena_test` | `internal/radio/_wrap/arena.c` |
| `osal_pure_test` | `internal/bluedroid/_wrap/osal_pure.c` |
| `osi_pure_test` | `internal/radio/_wrap/osi_pure.c` |
| `netif_pure_test` | `internal/radio/_wrap/netif_pure.c` |
| `s31_pure_test` | `internal/radio/_wrap_s31/s31_pure.c` |
| `bt_arena_test` | `internal/nimble/_wrap/bt_arena.c` |
| `mmio_test` | `internal/mmio/_wrap/mmio.c` |
| `cnx_timeout_addr_test` | `internal/radio/_wrap_s31/cnx_timeout_addr.c` |
| `opus_glue_test` | `opus/_wrap/opus_glue.c` |
| `espnow_glue_test` | `espnow/_wrap/espnow_glue.c` |
| `esp_timer_shim_test` | `internal/radio/_wrap/esp_timer_shim.c` |
| `lib_test` | `internal/radio/_wrap/lib.c` |
| `nimble_npl_test` | `internal/nimble/_wrap/nimble_npl_llgo.c` |
| `lwip_wrap_test` | `lwip/_wrap/wrap.c` |
| `lwip_sys_arch_test` | `lwip/_wrap/sys_arch.c` |
| `lwip_net_glue_test` | `lwip/_wrap/net_glue.c` |
| `lwip_dhcps_test` | `lwip/_wrap/dhcps.c` |
| `lwip_netif_wifi_test` | `lwip/_wrap/netif_wifi.c` |
| `lwip_psram_heap_test` | `lwip/_wrap/psram_heap.c` |
| `cpu1_test` | `internal/bluedroid/_wrap/cpu1.c` |
| `freertos_shim_test` | `internal/bluedroid/_wrap/freertos_shim.c` |
| `tls_baremetal_test` | `tls/_wrap/tls_baremetal.c` |
| `wn_baremetal_glue_test` | `wakenet/glue/wn_baremetal_glue.c` |
| `btdm_osal_test` | `internal/bluedroid/_wrap/btdm_osal_llgo.c` |

Measured line coverage is between 92.6% and 100% (most files 98–100%); the
harness output in `go test -v` shows the per-target numbers.

### Host guards in the glue

A few glue files had to be made compilable on the host without changing the
target build. The guards are minimal and only select an existing/fallback path
when the target asm or linker feature is absent:

- `internal/mmio/_wrap/mmio.c`: `__riscv` cycle counter with a host fallback
  through a weak `llgoRiscv32Cycle` hook.
- `espnow/_wrap/espnow_glue.c`: `EN_FENCE` uses a host atomic fence when
  neither Xtensa nor RISC-V is defined.
- `internal/radio/_wrap/esp_timer_shim.c`: `ESPRADIO_TIMER_CB_IN_RANGE`
  defaults to the ESP32 address window and can be overridden by the harness.
- `internal/radio/_wrap/lib.c`: `ESPRADIO_HALT_LOOP` falls back to
  `__builtin_trap()` on non-RISC-V hosts.
- `internal/bluedroid/_wrap/freertos_shim.c`: `shim_hart` returns 0 on the
  host; critical-section asm is RISC-V only; `gettimeofday` is weak only on
  target architectures; `llgo_idf_log_out` uses the host `va_list` ABI.
- `lwip/_wrap/netif_wifi.c`, `lwip/_wrap/dhcps.c`: the `.psram_bss.x` section
  attribute is applied only on ELF targets (Mach-O rejects it).

## Excluded glue (47 files)

`manifest.go` holds the authoritative list (`cExcluded`) with one reason per
file. The categories are:

- **Hardware/ROM/MMIO and inline asm**: SoC HALs, trap/ISR entry, WiFi/BT
  radio bring-up, PHY calibration data, flash ROM wrappers, clock/reset
  sequences, power management and sleep (`internal/radio/_wrap/*_hal.c`,
  `*_trap.c`, `*_isr_base.c`, `*_phy_adapter.c`, `radio.c`, `isr.c`,
  `internal/flash/_wrap/*.c`, `internal/bluedroid/_wrap/bt_clock.c`,
  `osal_intr.c`, `phy_init_data.c`, `bt_stack.c`, `pm/_wrap/*.c`,
  `sleep/_wrap/*.c`, `internal/radio/_wrap_s31/s31_trace.c`,
  `s31_txchain.c`).
- **Device target boot/entry C**: `targets/device/esp/*.c` (startup, app
  descriptor, PSRAM bring-up) and `core1/glue/core1_esp32*.c`; these run
  before the Go runtime and touch fixed addresses.
- **Link-time stubs**: `internal/espsr/scripts/*.c` (stubs and heap shims for
  the prebuilt ESP-SR archive).
- **Static tables checked by the compiler/linker**:
  `internal/radio/_wrap_s31/s31_osi_table.c`.
- **Large closed-source stack bindings**: Bluedroid/NimBLE BLE and classic BT
  glue (`ble/_wrap/ble_glue_bluedroid.c`, `ble_glue_nimble.c`,
  `bt/_wrap/bt_glue_bluedroid.c`, `a2dpsrc/_wrap/a2dp_src_glue.c`,
  `internal/bluedroid/_wrap/bluedroid_shared.c`, `internal/nimble/_wrap/btdm_*.c`,
  `nimble_port_c3.c`). Their callbacks execute inside the BTC/controller task
  and need the full stack; they are covered by the device demos. The pure
  logic slices of the radio/Bluedroid glue live in `*_pure.c` files, which
  are host-tested above.
- **Files whose host-runnable slice is already tested**: `osi.c`,
  `osi_osal.c`, `netif.c`, `s31_wifi.c` include the `*_pure.c` files in the
  harness table; only the remaining adapter/MMIO/asm parts are excluded.

## Adding a harness

1. Write `src/<name>_test.c` that `#include`s the glue file (relative path
   from `src/`, e.g. `../../radio/_wrap/arena.c`) and provides stubs for the
   external symbols plus `main()` with checks; print `"<name> ok"` and exit 0
   on success.
2. Add a `cHarness` entry to `cHarnesses` in `manifest.go` with `name`,
   `min: 90`, `targets` (repo-relative paths) and the extra `flags` needed
   (`-I` paths are relative to this directory, e.g. `-I../../lwip/_src/include`,
   `-Ihost_inc`; `-include` files can be placed in `host_inc/`).
3. Run `ESP_SKIP_C_COV=0 go test ./pkg/esp/internal/cwrap/ -run
   'TestCCoverage/<name>_test' -v` and close the gaps until the file clears
   90%.
4. `TestCScope` should stay green; if you add a new owned C file that cannot
   be host-tested, add it to `cExcluded` with a concrete reason.
