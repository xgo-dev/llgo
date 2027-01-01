# esp-audio-loop-s31

End-to-end audio loop on the ESP32-S31 Function-CoreBoard-1:

```
mic (I2S RX, 16 kHz mono, 20 ms frames)
  -> RMS VAD (threshold 80; raw mic noise RMS ~10)
  -> Opus encode (16 kHz mono, 24 kbps, complexity 5)
  -> Opus decode
  -> speaker (I2S TX, 16 kHz stereo duplicate, NS4150B PA GPIO 57)
```

The ES8311 analog microphone bias/ADC needs about one second to settle
after RX starts. The demo listens for up to 6 seconds; if no speech crosses
the RMS threshold it falls back to a synthesized 1 s 440 Hz tone so the
Opus encode/decode/playback half can still be verified without someone
speaking. Captured speech (or the fallback tone) is recorded until 300 ms
of silence or 2 s, encoded to Opus packets, decoded back to PCM, and played
in real time.

Build:

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32s31-flash -obin -o audio-loop-s31.bin .
```

On the board the console ends with `audio-loop: DONE` and prints the
capture RMS/peak, packet count/bytes, and decoded duration.

## Board note

The demo allocates its capture/playback buffers before creating the I2S
channel objects and closes each channel before the next allocation-heavy
phase. This avoids a dev-runtime issue observed on this branch where a
long-lived Go heap object's fields (the i2s channel handle) were overwritten
after subsequent Go heap allocations. The Opus codec states use the
package's dedicated 48 KiB `_sbrk` pool on links without the radio's
malloc wrapper.
