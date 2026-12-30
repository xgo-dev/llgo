# esp-stdlib-c3

Go standard-library availability probe for the ESP32-C3 bare-metal profile
(`esp32c3-flash`). "Normal Go program" packages — the ones that are not
networking and not crypto — all work; the two ends the C3 cannot hold in one
image (crypto's FIPS DRBG state, `net/http`/`crypto/tls`) are documented in
`artifacts/stdlib-support.md`.

The demo is split into three build variants because the C3's SRAM cannot hold
everything in one image:

| variant | build tag | checks |
|---|---|---|
| `app` | (default) | os, sort, math/rand, strings, bufio/bytes/io, strconv, time, regexp, flag, log, encoding/json |
| `app-crypto` | `crypto` | crypto/sha256, crypto/hmac, crypto/rand |
| `app-net` | `net` | WiFi STA + stdlib net: DNS, TCP dial (real HTTP server), UDP loopback, TCP loopback listen/accept |

Why the split: any `crypto/*` import pulls Go's FIPS-140 module
(`crypto/internal/fips140/drbg`), which carries a 64 KiB `.bss` block; the C3
SRAM band for `.data` + `.bss` is 232 KiB, so crypto + regexp/json in one
image leaves no GC heap for regexp/json allocations (the boot demo hit
`[gc] oom need=32768 ...`). WiFi + stdlib net has its own ~163 KiB SRAM
footprint, so it is the third variant (the same budget as `_demo/esp-wifi-c3`).

## Build

```bash
llgo build -target esp32c3-flash -goroutine-stack-size 8192 -obin -o app .
llgo build -target esp32c3-flash -goroutine-stack-size 8192 -tags crypto -obin -o app-crypto .
llgo build -target esp32c3-flash -goroutine-stack-size 8192 -tags net -obin -o app-net .
```

For `app-net`, copy `creds_local.go.example` to `creds_local.go` (gitignored)
and set the AP credentials.

## Flash

`app.bin` and `app-net.bin` are bigger than the default 1 MiB factory
partition (this board's bootloader is configured for a 2 MiB flash and
rejects anything past `0x200000`), so flash the enlarged partition table from
`partitions.csv` once (nvs/phy_init stay at their default offsets, so the
other C3 demos and `pkg/esp/nvs` keep working):

```bash
python3 $IDF_PATH/components/partition_table/gen_esp32part.py partitions.csv partition-table.bin
esptool --chip esp32c3 -p /dev/cu.usbmodem1201 --baud 921600 --after hard-reset \
    write-flash 0x8000 partition-table.bin 0x10000 app.bin
```

`app-crypto.bin` (504 KB) fits the default table.

## Expected output

Each check prints `STDLIB <name> PASS|FAIL: ...` and a summary with the GC
heap usage; a full run ends with `STDLIB SUMMARY pass=N fail=0`.

Notes from the hardware run:

- `os.Stdout` / `os.Stderr` work (console write goes through the runtime's
  USJ writer); `os.Args` is the empty slice (there is no argv source on
  bare-metal); `os.Getenv` returns `""`.
- `time.Now()` is anchored at the Unix epoch (year 1970) until a wall-clock
  source such as `pkg/esp/wallclock` + SNTP is installed; `time.Sleep`,
  `time.Since`, `time.Parse` and `time.Duration` work.
- `math/rand` with a fixed seed matches the host (seed 1 → `Intn(100)=81`).
- `encoding/json` and `crypto/*` are backed by the same pure-Go stdlib code
  as on the host; the only difference is the SRAM footprint.
