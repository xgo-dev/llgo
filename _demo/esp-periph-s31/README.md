# esp-periph-s31: LEDC + PCNT + RMT baremetal smoke test

Runs the register-level `pkg/esp/ledc`, `pkg/esp/pcnt` and `pkg/esp/rmt`
backends on an ESP32-S31 with no ESP-IDF, no FreeRTOS and no C glue. Both
checks loop their signals back through the pad itself, so no external wiring
is needed.

## What it does

- **LEDC + PCNT**: LEDC timer 0 drives GPIO4 with a 1 kHz, 10-bit PWM and
  channel 0 is armed at 50% duty (512/1024). PCNT unit 0 channel 0 takes GPIO4
  as its pulse input and counts rising edges. The measurement window is an RMT
  symbol train: eight 2-half symbols of 32767 ticks each last 524272 RMT ticks
  (52.4272 ms at the fixed 10 MHz RMT tick), so the expected edge count is
  ~52. The demo also reads LEDC's active duty back (512).
- **RMT TX/RX loopback**: TX0 and RX0 are both routed to GPIO5. The demo sends
  three symbols (1/2/3 us high, same low), receives them back and checks the
  summed high duration is 60 ticks. RX is armed by `ConfigureRX`, so the
  single-threaded sequence Configure→Send→Receive observes the transmission;
  the receiver stops on its 100 us idle threshold and the last trailing low
  half reads as 0.

## Build and flash

```
llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
esptool --chip esp32s31 -p /dev/cu.usbmodem1101 --baud 921600 \
    --after hard-reset write-flash 0x10000 app.bin.bin
```

The demo is in the `dev/test_esp_demos.sh` build matrix as
`esp-periph-s31:esp32s31-flash`.

## Observed board output

```
esp-periph-s31: ledc + pcnt + rmt, no esp-idf
ledc timer ok freq=1000 res=10
ledc channel0 ok gpio=4
ledc duty armed=512
pcnt unit0 ch0 started edge_gpio=4
pcnt window_ticks=524272 window_ms=52
ledc duty readback=512
pcnt count=53 expected~=52
pcnt count ok
pcnt deinit ok
ledc stop ok
rmt tx0/rx0 configured loopback_gpio=5
rmt sent symbols=3
rmt recv n=3
rmt sym0 d0=10 l0=1 d1=10 l1=0
rmt sym1 d0=20 l0=1 d1=20 l1=0
rmt sym2 d0=30 l0=1 d1=0 l1=0
rmt high_ticks=60 low_ticks=30
rmt loopback ok
esp-periph-s31: done
```
