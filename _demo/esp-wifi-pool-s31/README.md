# esp-wifi-pool-s31

ESP32-S31 SRAM pool stress probe (the xiaozhi allocation shape): brings up
WiFi STA, associates, and loops scan + TCP churn while driving the blob's
internal TX-eb allocation pattern through `wifi.SramProbe`, printing pool
watermarks and allocation failures.

## Build and flash

```bash
llgo build -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Copy `creds_local.go.example` to `creds_local.go` (gitignored) and set the
AP credentials and `churnAddr`. Flash at `0x10000`.

## Expected output

```
=== esp32s31 SRAM pool stress probe ===
PASS wifi associated, pool: ...
...
PASS sram pool stress: 0 alloc fails
```

Any `[sram] EXHAUSTED` line or non-zero failure count indicates the 60 KiB
WiFi SRAM pool starved.
