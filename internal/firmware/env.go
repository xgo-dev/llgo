package firmware

import "strings"

// BinaryFormatToEnvName maps a target binary-format string to the template
// placeholder name used in flash/emulator command expansion ("bin", "uf2", "zip").
func BinaryFormatToEnvName(binaryFormat string) string {
	switch {
	case strings.HasPrefix(binaryFormat, "esp"):
		return "bin"
	case strings.HasPrefix(binaryFormat, "uf2"):
		return "uf2"
	case strings.HasPrefix(binaryFormat, "nrf-dfu"):
		return "zip"
	default:
		return ""
	}
}
