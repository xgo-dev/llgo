# esp-http-s3

ESP32-S3 bare-metal verification of the Go stdlib `net/http` package on the
PSRAM profile: WiFi STA link (DHCP), an HTTP server on :8080, and HTTP client
requests.

## Gates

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
2. Build for the PSRAM profile:

```
llgo build -target esp32s3-psram -goroutine-stack-size 8192 -obin -o app.bin .
```

The demo is in the `dev/test_esp_demos.sh` matrix as
`esp-http-s3:esp32s3-psram`.

## Why it fits

`net/http` pulls `crypto/tls` → `crypto/x509` → the FIPS crypto tables into
the image; on the ESP32-S3 that is ~300 KiB of static data. The S3 build
moves the read-only Go tables (P-256 precomputation, x/text Unicode/IDNA,
strconv, unicode, rand) into the flash DROM window (`internal/build/espdrom.go`
allow-list) and shrinks the FIPS entropy scratch buffer to 4 KiB, leaving the
static SRAM footprint inside the 416 KiB DRAM region.
