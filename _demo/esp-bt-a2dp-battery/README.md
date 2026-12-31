# esp-bt-a2dp-battery

ESP32-S31 A2DP link-establishment battery: repeatedly establishes an A2DP
session against the bench sink (`peerMAC` in `main.go`), runs a short media
smoke, and reports the pass rate. The peer must be a discoverable A2DP sink
(for example a BlueZ/pulseaudio sink on a Raspberry Pi).

## Build and flash

```bash
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Edit `peerMAC` (MSB first) to the sink BD address. Flash at `0x10000`.

## Expected output

```
=== esp32s31 baremetal A2DP connect battery ===
PASS bt.Init ready=true
PASS profile up, running the connect battery
ATTEMPT 1 PASS session req=... ...
VERDICT: PASS (>=80%)
```
