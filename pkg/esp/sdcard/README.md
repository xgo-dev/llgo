# pkg/esp/sdcard — SD/SDHC/SDXC card over SPI

`pkg/esp/sdcard` drives an SD card in SPI mode on the ESP32-C3/S3/S31: the
identification sequence (CMD0, CMD8, CMD55+ACMD41, CMD58, CMD9, CMD16),
single-block reads (CMD17) and writes (CMD24) with the CRC16 and
data-response/busy handshake, and CMD13 status after each write.

It sits on `pkg/esp/spi` (the GPSPI2 register-level backend on all three
targets), so it needs no ESP-IDF and no C glue. `*Card` implements
`pkg/esp/fs`'s `Device` interface (`Read`, `Write`, `EraseSector`,
`SectorSize`), so a card can be formatted and mounted as a filesystem.

## Wiring

Four wires plus power:

| Signal | Card pin | Note |
|---|---|---|
| MOSI | CMD (DI) | `Config.MOSI` |
| MISO | DAT0 (DO) | `Config.MISO` |
| SCLK | CLK | `Config.SCLK` |
| CS | DAT3 (CS) | `Config.CS` |
| 3.3 V / GND | VDD / VSS | the card must be powered at 3.3 V |

`Open` initializes the bus at 400 kHz (the SD identification rate), runs the
card's initialization sequence, then switches the bus to `Config.Freq`
(10 MHz when zero). CS is driven as a GPIO by the driver (the SPI peripheral
runs in three-wire mode) so the 74 power-up clocks are issued with CS high
and each command/response sequence holds CS low unbroken. One card per SPI
bus.

**Speed**: the SD SPI default limit is 25 MHz, so 10 and 20 MHz work without
any negotiation. 40 MHz requires the card's high-speed access mode: `Open`
sends CMD6 (SWITCH_FUNC) check followed by set (access-mode function 1) while
the bus is still at 400 kHz and checks the returned 64-byte status (support
in status[13] bit 1, selected function 1 in status[16] low nibble); a card
without high-speed support fails `Open` with `ErrBadCard`. 80 MHz is above
the SD SPI limit of 50 MHz and is refused with `ErrInvalidArg`.

```go
card, err := sdcard.Open(sdcard.Config{
    MOSI: 11, MISO: 13, SCLK: 12, CS: 10,
    Freq: spi.Freq10MHz,
})
if err != nil { ... }
defer card.Close()

fmt.Println(card.Blocks(), "blocks of", card.BlockSize(), "bytes")

// As a filesystem device:
if err := fs.Format(card, 0, card.Blocks()*card.BlockSize()); err != nil { ... }
fsys, err := fs.Mount(card, 0, card.Blocks()*card.BlockSize())
```

The filesystem's `Device` contract uses 32-bit byte offsets, so a filesystem
on a card is limited to 4 GiB even when the card is larger.

## Limits and semantics

- **SPI mode only.** No 4-bit SD bus, no UHS, no SDMMC host controller. The
  S3 and S31 have an SDMMC host (`SOC_SDMMC_HOST_SUPPORTED`); the C3 does
  not. SPI is the path that works on all three targets.
- **Single-block commands.** Reads and writes are one CMD17/CMD24 per
  512-byte block; multi-block CMD18/CMD25 are not used.
- **CRC16 is sent but not checked on reads.** In SPI mode the card's CRC is
  disabled after CMD0; the driver sends a valid CRC16 on writes and accepts
  whatever the card returns on reads.
- **Erase** writes 0xFF to the block (NOR-flash erase semantics) — the fs
  only relies on its own magic/CRC fields.
- **Filesystem sectors**: `SectorSize()` is 512, so `pkg/esp/fs` uses
  512-byte sectors on a card (not the 4 KiB sectors used on internal flash).
  File size and metadata capacity follow from that sector size.
- **Capacity**: `Blocks()` is uint32; a card with exactly 2^32 blocks (the
  2 TB maximum) is rejected as `ErrBadCard`, and the fs Device adapter
  stops at a 4 GiB partition end (offsets are uint32).
- **Bounds**: every polling loop is bounded (R1, data token, busy); a card
  that stops answering returns `ErrTimeout`/`ErrNoCard` rather than hanging.
  Token/busy polls use at least 65,536 bytes or 250 ms at the configured
  clock (e.g. 312,500 bytes at 10 MHz, 2.5 MB at 80 MHz).
- **Concurrency**: all operations are serialized by one mutex on `Card`.
- **No card-detect / write-protect pins**; call `Open` after the card is
  inserted and powered.
- A write waits for the card's busy signal (polling) and then checks CMD13
  status; a non-zero status returns `ErrBadResponse`.

## Errors

All errors are `*esperr.Error` values matched with `errors.Is`:
`ErrNotInit`, `ErrNoCard`, `ErrBadResponse`, `ErrBadCard`, `ErrTimeout`,
`ErrInvalidArg`, `ErrTransport`, `ErrUnsupported`. SPI transport failures
match `ErrTransport` and still unwrap to the underlying SPI error.

## Host tests

The host tests (`sdcard_test.go`) drive the real protocol driver against a
fake SD card behind the transport interface: the fake decodes command
frames, enforces the CRC7 of CMD0/CMD8, serves CSD v1/v2, accepts writes
with the token/response/busy handshake, and injects faults. They cover the
high-capacity and standard-capacity identification paths, CSD decoding,
block and byte I/O, bounds, every error branch, and a failure sweep that
fails each transport call of a complete run in turn. Coverage is 95%+.

## On-device verification

No SD card socket is wired on the boards used for this port, so the driver
has been verified on the host only. To verify on hardware:

1. Wire a microSD socket or a microSD-to-SPI breakout board to the pins in
   `Config` (3.3 V supply, common ground) and insert a FAT-formatted card
   (any capacity).
2. Build and flash a small program that calls `sdcard.Open` (pins as in the
   wiring table above) and prints `Blocks`, `BlockSize`, the card type
   (SDHC/SDXC vs standard capacity), then writes a pattern to a block,
   reads it back, and mounts a `pkg/esp/fs` filesystem.
3. Confirm: the card answers CMD0/CMD8/ACMD41 (no `ErrNoCard`/`ErrTimeout`),
   the capacity matches the card label, the write/read round trip matches,
   and a power cycle followed by `fs.Mount` sees the file written before.
4. Unplug the card: `Open` should return `ErrNoCard` (or `ErrTimeout`)
   within the bounded poll window, not hang.
