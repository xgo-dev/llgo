# esp-bt-a2dpsink

ESP32-S31 A2DP sink + AVRCP controller probe: advertises as
`llgo-a2dp-sink`, accepts audio from a phone or another A2DP source, drains
the decoded PCM ring, and prints AVRCP/audio events. The reader loop is the
shape an I2S output pump uses.

## Build and flash

```bash
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash at `0x10000`; pair the source with the board and start playing.

## Expected output

```
=== esp32s31 baremetal A2DP sink + AVRCP controller ===
READY sink, waiting for an A2DP source
...
```

PCM bytes received are reported in the periodic stats line; AVRCP commands
from the source appear on the console.
