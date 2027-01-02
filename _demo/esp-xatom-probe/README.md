# esp-xatom-probe

Bare-metal probe for the xatom ESP32-S3 board (16 MB quad flash, 8 MB octal
PSRAM). It uses `pkg/esp/xatom` for board power hold and pin bring-up, then
walks the board's peripherals through the existing drivers:

1. GPIO39 power hold, PA GPIO41 off, button GPIO5 input and one WS2812 pixel on
   GPIO40 (the strip has four pixels; one Send fits the RMT channel limit);
2. I2C1 SDA3/SCL2 at 400 kHz: read-only AXP2101 probe (chip ID `0x4A`, status
   registers `0x00/0x01`, ADC enable `0x30`, battery voltage `0x34/0x35`, SOC
   `0xA4`) and QMI8658 probe (`WHO_AM_I = 0x05`, init sequence, two accel/gyro
   samples);
3. ML307Y on UART1 TX43/RX44 115200 with DTR GPIO21 and supply enable GPIO45:
   power-on/init plus `AT`, `ATI`, `AT+GMR`, `AT+CPIN?`, `AT+CSQ`, `AT+CEREG?`;
4. CEM5861G-M11 radar on UART2 TX17/RX18 115200: wait up to 3 s for one target
   report (a timeout line is normal when no frame is present);
5. button GPIO5 watch for 2 s, printing press/release transitions.

The probe never writes the PMIC or flash. Every step prints one line or one
group of lines prefixed `xatom-probe:` so a serial capture identifies which
device answered.

## Build

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang \
  -target=esp32s3-psram -obin -o /tmp/xatom-probe.bin .
```

The stock `esp32s3-psram` target matches the xatom hardware (16 MB flash +
8 MB octal PSRAM); no new target is needed. Host tests for the pure formatting
and LED-symbol helpers run with:

```sh
env -u LLGO_ROOT go test ./...
```

## Expected output

On a healthy xatom board (pin/board wiring verified by `hardware.zh.md`):

```
xatom-probe: begin
xatom-probe: power hold ok (GPIO 39 )
xatom-probe: amp init ok (GPIO 41 off)
xatom-probe: button init ok (GPIO 5 )
xatom-probe: led ok (GPIO 40 pixels 4 )
xatom-probe: i2c open ok SDA 3 SCL 2
xatom-probe: axp2101 chip id=0x4a OK
xatom-probe: axp2101 status raw00=.. raw01=.. battery=.. vbus=.. charging=.. flow=.. phase=..
xatom-probe: axp2101 regs adc_en=0x.. vbat_hi=0x.. vbat_lo=0x.. vbat_raw=.. soc=0x..
xatom-probe: axp2101 battery present=.. charging=.. mv=.. mv_valid=.. percent=.. percent_valid=..
xatom-probe: qmi8658 who_am_i=0x05 OK
xatom-probe: qmi8658 init ok
xatom-probe: qmi8658 sample 0 status=0x.. accel= .. .. .. gyro= .. .. ..
xatom-probe: ml307 open power=GPIO 45 dtr=GPIO 21 uart 1 tx= 43 rx= 44 baud= 115200
xatom-probe: ml307 init ok
xatom-probe: ml307 AT -> OK
xatom-probe: ml307 ATI -> ...
...
xatom-probe: radar timeout (no target frame)     # or radar target 0 ...
xatom-probe: button initial pressed= false (watch 2s for GPIO 5  events)
xatom-probe: button final pressed= false
xatom-probe: done
```

On the S3 emulator (`esp-emu --chip esp32s3 --firmware /tmp/xatom-probe.bin
--console usb-jtag --timeout 35s`) there are no board I2C/UART devices: the
AXP/QMI probes report I2C NAK, the modem reports timeout, and the radar
reports timeout, while the GPIO/LED/board steps and `xatom-probe: done`
complete without panic.

## Hardware notes / flashing

- The xatom board keeps power through GPIO39; `HoldPower` is the first action
  in `main`.
- The original xatom flash backup (16 MB) is at
  `/Users/ma6174/.aimux/sessions/2026-10-29/xatom_152752/artifacts/xatom-flash-16mb.bin`.
  Its partition table has `ota_0` at `0x400000` (6 MB), `ota_1` at `0xa00000`
  (6 MB), `model` at `0x10000` (3.625 MB), plus nvs/otadata/phy_init. Do not
  overwrite bootloader/partition table/otadata/model during bring-up; back up
  the whole 16 MB (or at least the app slot being written), write the probe to
  the verified active app slot, and restore + `cmp` afterward.
- ML307Y takes several seconds to answer after power-on; the probe prints an
  explicit timeout if the module is absent or not wired.
