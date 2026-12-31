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
arena boot arenaFree 49152 arenaMin 49152
IP: 192.168.1.100
arena wifi up arenaFree 17408 arenaMin 17408
HTTP server listening on :8080
arena serving arenaFree 17320 arenaMin 17320
HTTP loopback: 200 OK 52 {"msg":"hello from esp32c3 net/http","path":"/json"}
arena loopback arenaFree 16968 arenaMin 16968
HTTP LAN IP: 200 OK 52
arena lan arenaFree 16904 arenaMin 16904
HTTP client example.com: 200 OK 577
esp-http-c3: done
```

The arena diagnostics (`arena <stage> arenaFree arenaMin`) avoid the 5.8 KiB
`runtime.MemStats` object, which would otherwise escape to the GC heap or
cost `.bss`. The client transport uses 1 KiB read/write buffers and disables
transparent compression: the default 4 KiB client buffers plus the gzip
reader's 4 KiB buffer do not fit in the fragmented C3 heap, so a plain
`http.Get` with the default transport still runs out of memory at the LAN
gate on the C3 (the S3 PSRAM profile fits the defaults, see
`_demo/esp-http-s3`).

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

The image is 3,851,536 bytes (3.67 MiB), so it needs a 4 MiB flash layout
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

`net/http` pulls `crypto/tls` -> `crypto/x509` -> the FIPS crypto tables into
the image. The C3 SRAM band below `0x3FCBA000` is 232 KiB for `.data` +
`.bss` + `.wifiarena` + the Go GC heap window. With `-tags wifiarena48k` and
the 6 KiB stack the linked sections are:

| section | bytes |
|---|---:|
| `.data` | 28,128 |
| `.bss` | 66,504 |
| `.wifiarena` | 49,152 |
| GC heap window (`_heapStart 0x3fca31b0` .. `_heapEnd 0x3fcba000`) | 93,776 (Sys 91,664) |

The `.wifiiram` band (48 KiB) holds 35,284; `.stack` is 16 KiB and the fiber
stack pool 80 KiB.

What makes it fit:

- `internal/build/espdrom.go` moves the read-only, pointer-free Go tables
  (P-256 precomputation, x/text Unicode/IDNA, strconv, unicode, cipher
  tables...) into the flash DROM window; pointer-bearing tables stay in
  `.data` so the collector still sees them.
- The lazy Ed25519 basepoint tables (`runtime/_patch/crypto/internal/fips140/edwards25519`)
  remove 38,400 bytes of `.bss`.
- The FIPS entropy scratch buffer is 4 KiB.
- The lwIP SRAM pool is 24 KiB on the C3, and static trims (lazy
  `math/big.cacheBase10`, 32-entry symbol caches, 2-entry DNS table with the
  full 256-byte name limit, 512 B stdio pool) bring `.bss` to 66,504.

The GC heap is a non-moving block allocator (16-byte blocks): a 4 KiB
request needs 256 contiguous blocks, and after the loopback gate the heap
has ~13 KiB free but no such run. The default `http.Transport` allocates
4 KiB read/write `bufio` buffers per connection and `compress/gzip` a 4 KiB
reader, so a plain `http.Get` with the default transport still OOMs at the
LAN gate on the C3. The demo sets `ReadBufferSize`/`WriteBufferSize` to
1 KiB and `DisableCompression = true` to fit in the window.
