# esp-camera-s3

ESP32-S3 DVP camera init/capture probe using `pkg/esp/camera`:
D0..D7 = GPIO4,5,6,7,15,16,17,18; VSYNC=3, DE=2, PCLK=1, XCLK=0.
With no sensor wired the capture returns `ErrTimeout`; an 8-bit DVP sensor
with its SCCB/format configured separately captures one 320×240 raw frame
into the static buffer.

## Build and flash

```bash
llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash the raw ROM image at `0x0`.

## Expected output

```
esp-camera-s3: start
...
esp-camera-s3: done
```

On a board without a camera, expect a clear capture timeout rather than a
hang.
