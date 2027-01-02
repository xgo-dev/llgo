# esp-voice-loop-s31

Wake word -> record -> Opus round trip -> speaker playback on the ESP32-S31
Function-CoreBoard-1.

```
mic (ES8311, I2S RX, 16 kHz mono)
  -> WakeNet (512-sample chunks, "wn9_nihaoxiaozhi_tts")
  -> DETECTED
  -> record after wake: RMS VAD, 300 ms silence or 2 s maximum
  -> Opus encode (16 kHz mono, 24 kbps) -> Opus decode
  -> speaker (I2S TX, 16 kHz stereo duplicate, NS4150B PA GPIO 57)
  -> re-arm WakeNet for the next cycle
```

The demo runs two cycles. For unattended verification:

- If the microphone does not hear the wake word within the 4 s listen
  window, the embedded 16 kHz mono `你好小智。小智小智。` utterance is fed to
  WakeNet so the rest of the pipeline still runs.
- If no speech crosses the VAD threshold after the wake word, a synthesized
  1 s 440 Hz tone is used for the Opus/playback half.

The console prints `voice-loop: DETECTED source=...`, the record/Opus stats
per cycle, and ends with `voice-loop: DONE`.

## Build

`esp32s31-f-flash` is required: the ESP-SR WakeNet kernels use the S31
hard-float ABI (`esp32s31.f`). The demo links the hard-float Opus archive
from `pkg/esp/internal/opus/_lib-f`.

```sh
cd _demo/esp-voice-loop-s31
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32s31-f-flash \
  -obin -o voice-loop-s31.bin .
```

## Partition table and model

The S31 target boots a second-stage app from `ota_0` at `0x20000`; the
wake-word model container lives in a data partition labelled `model` or
`srmodels`. Use the 16 MB layout in `partitions.csv`:

- `0x8000`: partition table (4 KiB)
- `0x20000`: `ota_0` app (4 MiB)
- `0x820000`: `srmodels` data partition (4 MiB)

Generate the partition table with ESP-IDF's `gen_esp32part.py`, run from the
IDF Python environment (it imports IDF tooling such as `rich_click`):

```sh
python3 $IDF_PATH/components/partition_table/gen_esp32part.py \
  partitions.csv partition-table.bin
```

Write the partition table, the app, and the `srmodels.bin` container
(produced by esp-sr's `pack_model.py`, for example the
`wn9_nihaoxiaozhi_tts` model). Back up the affected flash ranges first and
restore them after testing.

```sh
PORT=/dev/cu.usbmodem2101
esptool --chip esp32s31 -p $PORT write-flash 0x8000 partition-table.bin
esptool --chip esp32s31 -p $PORT write-flash 0x820000 srmodels.bin
esptool --chip esp32s31 -p $PORT write-flash 0x20000 voice-loop-s31.bin
```

The model container is not part of the repository; keep it in an artifacts
directory or generate it from the esp-sr model packer.

## Memory

The S31 PSRAM layout used by the runtime is fixed: the first 1 MiB holds
the srmodels container, `[1 MiB, 5 MiB)` is the espsr newlib sbrk arena, and
the Go collector heap starts at 5 MiB. Opus codec states use the package's
dedicated 48 KiB `_sbrk` pool on links without the radio's malloc wrapper.
The board serial console is `/dev/cu.usbmodem2101`; use
`flock /tmp/s31-board.lock` when sharing the board with other tests.
