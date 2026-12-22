// Package target defines target specifications, ABI capabilities, and
// multi-inheritance JSON board descriptors for native, Wasm, and embedded MCU builds.
package target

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

// Info summarizes canonical ABI word/pointer/alignment and capability metadata.
type Info struct {
	PtrSize  int64
	WordSize int64
	I64Align int64
	Caps     Caps
}

// Spec describes a resolved compilation target (native OS/arch, Wasm profile, or MCU board).
type Spec struct {
	Name              string
	GOOS              string
	GOARCH            string
	Triple            string
	CPU               string
	Features          string
	BuildTags         []string
	GC                string // precise | linear | tiny | nogc | bdwgc | arena
	Scheduler         string // stackless | stackful | pthread
	Linker            string
	LinkerScript      string
	CFlags            []string
	LDFlags           []string
	ExtraFiles        []string
	WasmProfile       string // wasi | gojs | emscripten | emscripten-memory64
	WasmInitialMemory uint64
	WasmMaxMemory     uint64
	WasmStackSize     uint64
	Emulator          string
	BinaryFormat      string
	UF2FamilyID       string
	DefaultStackSize  int64
	FlashMethod       string
	FlashCommand      string
	Flash1200BpsReset bool
	MSDVolumeName     []string
	MSDFirmwareName   string
	RP2040BootPatch   bool
	info              Info
}

func (s *Spec) Info() Info        { return s.info }
func (s *Spec) Caps() Caps        { return s.info.Caps }
func (s *Spec) PtrSize() int64    { return s.info.PtrSize }
func (s *Spec) WordSize() int64   { return s.info.WordSize }
func (s *Spec) IsWasm() bool      { return s.info.Caps.Has(CapWasm) }
func (s *Spec) IsEmbedded() bool  { return s.info.Caps.Has(CapEmbedded) }
func (s *Spec) IsWindows() bool   { return s.info.Caps.Has(CapWindows) }
func (s *Spec) IsDarwin() bool    { return s.info.Caps.Has(CapDarwin) }
func (s *Spec) IsLinux() bool     { return s.info.Caps.Has(CapLinux) }
func (s *Spec) UsesDwarfEH() bool { return s.info.Caps.Has(CapDwarfEH) }

// JSONTargetSpec mirrors the multi-inheritance target JSON schema (targets/*.json).
type JSONTargetSpec struct {
	Inherits          []string `json:"inherits,omitempty"`
	LLVMTarget        string   `json:"llvm-target,omitempty"`
	CPU               string   `json:"cpu,omitempty"`
	Features          string   `json:"features,omitempty"`
	GOOS              string   `json:"goos,omitempty"`
	GOARCH            string   `json:"goarch,omitempty"`
	BuildTags         []string `json:"build-tags,omitempty"`
	GC                string   `json:"gc,omitempty"`
	Scheduler         string   `json:"scheduler,omitempty"`
	Linker            string   `json:"linker,omitempty"`
	LinkerScript      string   `json:"linkerscript,omitempty"`
	CFlags            []string `json:"cflags,omitempty"`
	LDFlags           []string `json:"ldflags,omitempty"`
	ExtraFiles        []string `json:"extra-files,omitempty"`
	WasmProfile       string   `json:"wasm-profile,omitempty"`
	WasmInitialMemory uint64   `json:"wasm-initial-memory,omitempty"`
	WasmMaxMemory     uint64   `json:"wasm-max-memory,omitempty"`
	WasmStackSize     uint64   `json:"wasm-stack-size,omitempty"`
	Emulator          string   `json:"emulator,omitempty"`
	BinaryFormat      string   `json:"binary-format,omitempty"`
	UF2FamilyID       string   `json:"uf2-family-id,omitempty"`
	DefaultStackSize  int64    `json:"default-stack-size,omitempty"`
	FlashMethod       string   `json:"flash-method,omitempty"`
	FlashCommand      string   `json:"flash-command,omitempty"`
	Flash1200BpsReset bool     `json:"flash-1200-bps-reset,omitempty"`
	MSDVolumeName     []string `json:"msd-volume-name,omitempty"`
	MSDFirmwareName   string   `json:"msd-firmware-name,omitempty"`
	RP2040BootPatch   bool     `json:"rp2040-boot-patch,omitempty"`
}

// Resolve builds a canonical Spec from GOOS/GOARCH or a named target/JSON path.
func Resolve(goos, goarch, namedTarget string) (*Spec, error) {
	panic("not implemented")
}
