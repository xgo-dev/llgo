// Package target defines target specifications, ABI capabilities, and
// multi-inheritance JSON board descriptors for native, Wasm, and embedded MCU builds.
package target

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// Caps is a canonical capability bitmask derived once from a target Spec.
type Caps uint32

const (
	CapWasm Caps = 1 << iota
	CapEmbedded
	CapWindows
	CapDarwin
	CapLinux
	CapMachO
	CapELF
	CapCOFF
	CapAArch64
	CapX86_64
	CapX86_32
	CapRISCV32
	CapThumb
	CapXtensa
	CapDwarfEH
	CapSysVAmd64
	CapPreserveMostCC
	CapNativeGoGC
)

func (c Caps) Has(flag Caps) bool { return c&flag != 0 }

// FlexBool unmarshals both JSON booleans (`true`/`false`) and TinyGo/llgo
// string booleans (`"true"`/`"false"`), allowing *FlexBool fields to
// distinguish an explicit false override from an omitted (inherited) field.
type FlexBool bool

func (b *FlexBool) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	switch s {
	case "true", `"true"`:
		*b = true
		return nil
	case "false", `"false"`:
		*b = false
		return nil
	default:
		return fmt.Errorf("target: invalid FlexBool value %s", s)
	}
}

func (b FlexBool) MarshalJSON() ([]byte, error) {
	if b {
		return []byte("true"), nil
	}
	return []byte("false"), nil
}

// Info summarizes canonical ABI word/pointer/alignment and capability metadata.
type Info struct {
	PtrSize      int64
	WordSize     int64
	I64Align     int64
	LLVMI64Align int64
	Caps         Caps
}

// Spec describes a resolved compilation target (native OS/arch, Wasm profile, or MCU board).
type Spec struct {
	Name               string
	GOOS               string
	GOARCH             string
	Triple             string
	CPU                string
	Features           string
	BuildTags          []string
	GC                 string // precise | linear | tiny | nogc (bdwgc, arena not yet implemented)
	Scheduler          string // stackless | none (stackful, pthread not yet implemented)
	Libc               string
	CRTMode            string // auto | system | none | host-owned
	WindowsCRT         string // auto | static | dynamic
	RTLib              string
	Linker             string
	LinkerScript       string
	CFlags             []string
	LDFlags            []string
	ExtraFiles         []string
	CodeModel          string
	TargetABI          string
	RelocationModel    string
	WasmProfile        string // wasi | j32 | j64 | ...
	WasmProvider       string // wasi | gojs | emscripten (independent of WasmProfile)
	WasmInitialMemory  uint64
	WasmMaxMemory      uint64
	WasmStackSize      uint64
	Emulator           string
	DebugServer        string
	GDB                []string
	OpenOCDInterface   string
	OpenOCDTransport   string
	OpenOCDTarget      string
	OpenOCDCommands    []string
	OpenOCDVerify      bool
	JLinkDevice        string
	BinaryFormat       string
	UF2FamilyID        string
	FlashSize          int // ESP flash capacity in MiB; zero keeps the format default
	DefaultStackSize   int64
	AutomaticStackSize bool
	FlashMethod        string
	FlashCommand       string
	Flash1200BpsReset  bool
	Serial             string
	SerialPort         []string
	MSDVolumeName      []string
	MSDFirmwareName    string
	RP2040BootPatch    bool
	info               Info
}

func (s *Spec) Info() Info      { return s.info }
func (s *Spec) Caps() Caps      { return s.info.Caps }
func (s *Spec) PtrSize() int64  { return s.info.PtrSize }
func (s *Spec) WordSize() int64 { return s.info.WordSize }
func (s *Spec) IsEmbedded() bool {
	return s != nil && s.info.Caps.Has(CapEmbedded)
}
func (s *Spec) IsWindows() bool {
	return s != nil && s.info.Caps.Has(CapWindows)
}
func (s *Spec) IsDarwin() bool {
	return s != nil && s.info.Caps.Has(CapDarwin)
}
func (s *Spec) IsLinux() bool {
	return s != nil && s.info.Caps.Has(CapLinux)
}

// IsEmpty reports whether s is nil or has no core identification fields set.
func (s *Spec) IsEmpty() bool {
	return s == nil || (s.Name == "" && s.Triple == "" && s.GOOS == "" && s.GOARCH == "")
}

// FormatDetail returns format-specific metadata for firmware generation
// (for example, UF2FamilyID when BinaryFormat is "uf2").
func (s *Spec) FormatDetail() string {
	if s == nil {
		return ""
	}
	if s.BinaryFormat == "uf2" {
		return s.UF2FamilyID
	}
	if s.FlashSize > 0 {
		return strconv.Itoa(s.FlashSize)
	}
	return ""
}

// Validate checks target field invariants that cannot be caught by JSON syntax alone.
func (s *Spec) Validate() error {
	if s == nil {
		return fmt.Errorf("target: nil spec")
	}
	if s.WasmInitialMemory != 0 || s.WasmMaxMemory != 0 || s.WasmStackSize != 0 {
		if s.GOOS != "wasip1" || s.GOARCH != "wasm" || s.WasmProfile != "w32" || s.WasmProvider != "wasi" {
			return fmt.Errorf("wasm memory/stack settings require the w32/wasi profile")
		}
		for _, field := range []struct {
			name  string
			value uint64
		}{
			{"wasm-initial-memory", s.WasmInitialMemory},
			{"wasm-max-memory", s.WasmMaxMemory},
		} {
			if field.value > 1<<32 || field.value%65536 != 0 {
				return fmt.Errorf("%s must be a multiple of 65536 bytes and at most 4 GiB", field.name)
			}
		}
		// Linear memory can span 4 GiB, but a wasm32 stack pointer cannot hold 2^32.
		if s.WasmStackSize >= 1<<32 || s.WasmStackSize%16 != 0 {
			return fmt.Errorf("wasm-stack-size must be a multiple of 16 bytes and below 4 GiB")
		}
	}
	return nil
}

// IsWasm reports whether s targets WebAssembly (wasip1, js, or wasm32/64).
// Uses an O(1) capability bit check on finalized specs and falls back to raw
// GOOS/GOARCH/Triple fields on manually constructed specs before Finalize().
func (s *Spec) IsWasm() bool {
	if s == nil {
		return false
	}
	if s.info.Caps.Has(CapWasm) {
		return true
	}
	if s.info.Caps != 0 {
		return false
	}
	goos := strings.ToLower(strings.TrimSpace(s.GOOS))
	goarch := strings.ToLower(strings.TrimSpace(s.GOARCH))
	triple := strings.ToLower(strings.TrimSpace(s.Triple))
	return goos == "wasip1" || goos == "js" ||
		goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" ||
		strings.HasPrefix(triple, "wasm")
}

// UsesDwarfEH reports whether s uses DWARF/Itanium exception-handling unwind
// tables (hosted Unix targets; false on nil, Windows, Wasm, and bare-metal).
// Works reliably on nil and manually constructed Spec values before Finalize().
func (s *Spec) UsesDwarfEH() bool {
	if s == nil {
		return false
	}
	if s.info.Caps.Has(CapDwarfEH) {
		return true
	}
	if s.info.Caps != 0 {
		return false
	}
	if s.IsFreestanding() {
		return false
	}
	goos := strings.ToLower(strings.TrimSpace(s.GOOS))
	triple := strings.ToLower(strings.TrimSpace(s.Triple))
	if goos == "windows" || strings.Contains(triple, "windows") || strings.Contains(triple, "mingw") {
		return false
	}
	return goos == "linux" || goos == "darwin" || goos == "ios" ||
		goos == "freebsd" || goos == "netbsd" || goos == "openbsd" ||
		strings.Contains(triple, "linux") || strings.Contains(triple, "darwin") ||
		strings.Contains(triple, "macosx") || strings.Contains(triple, "freebsd")
}

// UsesReturnFlagEH reports whether s lowers panic/defer/recover via portable
// return-flag unwinding (lowerFreestandingEH + runtime/eh_stub.go) rather than
// DWARF/Itanium unwind tables or Win64 SEH (.pdata/.xdata).
func (s *Spec) UsesReturnFlagEH() bool {
	if s == nil {
		return false
	}
	if s.IsFreestanding() {
		return true
	}
	if s.IsWindows() {
		goarch := strings.ToLower(strings.TrimSpace(s.GOARCH))
		triple := strings.ToLower(strings.TrimSpace(s.Triple))
		isAMD64 := s.info.Caps.Has(CapX86_64) || goarch == "amd64" || goarch == "x86_64" ||
			strings.HasPrefix(triple, "x86_64") || strings.HasPrefix(triple, "amd64")
		return !isAMD64
	}
	return false
}

// IsBareMetal reports whether s targets a bare-metal embedded environment
// without a host OS or WebAssembly runtime. Uses an O(1) capability check on
// finalized specs and works reliably on manually constructed specs before
// Finalize().
func (s *Spec) IsBareMetal() bool {
	if s == nil {
		return false
	}
	if s.info.Caps != 0 {
		return s.info.Caps.Has(CapEmbedded) && !s.info.Caps.Has(CapWasm)
	}
	if s.IsWasm() {
		return false
	}
	return isBareMetalSpec(s.Triple, s.GOOS, s.Libc, s.BuildTags)
}

// IsFreestanding reports whether s targets a freestanding environment without
// a host OS runtime (bare-metal embedded MCUs or WebAssembly).
func (s *Spec) IsFreestanding() bool {
	if s == nil {
		return false
	}
	if s.info.Caps != 0 {
		return s.info.Caps.Has(CapWasm) || s.info.Caps.Has(CapEmbedded)
	}
	return s.IsWasm() || isBareMetalSpec(s.Triple, s.GOOS, s.Libc, s.BuildTags)
}

func isBareMetalSpec(triple, goos, libc string, buildTags []string) bool {
	goosLower := strings.ToLower(goos)
	if goosLower == "none" || goosLower == "baremetal" {
		return true
	}
	if isBareMetalLibc(libc) {
		return true
	}
	tripleLower := strings.ToLower(triple)
	return strings.Contains(tripleLower, "none") ||
		strings.Contains(tripleLower, "unknown-elf") ||
		strings.HasPrefix(tripleLower, "thumb") ||
		strings.HasPrefix(tripleLower, "avr") ||
		strings.HasPrefix(tripleLower, "xtensa") ||
		slices.Contains(buildTags, "baremetal")
}

func isBareMetalLibc(libc string) bool {
	switch strings.ToLower(strings.TrimSpace(libc)) {
	case "picolibc", "newlib", "newlib-esp32", "avr-libc":
		return true
	}
	return false
}

// Finalize recomputes s's derived ABI widths and capability bitmask after
// direct field overrides (such as CLI -triple, -cpu, -features, or -T flags).
func (s *Spec) Finalize() {
	if s == nil {
		return
	}
	finalizeSpec(s)
}

// JSONTargetSpec mirrors the multi-inheritance target JSON schema (targets/*.json).
// Pointer *FlexBool fields distinguish an explicit false override in a child
// board file from an omitted (inherited) field. Wasm memory fields and
// DefaultStackSize follow existing LLGo target inheritance semantics where 0
// means "inherit parent value".
type JSONTargetSpec struct {
	Inherits           []string  `json:"inherits,omitempty"`
	Comment            string    `json:"comment,omitempty"`
	LLVMTarget         string    `json:"llvm-target,omitempty"`
	CPU                string    `json:"cpu,omitempty"`
	Features           string    `json:"features,omitempty"`
	GOOS               string    `json:"goos,omitempty"`
	GOARCH             string    `json:"goarch,omitempty"`
	BuildTags          []string  `json:"build-tags,omitempty"`
	GC                 string    `json:"gc,omitempty"`
	Scheduler          string    `json:"scheduler,omitempty"`
	Libc               string    `json:"libc,omitempty"`
	CRTMode            string    `json:"crt-mode,omitempty"`
	WindowsCRT         string    `json:"windows-crt,omitempty"`
	RTLib              string    `json:"rtlib,omitempty"`
	Linker             string    `json:"linker,omitempty"`
	LinkerScript       string    `json:"linkerscript,omitempty"`
	CFlags             []string  `json:"cflags,omitempty"`
	LDFlags            []string  `json:"ldflags,omitempty"`
	ExtraFiles         []string  `json:"extra-files,omitempty"`
	CodeModel          string    `json:"code-model,omitempty"`
	TargetABI          string    `json:"target-abi,omitempty"`
	RelocationModel    string    `json:"relocation-model,omitempty"`
	WasmProfile        string    `json:"wasm-profile,omitempty"`
	WasmProvider       string    `json:"wasm-provider,omitempty"`
	WasmInitialMemory  uint64    `json:"wasm-initial-memory,omitempty"`
	WasmMaxMemory      uint64    `json:"wasm-max-memory,omitempty"`
	WasmStackSize      uint64    `json:"wasm-stack-size,omitempty"`
	Emulator           string    `json:"emulator,omitempty"`
	DebugServer        string    `json:"debug-server,omitempty"`
	GDB                []string  `json:"gdb,omitempty"`
	OpenOCDInterface   string    `json:"openocd-interface,omitempty"`
	OpenOCDTransport   string    `json:"openocd-transport,omitempty"`
	OpenOCDTarget      string    `json:"openocd-target,omitempty"`
	OpenOCDCommands    []string  `json:"openocd-commands,omitempty"`
	OpenOCDVerify      *FlexBool `json:"openocd-verify,omitempty"`
	JLinkDevice        string    `json:"jlink-device,omitempty"`
	BinaryFormat       string    `json:"binary-format,omitempty"`
	UF2FamilyID        string    `json:"uf2-family-id,omitempty"`
	FlashSize          int       `json:"flash-size,omitempty"`
	DefaultStackSize   int64     `json:"default-stack-size,omitempty"`
	AutomaticStackSize *FlexBool `json:"automatic-stack-size,omitempty"`
	FlashMethod        string    `json:"flash-method,omitempty"`
	FlashCommand       string    `json:"flash-command,omitempty"`
	Flash1200BpsReset  *FlexBool `json:"flash-1200-bps-reset,omitempty"`
	Serial             string    `json:"serial,omitempty"`
	SerialPort         []string  `json:"serial-port,omitempty"`
	MSDVolumeName      []string  `json:"msd-volume-name,omitempty"`
	MSDFirmwareName    string    `json:"msd-firmware-name,omitempty"`
	RP2040BootPatch    *FlexBool `json:"rp2040-boot-patch,omitempty"`
}

// DecodeJSON parses exactly one target JSON object strictly, rejecting unknown
// fields, trailing garbage, or concatenated JSON documents.
func DecodeJSON(data []byte) (*JSONTargetSpec, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var spec JSONTargetSpec
	if err := dec.Decode(&spec); err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("target: unexpected trailing JSON value")
		}
		return nil, fmt.Errorf("target: trailing data after JSON object: %w", err)
	}
	return &spec, nil
}

// ApplyTo merges non-omitted fields of j onto dst (preserving explicit child false/0 overrides).
func (j *JSONTargetSpec) ApplyTo(dst *Spec) {
	if j == nil || dst == nil {
		return
	}
	if j.LLVMTarget != "" {
		dst.Triple = j.LLVMTarget
	}
	if j.CPU != "" {
		dst.CPU = j.CPU
	}
	if j.Features != "" {
		dst.Features = j.Features
	}
	if j.GOOS != "" {
		dst.GOOS = j.GOOS
	}
	if j.GOARCH != "" {
		dst.GOARCH = j.GOARCH
	}
	if len(j.BuildTags) > 0 {
		dst.BuildTags = append(dst.BuildTags, j.BuildTags...)
	}
	if j.GC != "" {
		dst.GC = j.GC
	}
	if j.Scheduler != "" {
		dst.Scheduler = j.Scheduler
	}
	if j.Libc != "" {
		dst.Libc = j.Libc
	}
	if j.CRTMode != "" {
		dst.CRTMode = j.CRTMode
	}
	if j.WindowsCRT != "" {
		dst.WindowsCRT = j.WindowsCRT
	}
	if j.RTLib != "" {
		dst.RTLib = j.RTLib
	}
	if j.Linker != "" {
		dst.Linker = j.Linker
	}
	if j.LinkerScript != "" {
		dst.LinkerScript = j.LinkerScript
	}
	if len(j.CFlags) > 0 {
		dst.CFlags = append(dst.CFlags, j.CFlags...)
	}
	if len(j.LDFlags) > 0 {
		dst.LDFlags = append(dst.LDFlags, j.LDFlags...)
	}
	if len(j.ExtraFiles) > 0 {
		dst.ExtraFiles = append(dst.ExtraFiles, j.ExtraFiles...)
	}
	if j.CodeModel != "" {
		dst.CodeModel = j.CodeModel
	}
	if j.TargetABI != "" {
		dst.TargetABI = j.TargetABI
	}
	if j.RelocationModel != "" {
		dst.RelocationModel = j.RelocationModel
	}
	if j.WasmProfile != "" {
		dst.WasmProfile = j.WasmProfile
	}
	if j.WasmProvider != "" {
		dst.WasmProvider = j.WasmProvider
	}
	if j.WasmInitialMemory != 0 {
		dst.WasmInitialMemory = j.WasmInitialMemory
	}
	if j.WasmMaxMemory != 0 {
		dst.WasmMaxMemory = j.WasmMaxMemory
	}
	if j.WasmStackSize != 0 {
		dst.WasmStackSize = j.WasmStackSize
	}
	if j.Emulator != "" {
		dst.Emulator = j.Emulator
	}
	if j.DebugServer != "" {
		dst.DebugServer = j.DebugServer
	}
	if len(j.GDB) > 0 {
		dst.GDB = append(dst.GDB, j.GDB...)
	}
	if j.OpenOCDInterface != "" {
		dst.OpenOCDInterface = j.OpenOCDInterface
	}
	if j.OpenOCDTransport != "" {
		dst.OpenOCDTransport = j.OpenOCDTransport
	}
	if j.OpenOCDTarget != "" {
		dst.OpenOCDTarget = j.OpenOCDTarget
	}
	if len(j.OpenOCDCommands) > 0 {
		dst.OpenOCDCommands = append(dst.OpenOCDCommands, j.OpenOCDCommands...)
	}
	if j.OpenOCDVerify != nil {
		dst.OpenOCDVerify = bool(*j.OpenOCDVerify)
	}
	if j.JLinkDevice != "" {
		dst.JLinkDevice = j.JLinkDevice
	}
	if j.BinaryFormat != "" {
		dst.BinaryFormat = j.BinaryFormat
	}
	if j.UF2FamilyID != "" {
		dst.UF2FamilyID = j.UF2FamilyID
	}
	if j.FlashSize != 0 {
		dst.FlashSize = j.FlashSize
	}
	if j.DefaultStackSize != 0 {
		dst.DefaultStackSize = j.DefaultStackSize
	}
	if j.AutomaticStackSize != nil {
		dst.AutomaticStackSize = bool(*j.AutomaticStackSize)
	}
	if j.FlashMethod != "" {
		dst.FlashMethod = j.FlashMethod
	}
	if j.FlashCommand != "" {
		dst.FlashCommand = j.FlashCommand
	}
	if j.Flash1200BpsReset != nil {
		dst.Flash1200BpsReset = bool(*j.Flash1200BpsReset)
	}
	if j.Serial != "" {
		dst.Serial = j.Serial
	}
	if len(j.SerialPort) > 0 {
		dst.SerialPort = append(dst.SerialPort, j.SerialPort...)
	}
	if len(j.MSDVolumeName) > 0 {
		dst.MSDVolumeName = append(dst.MSDVolumeName, j.MSDVolumeName...)
	}
	if j.MSDFirmwareName != "" {
		dst.MSDFirmwareName = j.MSDFirmwareName
	}
	if j.RP2040BootPatch != nil {
		dst.RP2040BootPatch = bool(*j.RP2040BootPatch)
	}
}
