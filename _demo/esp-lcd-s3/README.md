# esp-lcd-s3

ESP32-S3 ST7789 240×240 SPI display probe: initializes the panel and draws
a few rectangles/fills. Wire MOSI=11, SCLK=12, CS=10, DC=13, RST=14
(3.3 V logic). Without a panel the command sequence still runs and prints
`done`.

## Build and flash

```bash
llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash at `0x0`.

## Expected output

```
esp-lcd-s3: start
...
esp-lcd-s3: done
```

With a panel wired, it shows a red rectangle on a black background.
