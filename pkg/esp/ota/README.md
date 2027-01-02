# pkg/esp/ota — over-the-air application updates

`pkg/esp/ota` updates the firmware of ESP32 targets that boot through the
ESP-IDF second-stage bootloader (`esp32c3-flash`, `esp32s3-psram-flash` and
`esp32s31-flash`). It
streams a new application image from an HTTP or HTTPS URL into the inactive
OTA partition, validates it while writing, switches the boot selection in
otadata, and reboots into it.

The plain `esp32s3` target runs directly from ROM with no bootloader or
partition table, so it has neither OTA slots nor otadata. Use the
`esp32s3-psram-flash` target (bootloader at 0x0, app in an OTA slot) for S3
OTA; other unsupported targets return `ErrUnsupported` from `Restart` and
`ErrNoOTA*` from `Update`/`GetStatus`.

## API

| Operation | API |
|---|---|
| Download, validate, write inactive slot, select it | `Update(dev, url, cfg)` |
| Update and reboot | `UpdateAndRestart(dev, url, cfg)` |
| Reboot into the selected slot | `Restart()` |
| Running partition / next update slot | `RunningPartition(dev)`, `NextUpdatePartition(dev)` |
| Partition layout (otadata, ota_0, ota_1, factory) | `FindLayout(dev)` |
| Current OTA state and running app descriptor | `GetStatus(dev)` |
| Confirm or reject the running OTA app | `MarkAppValid(dev)`, `MarkAppInvalid(dev)` |
| Read or validate a partition's image | `ReadAppDesc(dev, p)`, `ValidatePartition(dev, p)` |
| Flash device | `DefaultDevice()` (returns `pkg/esp/internal/flash.Device`) |

`Update` returns a `Result` with the running partition, the target partition,
the validated `ImageInfo` (length, chip id, entry address, `AppDesc` and
SHA-256) and the written otadata sequence number. `GetStatus` reports the
running partition and descriptor, the active otadata sector and state, and the
inactive slot the next update would use.

Every error wraps a sentinel (`ErrBadImage`, `ErrImageTooLarge`,
`ErrChipMismatch`, `ErrFlashModeMismatch`, `ErrShortRead`, `ErrTrailingData`,
`ErrVerifyFailed`, `ErrHTTPStatus`, `ErrHTTPProtocol`, `ErrInvalidURL`,
`ErrTooManyRedirects`, `ErrNoOTAData`, `ErrNoOTAApp`, `ErrNoInactiveSlot`,
`ErrNoOTASelection`, `ErrInvalidPartition`, `ErrInvalidArg`, `ErrUnsupported`)
so callers classify failures with `errors.Is`.

## Update flow

1. Find the partition table at `0x8000` and locate otadata, the OTA app slots
   and the optional factory partition.
2. Derive the running partition from otadata exactly like the bootloader: the
   valid selection entry with the higher sequence number wins;
   `slot = (ota_seq - 1) % ota_app_count`. With no valid entry the bootloader
   uses factory when present, else `ota_0`.
3. Pick the inactive OTA slot (from factory, `ota_0`; from `ota_0`, `ota_1`;
   from `ota_1`, `ota_0`).
4. Serve `GET <url>` with `Connection: close` (following up to 5 redirects)
   and parse the response body as the image. C3 and S31 stream it straight
   into the target partition; the ESP32-S3 OTA target first stages it in
   16 KiB chunks in the PSRAM-backed heap, validates the complete image, then
   programs the target partition. Sector erase happens lazily, once per
   4 KiB sector the image reaches.
5. Validate the image: magic/segment count/`hash_appended` header, chip id,
   segment lengths and bounds, first-segment `esp_app_desc` (magic, MMU page
   size, SPI flash mode), flash-mapped segment alignment
   `(partition_offset + data_offset) % page_size == load_addr % page_size`,
   XOR checksum, and the appended SHA-256 over the header, segments and
   checksum block.
6. Verify the HTTP body ended exactly at the image end (no trailing bytes,
   no premature EOF against Content-Length, terminal chunk present).
7. Read the target partition back through `ValidatePartition` and compare
   length, SHA-256 and chip id with the download.
8. Only then write a new otadata entry selecting the target slot with state
   `NEW`, placed in the inactive otadata sector with a sequence number above
   the active one. If the active entry already selects the target slot it is
   rewritten in place. When the sequence would reach `0xFFFFFFFF` (the
   erased-entry sentinel) the numbering restarts at the target slot's base
   value and the old active entry is rewritten as the erased entry, so the
   small sequence wins; a power loss before that erase keeps the old
   selection active.

A failure at any step before 8 leaves otadata untouched, so the bootloader
keeps booting the previous firmware. A failed download may leave partial data
in the inactive slot; it is neither selected nor booted.

## Application image format

`Update` expects the application image produced by `llgo build -obin` (the
`.bin` output): a 24-byte ESP image header, 8-byte segment headers and data,
the 16-byte-aligned checksum block, and the appended 32-byte SHA-256. The
image must have `hash_appended` set; an image without it is rejected because a
truncated transfer could not be detected.

The parser understands `esp32c3-flash`, `esp32s3-psram-flash` and
`esp32s31-flash` images: C3/S3 images carry DROM/IROM segments at
`0x3C000000`/`0x42000000`; S31 images carry flash-mapped segments in the
unified `0x40000000` window. Segment alignment is checked against the MMU
page size in the app descriptor (64 KiB on C3/S3, 32 KiB on S31), using the
target partition's absolute flash offset. The target partition offset must therefore be a multiple of the MMU
page size (the examples below use 64 KiB alignment for both chips).

## Partition table

The partition table at `0x8000` must contain an `otadata` data partition and
two OTA app slots. A factory partition is optional: without one, the
bootloader initially boots `ota_0` and seeds otadata. Example for a 16 MiB
S31 module (`nvs` and `phy_init` are optional; `ota_0`/`ota_1` start on
64 KiB boundaries):

```
# Name,     Type, SubType,  Offset,   Size
nvs,        data, nvs,      0x9000,   0x6000
phy_init,   data, phy,      0xf000,   0x1000
otadata,    data, ota,      0x10000,  0x2000
ota_0,      app,  ota_0,    0x20000,  0x400000
ota_1,      app,  ota_1,    0x420000, 0x400000
```

For a 4 MiB C3 module (the C3 bootloader is at `0x0`, the partition table
at `0x8000`) two `0x1f0000` app slots fit from `0x20000` to `0x400000`:

```
# Name,     Type, SubType,  Offset,   Size
nvs,        data, nvs,      0x9000,   0x6000
phy_init,   data, phy,      0xf000,   0x1000
otadata,    data, ota,      0x10000,  0x2000
ota_0,      app,  ota_0,    0x20000,  0x1f0000
ota_1,      app,  ota_1,    0x210000, 0x1f0000
```

Flash the partition table at `0x8000`, leave `otadata` erased (`0xFF`), and
flash the initial application into `ota_0` (the S31 bootloader itself lives at
`0x2000`; do not overwrite it). The build output is the application image for
the partition, not a bootloader or full-flash image.

## Marking the new firmware valid

`Update` writes the new selection entry with state `NEW`. On a bootloader
built with `CONFIG_BOOTLOADER_APP_ROLLBACK_ENABLE`, the first boot turns `NEW`
into `PENDING_VERIFY`; if the application reboots before confirming, the
bootloader marks it `ABORTED` and falls back to the previous slot. Call
`MarkAppValid(dev)` once the new firmware has passed its own checks (network
connectivity, self-test, ...) to rewrite the active entry as `VALID`.
`MarkAppInvalid(dev)` marks it `INVALID` so the next reset selects the other
slot. On bootloaders without rollback support `NEW` behaves as valid
immediately; calling `MarkAppValid` is still harmless.

## HTTP and HTTPS

The client is a minimal HTTP/1.1 implementation sized for bare metal: it
supports `http://` and `https://`, Content-Length bodies, chunked transfer
encoding, close-delimited bodies, and up to five redirects. It has no
connection reuse, compression, cookies, or chunked request bodies.

`Config.TimeoutMs` bounds dialing and `Config.IOTimeoutMs` bounds each flash
operation and connection read/write (default 10 s each; the deadline is
re-armed before each I/O). HTTPS uses `pkg/esp/tls` and requires
`Config.TLS` with either `RootCAs` (PEM) or `InsecureSkipVerify`, matching
`tls.Dial`'s fail-closed policy. A plain `http://` URL works without TLS
configuration. The dev tree currently wires the real `pkg/esp/net` and
`pkg/esp/tls` backends on `esp32c3-flash-basic`; on S31 those packages are
stubs until the S31 lwIP/mbedTLS ports land, while the partition, image and
flash paths in this package are target-independent.

## Security and limits

- Validation is integrity checking, not code authentication: the SHA-256
  catches corrupted or truncated transfers, and the format checks catch a
  wrong chip, wrong flash mode, or a misaligned image. There is no secure
  boot signature verification and no anti-rollback version enforcement
  (the `secure_version` field is read but not checked).
- The new image must match the running image's chip id and SPI flash mode
  (both the header's `spi_mode` byte and the app descriptor's
  `spi_flash_mode`) when those are readable; otherwise the bootloader would
  reject it.
- `Update` is serialised by a package-wide mutex: two concurrent calls run
  one after the other, the second selecting the slot the first left inactive.
- OTA is supported on `esp32c3-flash`, `esp32s3-psram-flash` and
  `esp32s31-flash`. The plain `esp32s3` and non-flash targets have no
  bootloader OTA path.
- `Update` requires the target OTA partition to be at least
  `SectorSize`-aligned in both offset and size (`ErrInvalidPartition`).
- ESP32-S3 stages the download in 16 KiB chunks in the PSRAM-backed heap
  before programming flash: its WiFi ISR runs from the Go scheduler, so a
  sector erase that suspends the flash cache would otherwise starve the radio
  mid-stream. The staged image must fit the board's PSRAM GC heap (about
  3 MiB on the 8 MiB-PSRAM layout after the reserved word-model/sbrk area),
  so the 1.5 MiB OTA slots used by `esp32s3-psram-flash` fit; a larger slot
  layout needs a bigger PSRAM part or a streaming redesign. C3 and S31 stream
  directly to the inactive partition.
- Only app images are supported; there is no NVS or filesystem migration and
  no version comparison between old and new firmware.

## Host tests

The package is pure Go over the `Device` interface and a `Conn` interface for
the HTTP client. `*_test.go` drives the real image parser, partition/otadata
logic and HTTP state machine against an in-memory NOR flash (erase to `0xFF`,
writes can only clear bits) and scripted fake connections, including failure
injection for every read, write and erase step. Host coverage is gated at
90 % by `dev/check_esp_dev.sh`.
