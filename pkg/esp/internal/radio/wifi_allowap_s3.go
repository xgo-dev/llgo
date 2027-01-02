//go:build llgo && baremetal && esp32s3

package radio

// S3 has the WDEV RNG entropy provider used by STA; allow AP/APSTA now that
// the shared netif/AP glue is exercised on the S3 target.
func targetAllowAP() bool { return true }
