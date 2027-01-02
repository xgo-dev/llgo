# esp-http-dev

ESP32-C3 bare-metal smoke for the Go standard library `net` and `net/http`
packages over the lwIP glue.

The program joins a WiFi access point, starts an HTTP server on `:8080`
(`hello-from-c3\n`), and performs an HTTP GET against a LAN server at
`peerURL` (`192.168.1.101:18081` by default).

## Build

Copy `creds_local.go.example` to `creds_local.go` (gitignored), fill in the
SSID and passphrase, and build with `-tags creds_local` (the default build uses
placeholder credentials):

```sh
llgo build -force-esp-clang -target=esp32c3-flash-basic -obin -o app.bin .
```

The image includes the full Go `net/http` closure and is larger than the
default 1 MiB factory partition. On a 4 MiB C3 board, flash a bootloader
configured for 4 MiB flash and a partition table with a large enough factory
partition before writing `app.bin` at `0x10000`; restore the original flash
backup after testing.
