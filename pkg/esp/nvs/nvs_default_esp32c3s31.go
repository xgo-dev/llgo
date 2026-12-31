//go:build llgo && baremetal && (esp32c3 || esp32s31)

package nvs

// When no partition table names an NVS partition (the common baremetal case)
// the store uses these fixed flash offsets: right after the 0x8000 partition
// table region.
const (
	defaultNVSOffset uint32 = 0x9000
	defaultNVSSize   uint32 = 0x6000
)
