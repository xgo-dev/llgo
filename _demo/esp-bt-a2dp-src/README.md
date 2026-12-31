# esp-bt-a2dp-src

ESP32-S31 A2DP source: encodes and streams a synthetic 440 Hz stereo tone
(no audio file or I2S input) to a Bluetooth speaker/headset.

## Build and flash

```bash
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Edit `peerMAC` in `main.go` (MSB first, the sink's BD address; the bench
peer is the pi4 `hci0`). Flash at `0x10000`.

## Expected output

```
=== esp32s31 baremetal A2DP source (pkg/esp/bt/a2dpsrc) ===
PASS profile up, connecting
PASS connected, handle ...
PASS config set: ... Hz stereo
PASS media started, streaming ... s of tone
=== A2DP source session complete ===
```
