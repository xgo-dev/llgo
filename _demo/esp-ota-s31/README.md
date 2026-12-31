# esp-ota-s31: ESP32-S31 OTA firmware update demo

Demonstrates `pkg/esp/ota` on the ESP32-S31 flash target with the ESP-IDF
second-stage bootloader. The default build is **v1**: it brings up WiFi as a
station, downloads a corrupted image to confirm `pkg/esp/ota` rejects it
without touching otadata, then downloads a valid v2 image into the inactive
`ota_1` partition, switches the boot selection and resets the chip. The
**v2** build prints its running slot/status, calls `ota.MarkAppValid` and
exits.

## Partition table

The board's flash is 16 MiB. The bootloader at `0x2000` and the partition
table at `0x8000` are flashed by hand; the two OTA slots are 4 MiB each and
64 KiB-aligned:

```
# Name,     Type, SubType,  Offset,   Size
nvs,        data, nvs,      0x9000,   0x6000
phy_init,   data, phy,      0xf000,   0x1000
otadata,    data, ota,      0x10000,  0x2000
ota_0,      app,  ota_0,    0x20000,  0x400000
ota_1,      app,  ota_1,    0x420000, 0x400000
```

Generate a partition table image from this CSV (with `gen_esp32part.py` or
esptool's partition tooling) and flash it at `0x8000`; leave `otadata`
erased (`0xFF`). Because the demo uses `ota_0`/`ota_1` without a factory
partition, the bootloader initially boots `ota_0` and seeds otadata.

## Build

From this directory (the llgo checkout must be at `../..`; run
`go build -o llgo.local ./cmd/llgo` in the checkout if `llgo.local` is
missing):

```
LLGO_ROOT=<llgo checkout> <llgo checkout>/llgo.local build \
    -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -o app-v1.bin .
LLGO_ROOT=<llgo checkout> <llgo checkout>/llgo.local build \
    -target esp32s31-f-flash -goroutine-stack-size 8192 -obin -tags ota_v2 -o app-v2.bin .
```

The `-f` target is the WiFi/bluedroid-capable S31 flash variant used by the
other S31 WiFi demos (its `zaamo` extension is required by the bluedroid OSAL
glue). Each command prints an ELF (`app-v1.bin.elf`) and the application
image (`app-v1.bin.bin`). Copy `app-v2.bin.bin` to the HTTP server as
`app-v2.bin`, and make `app-bad.bin` by corrupting a copy (for example
flipping a byte inside the image body) so the download succeeds but the
image validation fails.

The demo's runtime banner (`OTA-DEMO boot v1` / `v2`) comes from the build
tag. The app descriptor's `version` field is the target's static `"1.0.0"`
for both builds (`targets/device/esp/esp32s31-flash-appdesc.c`), so the
status printout shows the descriptor version as `1.0.0`; the v1/v2
distinction is the Go build tag.

## Credentials and server

Copy `creds_local.go.example` to `creds_local.go` (gitignored) and set the
WiFi SSID/password and the Mac's LAN IP/port. Serve the images from the Mac
on that IP:

```
mkdir -p fw
cp app-v2.bin.bin fw/app-v2.bin
cp app-v2.bin.bin fw/app-bad.bin
python3 - <<'PY'
p = 'fw/app-bad.bin'
b = bytearray(open(p, 'rb').read())
b[len(b)//2] ^= 0xFF   # corruption inside the image body
open(p, 'wb').write(b)
PY
(cd fw && python3 -m http.server 8000 --bind 0.0.0.0)
```

The demo requests:

- `GET http://<mac-ip>:8000/app-bad.bin` -> must fail with a `pkg/esp/ota`
  image validation error (`image checksum` / `image SHA-256`) and leave
  otadata untouched.
- `GET http://<mac-ip>:8000/app-v2.bin` -> writes `ota_1`, validates and
  reads back the image, writes the otadata selection, then resets.

## Flash and run

```
esptool --chip esp32s31 -p /dev/cu.usbmodem2101 --baud 921600 \
    write_flash 0x8000 partition-table.bin \
                0x10000 otadata.bin \
                0x20000 app-v1.bin.bin
```

(`otadata.bin` is a 0x2000-byte file of `0xFF`.) The bootloader at `0x2000`
stays untouched. Capture the board's console to see the v1 OTA flow, the bad
image rejection, the v2 boot banner and `OTA-DEMO v2 PASS`. Resetting again
boots v2; building v2 with `-tags ota_v2_noconfirm` leaves `MarkAppValid`
out, which shows whether the board's bootloader rolls the unconfirmed image
back on the next reset.

## Status and rollback notes

`pkg/esp/ota` writes the new otadata entry with state `NEW`. If the
bootloader was built with `CONFIG_BOOTLOADER_APP_ROLLBACK_ENABLE`, the first
boot changes it to `PENDING_VERIFY`; the application must call
`MarkAppValid` before rebooting, otherwise the next boot marks it `ABORTED`
and falls back to the previous slot. Without rollback, the new slot boots
normally whether or not `MarkAppValid` is called.

HTTPS is supported through `pkg/esp/tls` by passing an `ota.Config` whose
`TLS` field carries either `RootCAs` (PEM) or `InsecureSkipVerify`. This
demo uses plain HTTP on the local network.
