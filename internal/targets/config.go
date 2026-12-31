package targets

import "strconv"

// Config represents a complete target configuration after inheritance resolution
type Config struct {
	// Target identification
	Name string `json:"-"`

	// LLVM configuration
	LLVMTarget string `json:"llvm-target"`
	CPU        string `json:"cpu"`
	Features   string `json:"features"`

	// Build configuration
	BuildTags []string `json:"build-tags"`
	GOOS      string   `json:"goos"`
	GOARCH    string   `json:"goarch"`
	// WasmProfile identifies the memory/host ABI pair. WasmProvider selects the
	// concrete host implementation without creating another source profile.
	WasmProfile  string `json:"wasm-profile"`
	WasmProvider string `json:"wasm-provider"`
	// WASI linear-memory and process-stack budgets, in bytes. Zero inherits
	// the parent's value or keeps the toolchain default. These are link-only
	// settings; WasmStackSize does not change goroutine/pthread stack sizes.
	WasmInitialMemory uint64 `json:"wasm-initial-memory"`
	WasmMaxMemory     uint64 `json:"wasm-max-memory"`
	WasmStackSize     uint64 `json:"wasm-stack-size"`

	// DefaultStackSize is the target's default goroutine/pthread stack size
	// (TinyGo heritage). Zero inherits the parent's value. The baremetal fiber
	// scheduler uses it as its goroutine stack default.
	DefaultStackSize uint64 `json:"default-stack-size"`

	// Compiler and linker configuration
	Libc         string   `json:"libc"`
	RTLib        string   `json:"rtlib"`
	Linker       string   `json:"linker"`
	LinkerScript string   `json:"linkerscript"`
	CFlags       []string `json:"cflags"`
	LDFlags      []string `json:"ldflags"`
	ExtraFiles   []string `json:"extra-files"`

	// Code generation configuration
	CodeModel       string `json:"code-model"`
	TargetABI       string `json:"target-abi"`
	RelocationModel string `json:"relocation-model"`

	// Binary and firmware configuration
	BinaryFormat string `json:"binary-format"`
	// UF2 configuration
	UF2FamilyID string `json:"uf2-family-id"`

	// FlashSize is the flash capacity in MiB that the ESP image header
	// advertises (spi_speed_size high nibble). Zero keeps the format
	// default.
	FlashSize int `json:"flash-size"`

	// Flash and deployment configuration
	FlashMethod       string `json:"flash-method"`  // values: command, openocd, msd
	FlashCommand      string `json:"flash-command"` // used when FlashMethod == "command"
	Flash1200BpsReset string `json:"flash-1200-bps-reset"`

	// Serial configuration
	Serial     string   `json:"serial"`      // Serial communication type (e.g., "usb")
	SerialPort []string `json:"serial-port"` // Serial port identifiers (e.g., vendor:product IDs)

	// Mass storage device configuration
	MSDVolumeName   []string `json:"msd-volume-name"`
	MSDFirmwareName string   `json:"msd-firmware-name"`

	// Device-specific configuration
	RP2040BootPatch bool `json:"rp2040-boot-patch"`

	// Debug and emulation configuration
	Emulator    string   `json:"emulator"`
	DebugServer string   `json:"debug-server"`
	GDB         []string `json:"gdb"`

	// OpenOCD configuration
	OpenOCDInterface string `json:"openocd-interface"`
	OpenOCDTransport string `json:"openocd-transport"`
	OpenOCDTarget    string `json:"openocd-target"`
}

// RawConfig represents the raw JSON configuration before inheritance resolution
type RawConfig struct {
	Inherits []string `json:"inherits"`
	Config
}

// IsEmpty returns true if the config appears to be uninitialized
func (c *Config) IsEmpty() bool {
	return c.Name == "" && c.LLVMTarget == "" && c.GOOS == "" && c.GOARCH == ""
}

// FormatDetail returns the per-format detail string: the UF2 family ID for
// uf2 targets, and the flash size in MiB (e.g. "16") for ESP image formats
// when the target sets flash-size.
func (c *Config) FormatDetail() string {
	if c.BinaryFormat == "uf2" {
		return c.UF2FamilyID
	}
	if c.FlashSize > 0 {
		return strconv.Itoa(c.FlashSize)
	}
	return ""
}

// HasInheritance returns true if this config inherits from other configs
func (rc *RawConfig) HasInheritance() bool {
	return len(rc.Inherits) > 0
}

// GetInherits returns the list of configs this config inherits from
func (rc *RawConfig) GetInherits() []string {
	return rc.Inherits
}
