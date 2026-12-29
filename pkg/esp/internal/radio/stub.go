//go:build !llgo || !baremetal || (!esp32c3flash && !esp32s31 && !esp32s3)

// Package radio provides the bare-metal wireless OSAL and driver glue for ESP targets.
package radio
