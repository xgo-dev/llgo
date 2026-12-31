# esp-bt-spp-client

ESP32-S31 SPP client battery: connects to an SPP server (pair with
`_demo/esp-bt-spp-server` on a second S31 board), streams a 25 × 512 B
pattern and verifies the echo byte-for-byte, then holds a 60 s ping window.

## Build and flash

```bash
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Edit `peerMAC` (MSB first) to the server's BD address. On a Linux BlueZ
bench peer, keep page scan enabled (`hciconfig hci0 piscan`). Flash at
`0x10000`.

## Expected output

```
=== esp32s31 baremetal SPP client battery ===
PASS bt.Init ready=true
PASS profile up, running the connect battery
ATTEMPT 1 PASS connected handle=...
ATTEMPT 1 PASS echo true / 25 chunks ...
DONE
```
