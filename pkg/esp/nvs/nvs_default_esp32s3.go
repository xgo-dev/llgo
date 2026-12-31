//go:build llgo && baremetal && esp32s3

package nvs

// The ESP32-S3 baremetal image is a raw app at flash offset 0x0 whose RAM
// segment, IROM and DROM can extend well past 0x9000, so the C3/S31 default
// NVS offset would land inside the running firmware. The store therefore
// defaults to the last 64 KiB of the 4 MiB flash instead (0x3F0000), where
// the image writer never places anything; a partition table naming an "nvs"
// data partition still overrides this (see getOrCreateStore).
const (
	defaultNVSOffset uint32 = 0x3F0000
	defaultNVSSize   uint32 = 0x10000
)
