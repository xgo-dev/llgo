# pkg/esp/fs — copy-on-write flash filesystem

`pkg/esp/fs` is a small filesystem for bare-metal ESP32 SPI flash partitions.
It runs in pure Go over a raw flash device (`Device`, satisfied by
`pkg/esp/internal/flash.Device`), so the same code runs on the chip and on the
host with a memory-backed device.

## What it supports

| Operation | API |
|---|---|
| Format / mount | `Format`, `FormatPartition`, `Mount`, `MountPartition` |
| Open (read / write / create / truncate / append) | `FS.Open(path, flags)` |
| Read / Write / Close / Seek / Stat on an open file | `File` methods |
| Stat, Remove, Rename | `FS.Stat`, `FS.Remove`, `FS.Rename` |
| Mkdir, ReadDir | `FS.Mkdir`, `FS.ReadDir` |

Flags: `O_RDONLY`, `O_WRONLY`, `O_RDWR`, `O_CREATE`, `O_TRUNC`, `O_APPEND`.
Seek whence values: `SeekStart`, `SeekCurrent`, `SeekEnd`.

## Partition selection

The filesystem is placed on one ESP-IDF data partition:

```go
dev := fs.DefaultDevice() // internal SPI flash; nil on host
if err := fs.FormatPartition(dev, "storage"); err != nil { ... }
fsys, err := fs.MountPartition(dev, "storage")
```

`MountPartition` / `FormatPartition` look up the partition by label with
`flash.FindPartition` (type `data`, any subtype) and return
`ErrPartitionNotFound` when no entry matches. A partition table entry looks
like this in the usual CSV form:

```
# Name,   Type, SubType, Offset,  Size
nvs,      data, nvs,     0x9000,  0x6000
phy_init, data, phy,     0xf000,  0x1000
factory,  app,  factory, 0x10000, 0x200000
storage,  data, 0x83,    0x210000,0x100000
```

When no partition table entry is available, pass the flash offset and size
directly (both must be multiples of the flash sector size):

```go
fsys, err := fs.Mount(dev, 0x200000, 0x100000)
```

## On-flash layout

The partition is split into sectors (4 KiB on ESP32 SPI flash). Sector 0 holds
a superblock (`FSB1` magic, format version, sector size, partition size, CRC).
File data lives in data sectors (`DAT1` header + up to 4084 bytes of payload);
the directory tree and each file's chunk list live in metadata records
(`MET1`, one per sector).

Every mutation allocates new sectors and publishes them with a single
metadata-sector write carrying a higher sequence number. Superseded metadata
records and unreferenced data sectors are free space: mount rebuilds the
allocation bitmap from the live metadata alone and erases stale records in
ascending sequence order. A torn metadata write or a partially erased record
fails its CRC and is ignored, so a power loss leaves either the old state or
the new state.

Writes are copy-on-write at 4 KiB chunk granularity: changing bytes in one
chunk rewrites that chunk (plus the entry's metadata sector) and leaves the
other chunks' sectors untouched. Holes created by seeking past the end are
stored as chunk id 0 and read back as zeros.

## Limits and semantics

- **Granularity**: every file uses one 4 KiB sector per started 4084-byte
  chunk, and every file or directory entry uses one 4 KiB metadata sector.
  Small files therefore cost at least two sectors.
- **Update headroom**: replacing *k* chunks needs *k* free data sectors plus
  one free metadata sector until the commit finishes; the old chunks are
  reclaimed after the commit. A nearly full partition reports `ErrNoSpace`
  even if the superseded data would be dropped.
- **File size**: the chunk list must fit in one metadata sector, about 950
  chunks (~3.9 MiB) minus path bytes. Larger files return `ErrTooLarge`.
- **Paths**: absolute, slash-separated, at most `MaxPathLen` (255) bytes. Empty,
  `.` and `..` components are rejected with `ErrInvalidArg`.
- **Rename**: files and empty directories only; a non-empty directory returns
  `ErrNotEmpty`, and an existing destination returns `ErrExist`.
- **Concurrency**: all operations are serialized by one mutex on `FS`.
  `File` offsets are not internally synchronized (like `os.File`): use one
  `File` from one goroutine at a time.
- **Durability**: a successful `Write`, `Open` with `O_CREATE`/`O_TRUNC`,
  `Mkdir`, `Remove` or `Rename` has already written its flash sectors; `Close`
  only releases the handle. `Read` verifies data-sector CRCs and returns
  `ErrCorrupt` on mismatch.
- **Wear**: allocation rotates through free sectors so repeated updates do not
  hammer the same sectors; there is no background wear-leveling task.
- **Sequence numbers**: 0 is reserved for "never written" and `0xFFFFFFFF`
  for the exhausted sequence. When the next record would take that value the
  metadata is renumbered (every live record rewritten with sequences 1..N,
  then the superseded copies erased) instead of wrapping to 1, so a new
  record can never replay before an older high-sequence one.
- **Cleanup errors**: if a metadata record is published and the cleanup of
  stale records that follows fails, the operation returns the cleanup error
  although the new data is already committed; a retry writes the same bytes
  again.

## Errors

All errors are text-first `*esperr.Error` values matched with `errors.Is`:
`ErrNotFormatted`, `ErrCorrupt`, `ErrInvalidArg`, `ErrNotExist`, `ErrExist`,
`ErrIsDir`, `ErrNotDir`, `ErrNotEmpty`, `ErrNoSpace`, `ErrTooLarge`,
`ErrClosed`, `ErrNotReadable`, `ErrNotWritable`, `ErrPartitionNotFound`, plus
`ErrEOF` (the family's `esperr.ErrEOF`) at end of file. Device I/O errors are
wrapped with the operation name.

## Host tests

The host unit tests drive the real filesystem logic against an in-memory NOR
flash fake (`memDev` in `fs_test.go`) that models bit-clearing writes, sector
erases, and injected read/write/erase failures including torn operations.
They cover format/mount, partition lookup, all file and directory operations,
chunk boundaries, sparse files, corruption detection, allocation reuse, and
crash consistency by failing every device call of each mutating operation and
remounting.
