//go:build !(llgo && baremetal && (esp32c3 || esp32s31 || esp32s3))

package ota

// defaultChipID is zero on targets without a chip id check (host tests
// supply their own image headers).
const defaultChipID uint16 = 0
