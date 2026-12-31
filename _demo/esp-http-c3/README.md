# esp-http-c3

ESP32-C3 bare-metal probe of the Go stdlib `net/http` package on the flash
(XIP) profile: WiFi STA link (DHCP), an HTTP server on :8080, and HTTP
client requests. It also serves as the build smoke that keeps the C3 DROM
table relocation (`internal/build/espdrom.go`) linking against `net/http`.

## Status: builds and boots, runs out of SRAM on the way

The image links and boots on the C3 flash profile: the DROM table relocation
plus the lazy Ed25519 basepoint tables bring the `.data` + `.bss` +
`.wifiarena` footprint down to 182,208 bytes (55,360 bytes of GC heap), the
WiFi STA gets an IP, and then the package init/HTTP setup runs out of heap:

```
esp-http-c3: stdlib net/http (client + server)
IP: 192.168.1.100
[gc] oom need=256 window=53248 liveBlocks=6068 mallocs=995]
out of memory
```

Shrinking the lwip SRAM pool from 48 KiB to 24 KiB (an experiment, not
committed) moves the failure later: the server reaches `HTTP server
listening on :8080`, then exhausts the 80 KiB fiber stack pool (7 slots at
8 KiB stacks; `net/http` creates ~11 goroutines) and the 8 KiB fallback
stack allocation runs out of the 77.8 KiB heap.

i.e. `net/http` needs more goroutine stacks and more GC heap than the C3
SRAM band can give. See `artifacts/stdlib-http-c3.md` for the measurements
of every knob that was tried.

## Intended gates (currently blocked by SRAM)

1. WiFi connect + DHCP (`IP:` line).
2. HTTP server: `net.Listen("tcp", ":8080")` + `http.Serve(ln, mux)` with a
   `/json` endpoint.
   The console prints `curl http://<ip>:8080/json`; curl it from the host
   while the demo keeps serving (30 s after the client gates).
3. HTTP client gate 1: `http.Get("http://127.0.0.1:8080/json")` loopback to
   the board's own server.
4. HTTP client gate 2: `http.Get("http://<own ip>:8080/json")` through the
   station interface.
5. HTTP client gate 3: `http.Get("http://example.com/")` to the internet.

## Build and flash

1. Copy `creds_local.go.example` to `creds_local.go` (gitignored) and set
   the AP credentials.
2. Build for the flash (XIP) profile:

```
llgo build -target esp32c3-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

The demo is in the `dev/test_esp_demos.sh` matrix as
`esp-http-c3:esp32c3-flash` (build smoke only).

## Flash layout

The image is 3,845,296 bytes (3.67 MiB), so it needs a 4 MiB flash layout
that the stock 1 MiB factory table (and the 2 MiB-configured bootloader on
the dev board) cannot hold. Flash a 4 MiB-configured ESP-IDF second-stage
bootloader at 0x0, and a partition table with a 0x3E0000 factory partition:

```
nvs,      data, nvs,     0x9000,  0x6000,
phy_init, data, phy,     0xf000,  0x1000,
factory,  app,  factory, 0x10000, 0x3E0000,
```

```
python3 $IDF_PATH/components/partition_table/gen_esp32part.py partitions.csv partition-table.bin
esptool --chip esp32c3 -p /dev/cu.usbmodem1201 --baud 921600 --after hard-reset \
    write-flash 0x0 bootloader-4mb.bin 0x8000 partition-table.bin 0x10000 app.bin
```

## SRAM budget

`net/http` pulls `crypto/tls` → `crypto/x509` → the FIPS crypto tables into
the image: on the ESP32-C3 that is ~290 KiB of static `.data`/`.bss` against
a 232 KiB SRAM band (`.data` + `.bss` + `.wifiarena` below `0x3FCBA000`).

- `internal/build/espdrom.go` moves the read-only Go tables (P-256
  precomputation, x/text Unicode/IDNA, strconv, unicode, rand, cipher
  tables...) into the flash DROM window: `.data` drops from 29,504 to
  15,872 bytes.
- The lazy Ed25519 basepoint tables (`runtime/_patch/crypto/internal/fips140/edwards25519`)
  remove 38,400 bytes of `.bss` (`.bss` 143,296 → 104,896).
- The FIPS entropy scratch buffer is 4 KiB.

That leaves `.data` 15,872 + `.bss` 104,896 + `.wifiarena` 61,440 =
182,208 bytes, i.e. 55,360 bytes of GC heap (53,248 usable after the runtime's
2 KiB libc reserve and guard gap) — enough for WiFi/DHCP and the start of the
HTTP setup, but not enough to reach `http.Serve` or serve a connection.
