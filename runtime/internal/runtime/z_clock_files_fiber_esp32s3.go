//go:build llgo && baremetal && llgo.baremetal.fiber && !nogc && esp32s3

package runtime

// The ESP32-S3 clock reads the Xtensa CCOUNT register through
// _wrap/clock_xtensa_s3.c.
const clockBaremetalLLGoFiles = "; _wrap/clock_xtensa_s3.c"
