# esp-a2dp-sink-s31

ESP32-S31 Function-CoreBoard-1 classic-Bluetooth A2DP sink probe. It brings
up Bluedroid, enables the AVRCP controller and A2DP sink, advertises as
`llgo-a2dp-sink` (discoverable), accepts a connection from an A2DP source,
drains the decoded SBC PCM ring (`a2dpsink.Read`), and prints events plus
`received` / `delivered` / `dropped` byte counters and PCM RMS/peak every
2 seconds.

The PCM ring is 32 KiB and lives in PSRAM (`.psram_bss`); the data callback
never blocks. The probe drains it continuously (non-blocking `Read`) and
computes simple RMS/peak statistics. Playback to the board's ES8311/I2S
speaker is the next consumer of the same `Read` stream; this demo focuses on
the Bluetooth link, SBC decode, and PCM delivery path.

## Build and flash

```sh
cd _demo/esp-a2dp-sink-s31
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target esp32s31-f-flash-radio \
  -obin -o a2dp-sink-s31.bin .
```

Use the `-radio` target: the plain `esp32s31-f-flash` layout leaves the
Bluedroid OSAL arena too small for classic BT controller init (`btdm alloc
FAIL 6360`). The S31 target boots from `ota_0` at `0x20000` (4 MiB partition
on the board). Back up the affected flash range first and restore it after testing.
Use `flock /tmp/s31-board.lock` when sharing the board. Flash with:

```sh
esptool --chip esp32s31 -p /dev/cu.usbmodem2101 \
  write-flash 0x20000 a2dp-sink-s31.bin
```

Expected console markers:

```
=== esp32s31 baremetal A2DP sink ===
a2dp: bt init ok backend = bluedroid
a2dp: READY name = llgo-a2dp-sink waiting for a source
a2dp: EVT connected handle= ... addr= ...
a2dp: EVT audio cfg rate= 44100 channels= 2
a2dp: EVT audio state= 1
a2dp: stats recv= ... deliv= ... drop= ...
```

## Source peer

Any A2DP source works: a phone/laptop, or a Linux host with BlueZ and
PulseAudio/PipeWire (pair `llgo-a2dp-sink`, select it as the audio output,
then play audio). For example on the pi4:

```sh
bluetoothctl --timeout 20 scan on
bluetoothctl pair <sink-bd-addr>
bluetoothctl trust <sink-bd-addr>
bluetoothctl connect <sink-bd-addr>
pactl set-default-sink bluez_sink.<addr-dashed>.a2dp_sink
paplay test.wav
```

## Limitations

- No I2S/ES8311 playback in this probe; it verifies the Bluetooth A2DP
  connection, SBC decode, and decoded PCM delivery through the ring.
- A2DP has one global Bluedroid callback, so do not enable `a2dpsrc` and
  `a2dpsink` in the same firmware.
- The image uses `esp32s31-f-flash-radio` (hard-float ABI plus the larger
  OSAL arena needed by classic BT).
