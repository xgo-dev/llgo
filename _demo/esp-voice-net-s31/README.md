# esp-voice-net-s31

End-to-end voice + network demo on the ESP32-S31 Function-CoreBoard-1.
It combines the `esp-voice-loop-s31` audio pipeline with the S31 WiFi STA,
TLS, and WebSocket clients:

```
mic (ES8311, I2S RX, 16 kHz mono)
  -> WakeNet (512-sample chunks, "wn9_nihaoxiaozhi_tts")
  -> VAD record
  -> Opus encode (16 kHz mono, 24 kbps)
  -> WebSocket binary frame to peer:18082 (echo)
  -> Opus decode
  -> speaker (I2S TX, PA GPIO 57)
  -> re-arm WakeNet for the next cycle
```

Unattended runs use the embedded `你好小智` utterance when the microphone
does not detect a wake word, and a synthesized 440 Hz tone when the record
window contains no speech. The demo runs two cycles and ends with
`voice-loop: DONE`.

## Build

The demo uses the dedicated `esp32s31-f-flash-voice` target. It inherits
`esp32s31-f-flash` (the plain flash profile with the 60 KiB WiFi arena) and
raises only the main C stack from 8 KiB to 32 KiB: Opus SILK/CELT encode
frames use more than 8 KiB, which otherwise silently overflows into the Go
heap on the tightly packed radio memory layout. The BT/BLE coex
`esp32s31-f-flash-radio` target keeps its 144 KiB OSAL arena and 8 KiB
stack and is not used by this WiFi-only voice demo.

The WiFi credentials live in the gitignored `creds_local.go` (copy
`creds_local.go.example` and keep its `//go:build creds_local` line):

```sh
cp creds_local.go.example creds_local.go
# edit wifiSSID / wifiPass
LLGO_ROOT=$PWD/../.. llgo build -tags creds_local -force-esp-clang \
  -target=esp32s31-f-flash-voice -obin -o voice-net-s31.bin .
```

Without `creds_local.go`, the package builds with empty credentials for
compile-only checks.

## Network peer

The demo expects a TLS HTTP server at `192.168.1.101:19443` and a WebSocket
binary echo server at `192.168.1.101:18082`. The TLS path is exercised once
with a small HTTP request before the WebSocket handshake. Only the peer
address is compiled in; no credentials are committed.

## Partition table and model

The S31 boots from `ota_0` at `0x20000`; the WakeNet model container lives
at `srmodels@0x820000`:

- `0x8000`: partition table (4 KiB)
- `0x20000`: `ota_0` app (4 MiB)
- `0x820000`: `srmodels` data partition (4 MiB)

Back up these ranges before flashing and restore them after testing.
`partitions.csv` is the matching layout; the model container is generated
separately with the esp-sr model packer.

```sh
PORT=/dev/cu.usbmodem2101
esptool --chip esp32s31 -p $PORT write-flash 0x8000 partition-table.bin
esptool --chip esp32s31 -p $PORT write-flash 0x820000 srmodels.bin
esptool --chip esp32s31 -p $PORT write-flash 0x20000 voice-net-s31.bin
```

Use `flock /tmp/s31-board.lock` when sharing the board with other tests.

## Memory layout

- PSRAM `[0, 1 MiB)`: WakeNet model container.
- PSRAM `[1 MiB, 5 MiB)`: shared C `_sbrk` heap for WakeNet, Opus codec
  states, and TLS (the radio link's strong `__wrap__sbrk` prefers this
  window when PSRAM is present).
- PSRAM from 5 MiB: Go collector heap; the top 1 MiB is `.psram_bss`.
- Internal SRAM: 60 KiB `.wifiarena`, 32 KiB `.stack`, and the remaining
  ~74.6 KiB as the SRAM Go heap segment.
