# esp-sleep-c3

ESP32-C3 deep-sleep probe: arms a 5 s RTC timer, enters deep sleep, and
after wake reports the reset/wake cause plus a boot counter kept in the
8 KiB RTC retention memory. Each boot arms the timer again.

## Build and flash

```bash
llgo build -target esp32c3-flash -obin -o app.bin .
```

Flash at `0x10000`. Use the UART0/USB console to watch successive wakes.

## Expected output

```
esp-sleep-c3: rtc sleep + timer wakeup, no esp-idf
boot: reset_cause=... wake_cause=... (...)
retention: boots=... of 8192 bytes
rtc: slow_hz=... ticks=...
CHECK timer wake ok (RTC timer elapsed during deep sleep)
entering deep sleep: timer=5s
```
