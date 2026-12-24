// Package linker plans and executes native, WebAssembly, and embedded links,
// computes canonical link configuration and input digests for cache keys, and
// inspects Unix archive members in pure Go.
package linker

import (
	"bytes"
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
	LTOMode               LTOMode
	LTOCacheDir           string
	Inputs                []Input
	Frameworks            []string
	LibDirs               []string
	Libs                  []string
	ExtraFlags            []string
	LinkerScript          string
	Strip                 bool
	StripDebug            bool
	Race                  bool
	ASan                  bool
	PGOProfile            string
	KeepSymbols           []string
	ExportDynamic         bool
	RPaths                []string
	ResponseFileThreshold int
	Archiver              string // Optional explicit ar/llvm-ar override for BuildModeCArchive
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
	outputArgPos    int
	outputArgPrefix string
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
	var tools toolchain.NativeToolchain
	if cfg.Tools != nil {
		tools = *cfg.Tools
	}

	var (
		plan *Plan
		err  error
	)
	if cfg.BuildMode == BuildModeCArchive {
		plan, err = planArchive(cfg, tools)
	} else {
		switch classifyPlatform(cfg.Target) {
		case platformDarwin:
			plan = planDarwin(cfg, tools)
		case platformWindows:
			plan = planWindows(cfg, tools)
		case platformWasm:
			plan = planWasm(cfg, tools)
		case platformEmbedded:
			plan = planEmbedded(cfg, tools)
		default:
			plan = planLinux(cfg, tools)
		}
	}
	if err != nil {
		return nil, err
	}
	if cfg.Tools != nil {
		plan.ToolchainFingerprint = cfg.Tools.Fingerprint()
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
		case platformDarwin, platformLinux:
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
	if cfg.PGOProfile != "" {
		parts = append(parts, "PGOProfile")
	}
	return strings.Join(parts, "/")
}

func classifyPlatform(spec *target.Spec) platformFamily {
	goos, goarch, triple := strings.ToLower(spec.GOOS), strings.ToLower(spec.GOARCH), strings.ToLower(spec.Triple)
	caps := spec.Caps()

	if spec.IsWasm() || goos == "wasip1" || goos == "js" || goos == "wasm" ||
		goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" ||
		strings.HasPrefix(triple, "wasm") || spec.WasmProfile != "" || spec.WasmProvider != "" {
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
	if spec.Triple != "" {
		return spec.Triple
	}
	goos, goarch := strings.ToLower(spec.GOOS), strings.ToLower(spec.GOARCH)
	switch goos {
	case "linux":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-unknown-linux-gnu"
		case "arm64", "aarch64":
			return "aarch64-unknown-linux-gnu"
		case "386", "x86":
			return "i386-unknown-linux-gnu"
		case "arm":
			return "armv7-unknown-linux-gnueabihf"
		case "riscv64":
			return "riscv64-unknown-linux-gnu"
		case "riscv32":
			return "riscv32-unknown-linux-gnu"
		}
	case "darwin":
		switch goarch {
		case "arm64", "aarch64":
			return "arm64-apple-macosx11.0.0"
		case "amd64", "x86_64":
			return "x86_64-apple-macosx11.0.0"
		}
	case "ios":
		switch goarch {
		case "arm64", "aarch64":
			return "arm64-apple-ios15.0.0"
		case "amd64", "x86_64":
			return "x86_64-apple-ios15.0.0-simulator"
		}
	case "windows":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-pc-windows-msvc"
		case "arm64", "aarch64":
			return "aarch64-pc-windows-msvc"
		case "386", "x86":
			return "i386-pc-windows-msvc"
		}
	case "wasip1":
		if goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" {
			if isWasm64(spec) {
				return "wasm64-unknown-wasip1"
			}
			return "wasm32-unknown-wasip1"
		}
	case "js", "wasm":
		if goarch == "wasm" || goarch == "wasm32" || goarch == "wasm64" {
			arch := "wasm32"
			if isWasm64(spec) {
				arch = "wasm64"
			}
			if strings.EqualFold(spec.WasmProvider, "emscripten") {
				return arch + "-unknown-emscripten"
			}
			return arch + "-unknown-unknown"
		}
	case "freebsd":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-unknown-freebsd"
		case "arm64", "aarch64":
			return "aarch64-unknown-freebsd"
		case "386":
			return "i386-unknown-freebsd"
		}
	case "netbsd", "openbsd":
		switch goarch {
		case "amd64", "x86_64":
			return "x86_64-unknown-" + goos
		case "arm64", "aarch64":
			return "aarch64-unknown-" + goos
		}
	case "android":
		switch goarch {
		case "arm64", "aarch64":
			return "aarch64-linux-android"
		case "amd64", "x86_64":
			return "x86_64-linux-android"
		case "arm":
			return "armv7a-linux-androideabi"
		case "386":
			return "i686-linux-android"
		}
	case "none", "baremetal":
		switch goarch {
		case "arm":
			return "arm-none-eabi"
		case "thumb":
			return "thumbv7em-none-eabihf"
		case "riscv32":
			return "riscv32-unknown-none-elf"
		case "riscv64":
			return "riscv64-unknown-none-elf"
		case "avr":
			return "avr-unknown-unknown"
		case "xtensa":
			return "xtensa-esp32-elf"
		}
	}
	return ""
}

// ConfigDigest computes a canonical SHA-256 digest over the toolchain
// fingerprint, linker tool identity, and ordered logical argument list
// (DirectArgs, falling back to Args when DirectArgs is empty).
//
// Contract: the transient output file path (-o <out>, /OUT:<out>, or ar rcs
// <out>) is replaced by a canonical placeholder so identical link actions
// targeting different output destinations or atomic temporary paths share the
// same cache key, while changes to toolchain fingerprint, tool identity, flags,
// shared library install_name/soname, libraries, frameworks, or input ordering
// always change the digest.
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
	return [32]byte(h.Sum(nil))
}

func canonicalizeArgs(plan *Plan, args []string) []string {
	out := slices.Clone(args)
	if plan.outputArgPos > 0 && plan.outputArgPos <= len(out) {
		out[plan.outputArgPos-1] = plan.outputArgPrefix + "\x00output"
		return out
	}
	if isArchiverTool(plan.Tool) {
		for i := range len(out) - 1 {
			if out[i] == "rcs" {
				out[i+1] = "\x00output"
				return out
			}
		}
		return out
	}
	for i := 0; i < len(out); i++ {
		if out[i] == "-o" && i+1 < len(out) {
			out[i+1] = "\x00output"
			i++
		} else if len(out[i]) >= 5 && strings.EqualFold(out[i][:5], "/OUT:") {
			out[i] = "/OUT:\x00output"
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
// file) inside a private staging directory in filepath.Dir(cfg.Output) and
// publishing the artifact via atomic rename so concurrent readers never observe
// partial binaries or ETXTBSY.
func Link(ctx context.Context, cfg Config) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	plan, err := PlanLink(cfg)
	if err != nil {
		return nil, err
	}

	outPath := cfg.Output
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
