//go:build llgo && baremetal && esp32c3flash

package radio

// C3 SoftAP/APSTA use the same fail-closed C3 entropy provider as STA:
// espradio_entropy_fill refuses to return bytes until the PHY/RF path has
// claimed the hardware RNG (or an exclusive SAR window is active), and the
// WiFi blob enables the PHY before AP authentication runs. Keeping the
// provider fail-closed lets the AP path stay enabled without weakening the
// hardware entropy gate.
func targetAllowAP() bool { return true }
