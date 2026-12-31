# esp-http-c3

ESP32-C3 bare-metal probe of the Go stdlib `net/http` package on the flash
(XIP) profile: WiFi STA link (DHCP), an HTTP server on :8080, and HTTP
client requests. It also serves as the build smoke that keeps the C3 DROM
table relocation (`internal/build/espdrom.go`) linking against `net/http`.

## Status: all HTTP gates pass on the board

The C3 SRAM band is 232 KiB for `.data` + `.bss` + `.wifiarena` + GC heap,
plus an 80 KiB fiber stack arena. After the C3 memory work
(`artifacts/c3-memory.md`) the image boots, gets an IP, starts the server,
and passes the loopback, LAN-IP and example.com client gates:

```
heap boot arenaFree 49152 arenaMin 49152
IP: 192.168.1.100
heap wifi up arenaFree 17408 arenaMin 17408
HTTP server listening on :8080
heap serving arenaFree 17320 arenaMin 17320
HTTP loopback: 200 OK 52 {"msg":"hello from esp32c3 net/http","path":"/json"}
heap loopback arenaFree 17096 arenaMin 17096
HTTP LAN IP: 200 OK 52
heap lan arenaFree 17032 arenaMin 17032
HTTP client example.com: 200 OK 577
esp-http-c3: done
```

The arena diagnostics (`heap <stage> arenaFree arenaMin`) avoid the 5.8 KiB
`runtime.MemStats` object, which would otherwise escape to the GC heap or
cost `.bss`. The client transport uses 1 KiB read/write buffers and disables
transparent compression: the default 4 KiB client buffers plus the gzip
reader's 4 KiB buffer do not fit in the fragmented C3 heap.

## Gates

1. WiFi connect + DHCP (`IP:` line).
2. HTTP server: `net.Listen("tcp", ":8080")` + `http.Serve(ln, mux)` with a
   `/json` endpoint. The console prints `curl http://<ip>:8080/json`; curl
   it from the host (the demo waits up to 45 s for that request).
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
llgo build -target esp32c3-flash -goroutine-stack-size 6144 -tags wifiarena48k -obin -o app.bin .
```

`-goroutine-stack-size 6144` is what fits twelve goroutine stacks (one
12 KiB main slot + eleven 6 KiB singles) into the 80 KiB fiber arena.
`-tags wifiarena48k` shrinks the C3 WiFi blob arena from its 60 KiB default
to 48 KiB, giving the 12 KiB to the GC heap window (the default keeps ~26 KiB
of arena headroom for apps like c3-power). `dev/test_esp_demos.sh` carries
both per-demo settings.

The demo is in the `dev/test_esp_demos.sh` matrix as
`esp-http-c3-wifiarena48k` (build smoke only).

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
