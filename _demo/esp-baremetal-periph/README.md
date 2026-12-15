# ESP baremetal peripherals (no ESP-IDF)

The runnable artefact behind `pkg/esp`'s non-IDF backends: a plain
`llgo build -target ...` binary that drives GPIO, hardware I2C, the SPI
master, a UART port and the ADC by writing registers, with **no ESP-IDF and
no FreeRTOS in the link**. The `_demo/esp-idf-*` projects cover the other
half (the IDF drivers through the C glue); this one runs the same API calls
a baremetal program makes and nothing else.

## What it does

Two output groups: smoke checks with one fixed line each (golden-compared),
and `bm-bench` lines - cycle-counter measurements of the driver paths,
excluded from the golden comparison because the numbers move with every
code change (the report tabulates them; `pkg/esp/bmperf` is the harness).

| line | meaning |
| --- | --- |
| `gpio loopback ok` / `gpio loopback mismatch high=.. low=..` | GPIO3 is set to `Output`, driven high, read back, driven low, read back |
| `i2c scan found=N` | `Bus.Scan(0x08, 0x77)` - one address-only probe per usable 7-bit address |
| `i2c scan addr=0x..` | one line per address that acknowledged |
| `i2c register read reg=0x00 val=0x..` | only when the scan found something: read register 0x00 of the first device |
| `i2c bulk write len=41 ok` / `i2c bulk read len=40 ok` / `i2c bulk verify ok` | one payload wider than the 32-byte FIFO each way, written to registers 0x00..0x27 and compared byte for byte |
| `spi init ok khz=10000` | `spi.Init` on MOSI 11 / MISO 12 / SCLK 13 / CS 10 at `Freq10MHz`; the echo is `ActualFreqKHz`, the divider math's own answer |
| `spi transfer n=8 ok rx0=0x..` | one full-duplex transaction; the RX half drains from the W registers (the emulator's unconnected MISO line reads 0xff) |
| `spi write-read ok` | the register-read shape: two transactions, MOSI idle in the read half |
| `spi bulk n=128 ok` | a 128-byte transfer: two 64-byte FIFO chunks under one CS select (`cs_keep_active`) |
| `spi deinit ok` | peripheral reset pulse + the four pins unrouted |
| `bm-bench spi fd64/fd2048 cyc/byte=..` | 64 reps of one-FIFO full duplex; one 2048-byte (32-chunk) transfer |
| `uart init ok` | `uart.Init(UART1, 17, 18, 115200)` - REF_F80M source, the driver's divider math, 8N1 |
| `uart write-drain n=128 ok` | 128 bytes through the TX FIFO + a bounded `FlushOutput` |
| `uart rx timeout ok` | a 20 ms `Read` with no source on the line expires into the (0, timeout) shape |
| `bm-bench uart tx128 cyc/byte / poll cyc=..` | the write-and-drain cost per byte; one empty-FIFO `Available` round trip |
| `adc efuse version=N` | `CaliEfuseVersion` - the burnt calibration block version (0 = nominal regime) |
| `adc init config ok` | `adc.Init(Unit1, DefaultOpts())` + `Config(42, Atten0dB)` |
| `adc read raw=.. mv=..` | one oneshot conversion: the 17-bit vector and its line-fitting millivolts |
| `bm-bench adc conv cyc=..` | 100 single conversions |
| `uart deinit ok` / `adc deinit ok` | the port/unit back at the pre-Init state |

The GPIO check is the pad's own read-back (the input buffer stays on for an
`Output` pin, which is what `pkg/esp/gpio` documents), so it needs no extra
wiring. The I2C check uses the ESP32-C3 devkit pin pair, SDA = GPIO8 and
SCL = GPIO9. The SPI quad and UART1 pair are the IDF-example pins; the ADC
pad is GPIO42, ADC1 channel 0.

## Build

```
llgo build -target esp32s31 -obin -o app.bin .     # SRAM image, flash at 0x2000
llgo build -target esp32c3  -obin -o app.bin .     # C3
llgo build -target esp32s31 -o app.elf .           # ELF, for the emulator
```

Nothing here imports ESP-IDF, so there is no `idf.py`, no component tree and no
`llgo.idf` build tag involved.

## Run under esp-emu

The emulator wants a merged 4 MiB flash dump, which the SRAM-baseline demo's
script produces from the linked ELF:

```
python3 ../diagnostics/sram-baseline/build_flash.py app.elf flash.bin
while ! mkdir /tmp/esp-emu.lock; do sleep 5; done
~/.local/bin/esp-emu --chip esp32s31 --firmware flash.bin \
    --console usb-jtag --timeout 90s
rmdir /tmp/esp-emu.lock
```

`--console usb-jtag` is not optional for the full `esp32s31` target: its device C
sends the Go console to the USB-Serial/JTAG console, and forcing `--console uart0`
swallows every print (`esp32s31-basic` targets the UART and does print under
`--console uart0`).

Compare the output against the golden line for line (the console emits `\r\n`,
so strip the CR; the emulator's own `[INFO ...]` log lines and the ROM banner are
not part of the comparison):

```
esp-emu ... --i2s-wav-in in.wav --i2s-wav out.wav \
  | sed -n '/^esp-baremetal-periph:/,/^esp-baremetal-periph: done/p' \
  | grep -vE '^(bm-bench|\[INFO)' | tr -d '\r' | diff -u golden/esp32s31.txt -
```

The `bm-bench` lines carry the cycle-per-byte bench numbers; they are
deliberately not golden-pinned (any code change moves the instruction
counts). The report tabulates a reference run. The `--i2s-wav*` flags make
the emulator log `[INFO ...]` source/capture lines into the console;
they are filtered the same way.

## What the emulator proves, and what it does not

Verified under `esp-emu` (see the run in the repository's report for this
change):

- the whole register sequence executes without a fault: clock gate, pin matrix,
  bus clear, command list, `INT_RAW` polling, FIFO drain;
- `gpio loopback ok` - **only** that the output-enable/level register
  sequence runs to completion without a fault. The S31 model mirrors
  `GPIO_OUT` into `GPIO_IN` unconditionally (a pin that was never set to
  output still reads high), so this line does **not** prove the direction
  register took effect, and it cannot catch a read-modify-write on a
  write-only register. On real hardware the same line needs the pad's
  input path to actually see the driven level.
- `i2c scan found=1` with `addr=0x50` - the S31 model **does** model the ACK
  bit on this path: an absent address raises `NACK` (the driver reports
  `esp/i2c: address not acknowledged`, `esperr.Code` 0x105) for a probe, a
  write, a read and a write-read alike, and only 0x50 answers. A command list
  that mis-encoded the write command would ACK everywhere or nowhere, so this
  is a real check of the command encoding and of the NACK diagnosis;
- `i2c register read reg=0x00 val=0xff` - the model fills the RX FIFO, so the
  read path (repeated start, `READ` command, NACK on the last byte, FIFO drain)
  runs too. Measured against the model: a `Write([]byte{0x00, 0x11})` to 0x50
  followed by a `WriteRead([]byte{0x00}, buf)` returns 0x11, so the emulator
  implements a byte-addressed register file at 0x50 and 0xFF is its erased
  value - a model reading, not a real part's.
- `spi ...` - the S31 model models GPSPI2 master transaction completion: the
  `CMD.update` handshake self-clears, `DMA_INT_RAW.trans_done` fires after a
  USER transaction, and the RX buffer drains. An unconnected MISO line reads
  0xff, so `rx0=0xff` is the model's idle line, not a part answer. Transaction
  *timing* (SCLK rate, CS setup/hold) is not observable - the divider values
  are pinned by the host tests (`spi_timing_test.go`) instead.
- `uart ...` - the model implements the HP UART ports at their configured
  baud: the clock tree, `REG_UPDATE` handshake, FIFO counts and the TX drain
  all run (`write-drain n=128 ok`). Nothing drives UART1's RX on this run, so
  `uart rx timeout ok` is the honest bounded-wait answer, not a wire check
  (`--uart1-tcp` can attach a source for an RX-data run).
- `adc ...` - the model implements the SAR ADC oneshot path end to end: the
  efuse version read (`0` - the model's chip has no burnt calibration block),
  the conversion (`raw=67729`, a plausible 17-bit vector), and the nominal
  line-fitting conversion (`mv=0`). The analog-I2C bridge writes execute; the
  *voltage* the vector corresponds to is model-generated, not a pad reading.
- `temp ...` - the model answers the tsens block's 8-bit out register and
  accepts the analog-I2C bridge writes, so the full baremetal chain runs:
  the range DAC through the PERIF slave, the hal conversion, the recorded-
  range tracking and the eFuse trim (the model's chip has no calibration
  burnt) land on `temp read milli=32000` - the same constant the IDF-path
  emulator runs print (32.0 degrees), an exact cross-check between the two
  backends' answers on the model.
- `touch ...` - the model executes the v3 sensor's register sequence end
  to end: the AON configuration writes (scan group, sample config, filter
  shape, threshold) and the SENS-side start/stop all run without a fault,
  and the data words answer the model's constant (`smooth=0 bench=0` -
  the charge-discharge measurement itself is not modeled, so these are the
  model's answer, not pad readings). The `poll none` line is the
  no-interrupt backend's diffing poll seeing no change in the active mask,
  and the `bm-bench touch` lines are real call-path cycle counts (the
  performance gate tracks those where the measurement is unmodelable).
- `i2s ...` - the model walks the AHB-GDMA descriptor chain and delivers the
  ring buffers to the I2S0 line (the `--i2s-wav` capture receives exactly one
  descriptor ring pass of 1920 bytes at the configured 16 kHz stereo format).
  The RX direction is a real data handshake: with `--i2s-wav-in in.wav` the
  model writes the source samples into the ring buffers and hands the
  descriptors back, so `i2s rx read n=1024` drains them and
  `i2s rx head=2,0,14,0` is frame 2 of the fed ramp (L=2, R=14, little
  endian) - a byte-exact DMA-to-memory-to-CPU check.
- `bm-bench ...` - the cycle CSR ticks, so the bench numbers are real
  retired-instruction measurements of the driver paths on the emulator; on
  hardware the same counters are wall time at 160 MHz.

**Not** verified, because the emulator cannot:

- real bus timing. The S31 model does not model the clock at all, so 100 kHz vs
  400 kHz, setup/hold times and the 9-pulse bus clear are unobservable. The
  timing numbers are transcribed from the ESP-IDF HAL and unit-tested on the
  host (`pkg/esp/i2c/i2c_timing_test.go`); the waveform itself is unverified.
- the die under the tsens block: `milli=32000` is the model's zero-state
  answer (out register 120 on the middle row, no eFuse trim), not a die
  reading - on silicon the same chain reports the real temperature within
  the row's error bound, and the analog range switch (the 300 us settle
  and re-read) exercises only when the die actually crosses the recorded
  range.
- the touch measurement itself: charge-discharge counts, the benchmark
  IIR tracking and the active judgment need the analog front end the model
  does not implement, so `Read`/`Baseline`/`Delta` verdicts and threshold
  tuning are silicon questions. The register sequence, the state machine
  (second Start refusing, Stop without Start refusing, Deinit before Init
  reporting `ErrNotInit`) and the call-path cycle counts are the verified
  part.
- the I2S TX streaming handshake: the model's GDMA stops at the first
  `suc_eof` descriptor without handing ownership back and answers no
  interrupt flags, so the polled `Write` path times out there
  (`i2s tx write n=0 err=esp error 263`) instead of streaming. On silicon the
  same call hands descriptors back per descriptor and reports the accepted
  byte count; the RX read/bench numbers move from one round to the full
  sample-clock-paced 64. The clock tree itself (the HP_SYS_CLKRST division
  search and the bck divider) is host-tested in `pkg/esp/i2s/i2s_timing_test.go`
  and unobservable on the model.
- a real device's behaviour: register maps, clock stretching, arbitration.
- the ESP32-C3 at all: `esp-emu`'s C3 model implements no peripheral MMIO and
  no clock, so the C3 build is compile-checked only. That includes the
  post-timeout recovery: on the C3 the controller has no hardware FSM reset
  (the C3 `i2c_ll.h` does not define `I2C_LL_SUPPORT_HW_FSM_RST`), so the
  driver's timeout path does the block-level reset the IDF uses there
  (`i2c_ll_reset_register` + re-init + bus clear, mirroring
  `s_i2c_hw_fsm_reset` in `esp_driver_i2c/i2c_master.c:111-146`). Whether
  the controller comes back cleanly after a timeout on a real C3 is
  **unverified**, not known-good.

## What real hardware needs

- **Pull-ups.** The backend leaves the internal pull-ups on, which is enough to
  see idle-high on a short bench wire, but a 400 kHz bus needs external 2.2-4.7
  kΩ pull-ups to SDA and SCL. A bus with no pull-ups at all reads as
  permanently busy and every transfer times out.
- **Wiring for the scan.** SDA to the device's SDA, SCL to its SCL, and a common
  ground. `Bus.Scan` reports an address only if the device acknowledges its
  address byte, so a device that is present but unpowered is a gap in the
  result, not an error.
- **A separate loopback pin if you want a two-pin check.** The built-in check
  reads the pad back, which - like every GPIO line here - neither proves the
  pad wiring nor the direction register (the model mirrors `GPIO_OUT` into
  `GPIO_IN` unconditionally, see Golden); it only shows the register sequence
  completes. Wiring GPIO3 to another input pin is the real end-to-end test.
- **Flash offsets.** `llgo build -obin` produces the application image for flash
  offset 0x2000 (`targets/esp32s31.json`'s `flash-command`), not a bootloader.

## Golden

`golden/esp32s31.txt` holds the exact application output of the run above
(emulator log lines filtered out). The lines are fixed: the GPIO line reports
`ok`, the scan reports exactly one device at 0x50, and the register read reports
0xFF. A change in any of them is a change in behaviour, not noise - the run is
deterministic across repeated emulator invocations.
