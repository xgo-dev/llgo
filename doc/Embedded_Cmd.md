# LLGo Embedded Development Command Line Options

## Flags

- `-o <file>` - Specify output file name
- `-target <platform>` - Specify target platform for cross-compilation
- `-obin` - Generate binary format output (requires `-target`)
- `-ohex` - Generate Intel HEX format output (requires `-target`)
- `-oimg` - Generate firmware image format output (requires `-target`)
- `-ouf2` - Generate UF2 format output (requires `-target`)
- `-ozip` - Generate ZIP/DFU format output (requires `-target`)
- `-emulator` - Run using emulator (auto-detects required format)
- `-port <port>` - Target port for flashing, testing, or monitoring
- `-baudrate <rate>` - Baudrate for serial communication (default: 115200)

For `esp32` and the ESP32-C3 targets, `-emulator` uses an existing QEMU on `PATH` when it supports the requested ESP machine; ESP32-S3 targets use the `esp-emu` ESP32-S3 emulator through their target `emulator` command. On macOS/Linux amd64 and arm64, LLGo otherwise downloads a checksum-verified Espressif QEMU release and reuses it from the user cache: `llgo/crosscompile/esp-qemu-<version>/<host>/<architecture>` under `~/Library/Caches` on macOS or `$XDG_CACHE_HOME` (default `~/.cache`) on Linux. Ordinary builds do not download QEMU.

For an offline or custom installation, put your Espressif QEMU `bin` directory first on `PATH`, or specify an executable path in a custom target's `emulator` field. Other host platforms keep using the configured executable through `PATH`.

- `esp32c3-flash` places code and read-only data in memory-mapped SPI flash on ESP32-C3 devices with at least 4 MiB of flash. Use `llgo run -target=esp32c3-flash -emulator` with Espressif QEMU. This is the ROM-direct layout (`binary-format: esp32c3-flash`) and does not define the `esp32c3flash` build tag, so `pkg/esp/wifi`, `lwip`, `net` and `ble` compile to stubs; for an IDF second-stage bootloader app with Wi-Fi, use `esp32c3-flash-basic`.
- `esp32c3-emu` is `esp32c3-basic` plus a UART0 console hook (`targets/device/esp/esp32c3-emu.c`), so `llgo run -target=esp32c3-emu -emulator` prints the program's output on QEMU's `-serial mon:stdio`.
- `xiao-esp32c3-flash` uses the same layout with the XIAO's USB serial console. Use `llgo build -target=xiao-esp32c3-flash -obin` to produce the image for flash offset `0x0`.
- `esp32s3` is the ESP32-S3 Xtensa XIP target (USB serial console, 8 KiB default stack); `esp32s3-psram` adds a 16 MiB flash/PSRAM heap layout, and `esp32s3-psram-flash` is the IDF second-stage bootloader app layout at `0x10000` with the `esp32s3.flash` build tag.
- `esp32s31-flash` is the ESP32-S31 soft-float XIP target; `esp32s31-f-flash` selects the hard-float build (`esp32s31.f`), `esp32s31-f-flash-radio` reserves the S31 radio OSAL arena, and `esp32s31-f-flash-voice` uses the 32 KiB voice stack layout.
- `cortex-m-mps2` runs on QEMU's Cortex-M3 `mps2-an385`, with separate 4 MiB code and data banks. `cortex-m-qemu` targets the LM3S6965 board with 256 KiB of Flash and 64 KiB of SRAM.

## Commands

### llgo build
Compile program to output file.
- No `-target`: Native executable
- With `-target`: ELF executable (and additional formats if specified with `-obin`, `-ohex`, etc.)

### llgo run
Compile and run program.
- No `-target`: Run locally
- With `-target`: Run on device or emulator (equivalent to `install` + `monitor`)

### llgo test
Compile and run tests.
- No `-target`: Run tests locally
- With `-target`: Run tests on device or emulator
- Supports `-emulator` and `-port` flags

### llgo install
Install program or flash to device.
- No `-target`: Install to `$GOPATH/bin`
- With `-target`: Flash to device (use `-port` to specify port)

### llgo monitor
Monitor serial output from embedded device.
- `-port <device>`: Serial port device (e.g., `/dev/ttyUSB0`, `COM3`)
- `-target <platform>`: Auto-detect port from target configuration
- `-baudrate <rate>`: Communication speed (default: 115200)
- `[executable]`: Optional ELF file for debug info (panic address resolution)

Features:
- Real-time bidirectional serial communication
- Automatic port detection from target configuration
- Debug info integration for panic address resolution
- Cross-platform support (Linux, macOS, Windows)
- Graceful exit with Ctrl-C

## Examples

```bash
# Native development
llgo build hello.go                              # -> hello
llgo build -o myapp hello.go                     # -> myapp
llgo run hello.go                                # run locally
llgo install hello.go                            # install to bin

# Cross-compilation
llgo build -target esp32 .                       # -> hello.elf
llgo build -target esp32 -obin .                 # -> hello.elf + hello.bin
llgo build -target esp32 -ohex .                 # -> hello.elf + hello.bin + hello.hex
llgo build -target esp32 -obin -ohex -oimg .     # -> hello.elf + hello.bin + hello.hex + hello.img
llgo run -target esp32 .                         # run on ESP32 (guess a port)
llgo run -target esp32 -emulator .               # run in emulator
llgo test -target esp32 -port /dev/ttyUSB0 .     # run tests on device
llgo test -target esp32 -emulator .              # run tests in emulator
llgo install -target esp32 -port /dev/ttyUSB0 .  # flash to specific port

# Monitor device output
llgo monitor -port /dev/ttyUSB0                  # monitor with specific port
llgo monitor -target esp32                       # monitor with auto-detected port
llgo monitor -target esp32 -baudrate 9600        # custom baudrate
llgo monitor -port /dev/ttyUSB0 ./firmware.elf   # with debug info for panic resolution
```
