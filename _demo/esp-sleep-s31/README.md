# esp-sleep-s31

ESP32-S31 PMU sleep probe: on a cold boot measures four 200 ms light
sleeps (LP timer ticks vs frozen SYSTIMER), then loops in deep sleep with a
5 s LP timer and EXT1 wake on GPIO4 (active low, pulled up). Each boot
reports the reset/wake cause and retention boot count.

## Build and flash

```bash
llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash at `0x10000`.

## Expected output

```
esp-sleep-s31: pmu sleep + wake sources, no esp-idf
boot: reset_cause=... wake_cause=... (...)
light sleep test: timer=200ms x 4
light[0] lp_ticks=... sleep_ms~=200 go_clock_ms=...
...
entering deep sleep: timer=5s gpio=GPIO4 low
```

Ground GPIO4 during deep sleep to trigger the GPIO wake path.
