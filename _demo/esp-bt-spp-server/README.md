# esp-bt-spp-server

ESP32-S31 SPP server: listens on SCN 1 as `llgo-spp-server`, makes the
board discoverable, and echoes every byte received on an accepted connection
forever. Pair with `_demo/esp-bt-spp-client` on another board.

## Build and flash

```bash
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash at `0x10000`.

## Expected output

```
=== esp32s31 baremetal SPP server (SCN 1) ===
PASS bt.Init ready=true
PASS discoverable: page scan on, waiting for a peer (forever)
PASS peer connected handle=... addr=...
```
