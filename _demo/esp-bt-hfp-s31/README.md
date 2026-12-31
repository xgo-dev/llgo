# esp-bt-hfp-s31

ESP32-S31 HFP Hands-Free client probe: enables Bluedroid HFP client,
optionally connects to an audio gateway at `peerAddr` (edit to the phone's
BD address; zero only enables the profile), and prints connection, call,
indicator, and SCO audio events.

## Build and flash

```bash
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash at `0x10000`. SCO audio is 8 kHz S16 LE mono CVSD PCM over HCI.

## Expected output

```
=== esp32s31 baremetal HFP hands-free client ===
PASS bt.Init ...
PASS hfpclient.Enable ...
READY HFP client ...
```
