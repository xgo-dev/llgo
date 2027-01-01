//go:build llgo && baremetal && esp32c3flash

package radio

// C3 SoftAP stays disabled until the RF/SAR hardware entropy ownership path
// is verified for AP authentication.
func targetAllowAP() bool { return false }
