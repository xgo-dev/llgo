package libc

import (
	"strings"

	"github.com/xgo-dev/llgo/internal/crosscompile/compile"
)

var _libcLDFlags = []string{
	"-nostdlib",
	"-ffunction-sections",
	"-fdata-sections",
}

var _libcCCFlags = []string{
	"-Oz",
	"-fno-builtin",
	// freestanding tells compiler this is a baremetal project
	"-ffreestanding",
}

// withDefaultCCFlags appends default C compiler flags to the provided flags.
func withDefaultCCFlags(ccflags []string) []string {
	return append(ccflags, _libcCCFlags...)
}

// GetNewlibESP32Config returns the configuration for downloading and building newlib for ESP32.
func GetNewlibESP32Config() compile.LibConfig {
	return compile.LibConfig{
		Url:            "https://github.com/goplus/newlib/archive/refs/tags/esp-4.3.0_20250211-patch7.tar.gz",
		Name:           "newlib-esp32",
		Version:        "esp-4.3.0_20250211-patch7",
		ResourceSubDir: "newlib-esp-4.3.0_20250211-patch7",
	}
}

// GetNewlibESP32CompileConfig returns configuration for newlib-esp32.
func GetNewlibESP32CompileConfig(baseDir, target, mcpu string) compile.CompileConfig {
	if strings.Contains(target, "riscv32") {
		return getNewlibESP32ConfigRISCV(baseDir, target)
	}
	board := "esp32"
	if mcpu == "esp32s3" {
		board = "esp32s3"
	}
	return getNewlibESP32ConfigXtensaBoard(baseDir, target, board)
}
