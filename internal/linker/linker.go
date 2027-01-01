// Package linker plans and executes native, WebAssembly, and embedded links,
// computes canonical link configuration and input digests for cache keys, and
// inspects Unix archive members in pure Go.
package linker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// DefaultResponseFileThreshold is the default command-line byte threshold on
// Windows above which lld-link arguments are written to a staged @response file.
const DefaultResponseFileThreshold = 16384

// BuildMode selects the output artifact format produced by the linker.
type BuildMode uint8

const (
	BuildModeExe BuildMode = iota
	BuildModeCArchive
	BuildModeCShared
	BuildModePlugin
)

var buildModeNames = [...]string{"exe", "c-archive", "c-shared", "plugin"}

func (m BuildMode) String() string {
	if int(m) < len(buildModeNames) {
		return buildModeNames[m]
	}
	return fmt.Sprintf("BuildMode(%d)", uint8(m))
}

// LTOMode controls link-time optimization behavior.
type LTOMode uint8

const (
	LTOOff LTOMode = iota
	LTOThin
	LTOFull
)

var ltoModeNames = [...]string{"off", "thin", "full"}

func (m LTOMode) String() string {
	if int(m) < len(ltoModeNames) {
		return ltoModeNames[m]
	}
	return fmt.Sprintf("LTOMode(%d)", uint8(m))
}

// InputKind classifies a file passed to the linker.
type InputKind uint8

const (
	InputObject InputKind = iota
	InputBitcode
	InputArchive
	InputSharedLib
)

var inputKindNames = [...]string{"object", "bitcode", "archive", "shared"}

func (k InputKind) String() string {
	if int(k) < len(inputKindNames) {
		return inputKindNames[k]
	}
	return fmt.Sprintf("InputKind(%d)", uint8(k))
}

// Input identifies one file participating in a link in exact linker order.
type Input struct {
	Path string
	Kind InputKind
}

// Config configures a single link or archive invocation.
type Config struct {
	Target                *target.Spec
	Tools                 *toolchain.NativeToolchain
	Output                string
	WorkDir               string
	BuildMode             BuildMode
	CRTMode               CRTMode    // auto | system | none | host-owned
	WindowsCRT            WindowsCRT // auto | static (/MT) | dynamic (/MD)
	HasCInterop           bool       // Program uses CGo or links external C libraries/objects requiring libc
	LTOMode               LTOMode
	LTOCacheDir           string
	OptLevel              string // Optional optimization tier ("O0".."O3", "Os", "Oz") forwarded to LTO
	DisableShrinkWrap     bool   // Disable LTO shrink-wrapping (Darwin SetPanicOnFault compact-unwind honesty)
	Inputs                []Input
	Frameworks            []string
	LibDirs               []string
	Libs                  []string
	ExtraFlags            []string
	ExtLD                 string   // Optional external linker/driver override from -ldflags=-extld=...
	ExtLDFlags            []string // Optional external linker flags from -ldflags=-extldflags=...
	LinkerScript          string
	Strip                 bool
	StripDebug            bool
	PreserveDebug         bool   // Explicit -w=false: preserve DWARF even when Strip (-s) is set
	CompressDWARF         bool   // Emit --compress-debug-sections=zlib for Linux ELF when preserving DWARF
	MapFile               string // Optional linker map output path (e.g. Darwin -map); excluded from cache key
	FastLink              bool   // Dev incremental link mode: skip expensive ICF passes
	Race                  bool
	ASan                  bool
	MSan                  bool
	PthreadStackSize      int64 // Custom thread/Wasm/Windows PE stack reserve size in bytes (0 uses platform default)
	PGOProfile            string
	KeepSymbols           []string
	ExportDynamic         bool
	RPaths                []string
	ResponseFileThreshold int
	Archiver              string // Optional explicit ar/llvm-ar override for BuildModeCArchive
	NoDefaultLibs         bool   // Omit default platform system libraries (e.g. freestanding / custom runtime links)
}

// Plan describes a deterministic linker invocation before execution.
//
// When ResponseBody is non-empty (e.g. Windows lld-link exceeding
// ResponseFileThreshold), DirectArgs holds the full logical argument list and
// ResponseBody holds the formatted @response payload. PlanLink leaves
// ResponseFile empty and Args nil to avoid predictable shared file paths across
// concurrent links; Link materializes a private per-invocation response file
// inside its staging directory and executes with "@<staged-rsp>".
type Plan struct {
	Tool                 string
	Args                 []string
	ResponseFile         string
	ResponseBody         string
	DirectArgs           []string // Full logical argument list before @rsp packing
	ToolchainFingerprint [32]byte // NativeToolchain.Fingerprint() folded into ConfigDigest

	// outputArgPos records the 1-based index of the output argument inside
	// DirectArgs (0 when unset, e.g. on manually constructed Plan values).
	outputArgPos             int
	outputArgPrefix          string
	ltoObjArgPos             int
	ltoObjArgPrefix          string
	nonGlobalStripListBody   string
	nonGlobalStripListArgPos int
	nonGlobalStripListPrefix string
	linkerScript             string
	workDir                  string
	fastLink                 bool
	stripWasmNames           bool
	exportWasmMem            bool
	crtMode                  CRTMode
	winCRT                   WindowsCRT
	platform                 platformFamily
	explicitInputs           []string
}

// Result summarizes a completed Link invocation.
type Result struct {
	Output       string
	Plan         *Plan
	OutputDigest [32]byte
	OutputSize   int64
}

type platformFamily uint8

const (
	platformLinux platformFamily = iota
	platformDarwin
	platformWindows
	platformWasm
	platformEmbedded
)

func (p platformFamily) String() string {
	switch p {
	case platformLinux:
		return "linux"
	case platformDarwin:
		return "darwin"
	case platformWindows:
		return "windows"
	case platformWasm:
		return "wasm"
	case platformEmbedded:
		return "embedded"
	default:
		return "unknown"
	}
}

// PlanLink deterministically builds a linker invocation Plan for cfg without
// probing the filesystem or executing external tools.
func PlanLink(cfg Config) (*Plan, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	crtMode, winCRT, err := validateCRTContract(cfg)
	if err != nil {
		return nil, err
	}
	var tools toolchain.NativeToolchain
	if cfg.Tools != nil {
		tools = *cfg.Tools
	}

	var plan *Plan
	if cfg.BuildMode == BuildModeCArchive {
		plan, err = planArchive(cfg, tools)
	} else {
		switch classifyPlatform(cfg.Target) {
		case platformDarwin:
			plan = planDarwin(cfg, tools, crtMode)
		case platformWindows:
			plan = planWindows(cfg, tools, crtMode, winCRT)
		case platformWasm:
			plan = planWasm(cfg, tools, crtMode)
		case platformEmbedded:
			plan = planEmbedded(cfg, tools, crtMode)
		default:
			plan = planLinux(cfg, tools, crtMode)
		}
	}
	if err != nil {
		return nil, err
	}
	if cfg.Tools != nil {
		plan.ToolchainFingerprint = cfg.Tools.Fingerprint()
	}
	plan.linkerScript = cmp.Or(cfg.LinkerScript, cfg.Target.LinkerScript)
	plan.workDir = cfg.WorkDir
	plan.fastLink = cfg.FastLink
	plan.crtMode = crtMode
	plan.winCRT = winCRT
	plan.platform = classifyPlatform(cfg.Target)
	plan.explicitInputs = make([]string, len(cfg.Inputs))
	for i, in := range cfg.Inputs {
		plan.explicitInputs[i] = in.Path
	}
	return plan, nil
}

func validateConfig(cfg Config) error {
	if cfg.Target == nil {
		return errors.New("linker: target spec is required")
	}
	if effectiveTriple(cfg.Target) == "" {
		return fmt.Errorf("linker: target spec has neither Triple nor resolvable GOOS/GOARCH (%q/%q)", cfg.Target.GOOS, cfg.Target.GOARCH)
	}
	if strings.TrimSpace(cfg.Output) == "" {
		return errors.New("linker: output path is required")
	}
	if len(cfg.Inputs) == 0 {
		return errors.New("linker: at least one input is required")
	}
	if cfg.BuildMode > BuildModePlugin {
		return fmt.Errorf("linker: unsupported build mode %s", cfg.BuildMode)
	}
	if cfg.LTOMode > LTOFull {
		return fmt.Errorf("linker: unsupported LTO mode %s", cfg.LTOMode)
	}
	if feat := instrumentationDesc(cfg); feat != "" {
		if cfg.BuildMode == BuildModeCArchive {
			return fmt.Errorf("linker: %s not supported in %s mode", feat, cfg.BuildMode)
		}
		switch plat := classifyPlatform(cfg.Target); plat {
		case platformDarwin:
			if cfg.MSan {
				return fmt.Errorf("linker: MSan is not supported on %s targets", plat)
			}
		case platformLinux:
		default:
			return fmt.Errorf("linker: %s not supported on %s targets", feat, plat)
		}
	}
	for i, in := range cfg.Inputs {
		if strings.TrimSpace(in.Path) == "" {
			return fmt.Errorf("linker: input %d has empty path", i)
		}
		if in.Kind > InputSharedLib {
			return fmt.Errorf("linker: input %d has unsupported kind %s", i, in.Kind)
		}
	}
	return nil
}

func instrumentationDesc(cfg Config) string {
	var parts []string
	if cfg.Race {
		parts = append(parts, "Race")
	}
	if cfg.ASan {
		parts = append(parts, "ASan")
	}
	if cfg.MSan {
		parts = append(parts, "MSan")
	}
	if cfg.PGOProfile != "" {
		parts = append(parts, "PGOProfile")
	}
	return strings.Join(parts, "/")
}

func classifyPlatform(spec *target.Spec) platformFamily {
	goos, goarch, triple := strings.ToLower(spec.GOOS), strings.ToLower(spec.GOARCH), strings.ToLower(spec.Triple)
	caps := spec.Caps()

	if spec.IsWasm() || goos == "wasm" || spec.WasmProfile != "" || spec.WasmProvider != "" {
		return platformWasm
	}
	if spec.IsEmbedded() || goos == "none" || goos == "baremetal" ||
		slices.Contains(spec.BuildTags, "baremetal") || caps.Has(target.CapThumb|target.CapXtensa) ||
		goarch == "avr" || goarch == "xtensa" || goarch == "thumb" || goarch == "msp430" ||
		strings.Contains(triple, "-none-") ||
		strings.HasPrefix(triple, "thumb") || strings.HasPrefix(triple, "avr") ||
		strings.HasPrefix(triple, "xtensa") || strings.HasPrefix(triple, "msp430") ||
		(strings.HasPrefix(triple, "riscv32") && strings.Contains(triple, "-elf")) {
		return platformEmbedded
	}
	if spec.IsDarwin() || caps.Has(target.CapMachO) || goos == "darwin" || goos == "ios" ||
		strings.Contains(triple, "apple-darwin") || strings.Contains(triple, "apple-macos") || strings.Contains(triple, "apple-ios") {
		return platformDarwin
	}
	if spec.IsWindows() || caps.Has(target.CapCOFF) || goos == "windows" ||
		strings.Contains(triple, "windows") || strings.Contains(triple, "mingw") {
		return platformWindows
	}
	if spec.LinkerScript != "" && !spec.IsLinux() && goos != "linux" {
		return platformEmbedded
	}
	return platformLinux
}

func effectiveTriple(spec *target.Spec) string {
	if spec == nil {
		return ""
	}
	return spec.EffectiveTriple()
}

// ConfigDigest computes a canonical SHA-256 digest over the toolchain
// fingerprint, linker tool identity, ordered logical argument list
// (DirectArgs, falling back to Args when DirectArgs is empty), and the
// contents of any referenced linker scripts (encoding an explicit unreadable
// sentinel marker with path when a referenced script cannot be read).
//
// Contract: the transient output file path (-o <out>, /OUT:<out>, or ar rcs
// <out>) is replaced by a canonical placeholder so identical link actions
// targeting different output destinations or atomic temporary paths share the
// same cache key, while changes to toolchain fingerprint, tool identity, flags,
// shared library install_name/soname, libraries, frameworks, input ordering, or
// referenced linker script contents always change the digest.
func ConfigDigest(plan *Plan) [32]byte {
	if plan == nil {
		return [32]byte{}
	}
	args := plan.DirectArgs
	if len(args) == 0 {
		args = plan.Args
	}
	canonical := canonicalizeArgs(plan, args)

	h := sha256.New()
	h.Write([]byte("llgo-linker-config-v1\x00"))
	h.Write(plan.ToolchainFingerprint[:])
	writeHashString(h, plan.Tool)
	var nbuf [8]byte
	binary.LittleEndian.PutUint64(nbuf[:], uint64(len(canonical)))
	h.Write(nbuf[:])
	for _, arg := range canonical {
		writeHashString(h, arg)
	}
	if plan.fastLink {
		h.Write([]byte("llgo-linker-fastlink-v1\x00"))
	}
	if plan.stripWasmNames {
		h.Write([]byte("llgo-linker-strip-wasm-names-v1\x00"))
	}
	if plan.exportWasmMem {
		h.Write([]byte("llgo-linker-export-wasm-mem-v1\x00"))
	}
	if plan.crtMode != CRTAuto {
		h.Write([]byte("llgo-linker-crt-v1\x00"))
		h.Write([]byte{byte(plan.crtMode), byte(plan.winCRT)})
	}
	if plan.nonGlobalStripListBody != "" {
		h.Write([]byte("llgo-linker-non-global-strip-v1\x00"))
		writeHashString(h, plan.nonGlobalStripListBody)
	}
	for _, script := range collectLinkerScripts(plan, canonical) {
		resolved := script
		if !filepath.IsAbs(resolved) && plan.workDir != "" {
			resolved = filepath.Join(plan.workDir, resolved)
		}
		if sum, _, err := hashFile(resolved); err == nil {
			h.Write([]byte("llgo-linker-script-v1\x00"))
			writeHashString(h, script)
			h.Write(sum[:])
		} else {
			h.Write([]byte("llgo-linker-script-unreadable-v1\x00"))
			writeHashString(h, script)
			writeHashString(h, resolved)
		}
	}
	return [32]byte(h.Sum(nil))
}

func collectLinkerScripts(plan *Plan, args []string) []string {
	var scripts []string
	seen := make(map[string]struct{})
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		scripts = append(scripts, p)
	}
	if plan != nil && plan.linkerScript != "" {
		add(plan.linkerScript)
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case (arg == "-T" || arg == "--script") && i+1 < len(args):
			i++
			add(args[i])
		case strings.HasPrefix(arg, "-T") && len(arg) > 2:
			add(arg[2:])
		case strings.HasPrefix(arg, "--script="):
			add(strings.TrimPrefix(arg, "--script="))
		case strings.HasPrefix(arg, "-Wl,"):
			parts := strings.Split(strings.TrimPrefix(arg, "-Wl,"), ",")
			for j := 0; j < len(parts); j++ {
				p := parts[j]
				switch {
				case (p == "-T" || p == "--script") && j+1 < len(parts):
					j++
					add(parts[j])
				case strings.HasPrefix(p, "-T") && len(p) > 2:
					add(p[2:])
				case strings.HasPrefix(p, "--script="):
					add(strings.TrimPrefix(p, "--script="))
				}
			}
		}
	}
	return scripts
}

func canonicalizeArgs(plan *Plan, args []string) []string {
	out := slices.Clone(args)
	if plan.outputArgPos > 0 && plan.outputArgPos <= len(out) {
		out[plan.outputArgPos-1] = plan.outputArgPrefix + "\x00output"
	} else if isArchiverTool(plan.Tool) {
		for i := range len(out) - 1 {
			if out[i] == "rcs" {
				out[i+1] = "\x00output"
				break
			}
		}
	} else {
		for i := 0; i < len(out); i++ {
			if out[i] == "-o" && i+1 < len(out) {
				out[i+1] = "\x00output"
				i++
			} else if len(out[i]) >= 5 && strings.EqualFold(out[i][:5], "/OUT:") {
				out[i] = "/OUT:\x00output"
			}
		}
	}
	// Canonicalize transient linker map and Darwin LTO debug object paths so
	// different staging dirs share identical ConfigDigest values.
	for i := 0; i < len(out); i++ {
		if (out[i] == "-map" || out[i] == "-object_path_lto") && i+1 < len(out) {
			out[i+1] = "\x00" + out[i][1:]
			i++
		} else if strings.HasPrefix(out[i], "-Wl,-map,") {
			out[i] = "-Wl,-map,\x00map"
		} else if strings.HasPrefix(out[i], "-Wl,-object_path_lto,") {
			out[i] = "-Wl,-object_path_lto,\x00object_path_lto"
		}
	}
	return out
}

// InputDigests computes the ordered SHA-256 content digest of every input file
// in inputs for direct handoff to dag.LinkKey.
func InputDigests(inputs []Input) ([][32]byte, error) {
	digests := make([][32]byte, len(inputs))
	for i, in := range inputs {
		if strings.TrimSpace(in.Path) == "" {
			return nil, fmt.Errorf("linker: input %d has empty path", i)
		}
		sum, _, err := hashFile(in.Path)
		if err != nil {
			return nil, fmt.Errorf("linker: digest input %d (%s): %w", i, in.Path, err)
		}
		digests[i] = sum
	}
	return digests, nil
}

// Link plans and executes cfg, writing the artifact (and any temporary @rsp
// file) inside a private temporary directory in filepath.Dir(cfg.Output) and
// publishing the artifact via atomic rename so concurrent readers never observe
// partial binaries or writer-in-progress ETXTBSY (in-process multi-goroutine
// fork/exec races still use bounded ETXTBSY exec retries; see golang/go#22315).
func Link(ctx context.Context, cfg Config) (*Result, error) {
	plan, err := PlanLink(cfg)
	if err != nil {
		return nil, err
	}
	return LinkWithPlan(ctx, cfg, plan)
}

// LinkWithPlan executes a precomputed Plan produced by PlanLink(cfg), allowing
// callers (such as internal/dag) to share the exact same Plan between L4 cache
// key calculation and linker execution.
func LinkWithPlan(ctx context.Context, cfg Config, plan *Plan) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if plan == nil {
		var err error
		plan, err = PlanLink(cfg)
		if err != nil {
			return nil, err
		}
	}

	outPath := cfg.Output
	var err error
	if !filepath.IsAbs(outPath) {
		if cfg.WorkDir != "" {
			outPath = filepath.Join(cfg.WorkDir, outPath)
		}
		if outPath, err = filepath.Abs(outPath); err != nil {
			return nil, fmt.Errorf("linker: resolve output path %s: %w", cfg.Output, err)
		}
	}

	outDir := filepath.Dir(outPath)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("linker: create output directory %s: %w", outDir, err)
	}
	tmpDir, err := os.MkdirTemp(outDir, ".llgo-link-*")
	if err != nil {
		return nil, fmt.Errorf("linker: create temp directory in %s: %w", outDir, err)
	}
	defer os.RemoveAll(tmpDir)

	tmpOut := filepath.Join(tmpDir, filepath.Base(outPath))
	execDirect := slices.Clone(plan.DirectArgs)
	if plan.outputArgPos > 0 && plan.outputArgPos <= len(execDirect) {
		execDirect[plan.outputArgPos-1] = plan.outputArgPrefix + tmpOut
	}
	if plan.ltoObjArgPos > 0 && plan.ltoObjArgPos <= len(execDirect) {
		ltoObjPath := outPath + ".lto.o"
		_ = os.RemoveAll(ltoObjPath)
		execDirect[plan.ltoObjArgPos-1] = plan.ltoObjArgPrefix + ltoObjPath
	}
	if plan.nonGlobalStripListBody != "" && plan.nonGlobalStripListArgPos > 0 && plan.nonGlobalStripListArgPos <= len(execDirect) {
		stripListPath := filepath.Join(tmpDir, "non-global-strip.list")
		if err := os.WriteFile(stripListPath, []byte(plan.nonGlobalStripListBody), 0o600); err != nil {
			return nil, fmt.Errorf("linker: write non-global strip list %s: %w", stripListPath, err)
		}
		execDirect[plan.nonGlobalStripListArgPos-1] = plan.nonGlobalStripListPrefix + stripListPath
	}
	execArgs := execDirect
	if plan.ResponseBody != "" {
		tmpRsp := filepath.Join(tmpDir, "link.rsp")
		if err := os.WriteFile(tmpRsp, []byte(formatWindowsResponseFile(execDirect)), 0o600); err != nil {
			return nil, fmt.Errorf("linker: write response file %s: %w", tmpRsp, err)
		}
		execArgs = []string{"@" + tmpRsp}
	}

	usedTool, err := runLinkWithFallback(ctx, cfg, plan.Tool, execArgs)
	if err != nil {
		return nil, err
	}
	if plan.stripWasmNames {
		if err := stripWasmNameSectionFile(tmpOut); err != nil {
			return nil, err
		}
	}
	if plan.exportWasmMem {
		if err := ensureWasmMemExportFile(tmpOut); err != nil {
			return nil, err
		}
	}

	digest, size, err := hashFile(tmpOut)
	if err != nil {
		return nil, fmt.Errorf("linker: hash linked output %s: %w", tmpOut, err)
	}
	if err := os.Rename(tmpOut, outPath); err != nil {
		return nil, fmt.Errorf("linker: atomic rename to %s: %w", outPath, err)
	}

	resPlan := *plan
	resPlan.Tool = usedTool
	resPlan.ResponseFile = ""
	resPlan.DirectArgs = slices.Clone(plan.DirectArgs)
	if plan.ResponseBody == "" {
		resPlan.Args = slices.Clone(plan.DirectArgs)
	} else {
		resPlan.Args = nil
	}
	return &Result{Output: cfg.Output, Plan: &resPlan, OutputDigest: digest, OutputSize: size}, nil
}

func runLinkWithFallback(ctx context.Context, cfg Config, tool string, args []string) (string, error) {
	err := runLinkCommand(ctx, tool, args, cfg.WorkDir)
	if err == nil || cfg.BuildMode != BuildModeCArchive || cfg.Archiver != "" || !errors.Is(err, exec.ErrNotFound) {
		return tool, err
	}
	fb := map[string]string{"llvm-ar": "ar", "ar": "llvm-ar"}[tool]
	if fb == "" {
		return tool, err
	}
	fbErr := runLinkCommand(ctx, fb, args, cfg.WorkDir)
	if fbErr == nil {
		return fb, nil
	}
	if errors.Is(fbErr, exec.ErrNotFound) {
		return tool, fmt.Errorf("%w (fallback %s also failed: %v)", err, fb, fbErr)
	}
	return fb, fbErr
}

func runLinkCommand(ctx context.Context, tool string, args []string, workDir string) error {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Dir = workDir
	var combined bytes.Buffer
	cmd.Stdout, cmd.Stderr = &combined, &combined
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(combined.String()); msg != "" {
			return fmt.Errorf("linker: %s failed: %w\n%s", tool, err, msg)
		}
		return fmt.Errorf("linker: %s failed: %w", tool, err)
	}
	return nil
}

func newDirectPlan(tool string, args []string, outIdx int, outPrefix string) *Plan {
	return &Plan{
		Tool:            tool,
		Args:            slices.Clone(args),
		DirectArgs:      args,
		outputArgPos:    outIdx + 1,
		outputArgPrefix: outPrefix,
	}
}

func hashFile(path string) ([32]byte, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return [32]byte{}, 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return [32]byte{}, 0, err
	}
	return [32]byte(h.Sum(nil)), n, nil
}

func writeHashString(w io.Writer, s string) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
	_, _ = w.Write(buf[:])
	_, _ = io.WriteString(w, s)
}
