# esp-dac-s3

ESP32-S3 register-level DAC probe: enables both RTC DAC channels
(GPIO17/18), writes a ramp, and reads the code back from the RTC_IO
`PAD_DAC` register. Measure GPIO17/18 with a scope or jumper to an ADC pin
to observe the analog voltage.

## Build and flash

```bash
llgo build -target esp32s3 -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash at `0x0`.

## Expected output

```
esp-dac-s3: start
dac ch 0 write 0 readback 0
dac ch 0 write 64 readback 64
...
dac ch 1 write 255 readback 255
esp-dac-s3: done
```
