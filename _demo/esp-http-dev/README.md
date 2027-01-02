# esp-http-dev

ESP32-C3/S3 bare-metal smoke for the Go standard library `net` and `net/http`
packages over the lwIP glue.

The program joins a WiFi access point, starts an HTTP server on `:8080`
(`hello-from-c3\n`), and performs an HTTP GET against a LAN server at
`peerURL` (`192.168.1.101:18081` by default).

## Build

Copy `creds_local.go.example` to `creds_local.go` (gitignored), fill in the
SSID and passphrase, and build with `-tags creds_local` (the default build uses
placeholder credentials):

```sh
# ESP32-C3 (4 MiB flash, IDF bootloader app at 0x10000)
llgo build -force-esp-clang -target=esp32c3-flash-basic -tags nethttpomithttp2,wifiarena48k -obin -o app.bin .

# ESP32-S3 with 8 MiB PSRAM (ROM-direct image at 0x0)
llgo build -force-esp-clang -target=esp32s3-psram -tags nethttpomithttp2 -obin -o app-s3.bin .

# ESP32-S31 (32 KiB stack, IDF bootloader app at 0x20000; DROM moves
# allow-listed read-only tables to flash)
llgo build -force-esp-clang -target=esp32s31-f-flash -tags creds_local,nethttpomithttp2 -obin -o app-s31.bin .
```

`-tags nethttpomithttp2` omits the HTTP/2 closure, which is not needed for
the plain HTTP smoke and keeps the image/SRAM within budget; C3 additionally
uses `wifiarena48k` to give the Go heap the larger SRAM arena budget. On S3, the
plain `esp32s3` target does not have enough internal SRAM for the full
`net/http` closure; use `esp32s3-psram` (the same target used by the S3 WiFi
probe). The C3 image is still larger than the default 1 MiB factory partition:
on a 4 MiB C3 board, flash a bootloader configured for 4 MiB flash and a
partition table with a large enough factory partition before writing `app.bin`
at `0x10000`; restore the original flash backup after testing. For hardware
credential builds add `,creds_local` to the build tags (the file is
gitignored). On S3 the PSRAM target initializes the octal PSRAM at boot and
uses it for the Go heap; flash the `-obin` image at offset `0x0` and restore
the original flash afterward.
