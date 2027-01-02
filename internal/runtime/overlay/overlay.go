// Package overlay implements the LLGo minimal 3-package Go stdlib
// overlay ("runtime", "plugin", "runtime/cgo") for Go 1.24+ with zero GOROOT
// source patches, zero CGo, and zero LLVM dependencies.
//
// Embedded overlay Go sources use standard //go:build expressions evaluated via
// go/build/constraint against the target (GOOS, GOARCH, go1.24..go1.N) instead
// of hardcoded driver file tables, and unmodified self-contained pure-Go GOROOT
// src/runtime files (complex.go, float.go, utf8.go) are reused directly.
//
// Bare-metal targets additionally receive platform overlays for the GOROOT
// packages whose GOOS=none / riscv32 / xtensa selection has no upstream port
// (internal/goos, internal/goarch, internal/cpu, internal/runtime/atomic)
// and the Go 1.27 internal/strconv decimal fast path.
package overlay

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/binary"
	"errors"
	"fmt"
	"go/build/constraint"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/rtcontract"
	"github.com/xgo-dev/llgo/target"
)

// MinGoMinor is the minimum supported Go minor version (Go 1.24+, SwissMap floor).
const MinGoMinor = 24

// OverlaidPackages lists the strictly three standard library packages overlaid
// by LLGo. Every other stdlib package compiles unmodified from GOROOT.
var OverlaidPackages = []string{
	"plugin",
	"runtime",
	"runtime/cgo",
}

// platformOverlay describes a GOROOT platform package that LLGo augments on
// bare-metal targets: GOROOT's own GOOS=none file selection stays in place,
// overlay sources under _files/<ImportPath>/ are added on top, and Delete
// lists conflicting GOROOT files (basenames) that are removed first.
//
// Neither GOOS=none nor the bare-metal GOARCH values riscv32/xtensa have an
// upstream GOROOT port: internal/goos ships zgoos_<os>.go only for known
// operating systems and internal/goarch ships goarch_<arch>.go only for
// Go-supported architectures.
type platformOverlay struct {
	ImportPath string
	Delete     []string
	Applies    func(spec *target.Spec) bool
	MinGoMinor int
}

var platformOverlays = []platformOverlay{
	{
		ImportPath: "internal/goos",
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		ImportPath: "crypto/tls",
		Delete:     []string{"alert.go", "auth.go", "cache.go", "cipher_suites.go", "common_string.go", "common.go", "conn.go", "defaults_boring.go", "defaults_fips140.go", "defaults.go", "ech.go", "generate_cert.go", "handshake_client_tls13.go", "handshake_client.go", "handshake_messages.go", "handshake_server_tls13.go", "handshake_server.go", "key_agreement.go", "key_schedule.go", "policy.go", "prf.go", "quic.go", "ticket.go", "tls.go"},
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		ImportPath: "crypto/x509",
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		ImportPath: "path/filepath",
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		// GOOS=none has no socket port; net_baremetal.go replaces GOROOT's
		// unix socket layer with the lwIP glue.
		ImportPath: "net",
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		// GOOS=none has no syscall port; syscall_baremetal.go supplies the
		// types, errno table and process/file stubs os and time need.
		ImportPath: "syscall",
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		// path_unix.go is gated on the unix GOOS tag, so GOOS=none leaves
		// Separator/IsPathSeparator/IsAbs/volumeNameLen undefined.
		ImportPath: "internal/filepathlite",
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		// time's zoneinfo file hooks (initLocal, platformZoneSources,
		// open/read/closefd) are gated on the unix GOOS tag.
		ImportPath: "time",
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		// internal/poll's FD type lives in platform files that GOOS=none has
		// none of; a minimal FD keeps the package compiling for os.
		ImportPath: "internal/poll",
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		// os's platform layer (file_posix.go, file_unix.go, stat_unix.go,
		// exec_posix.go, root_unix.go, ...) is tagged unix; GOOS=none needs
		// its own implementation.
		ImportPath: "os",
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		ImportPath: "internal/goarch",
		Applies:    needsBareMetalGoarch,
	},
	{
		ImportPath: "internal/cpu",
		Applies:    needsBareMetalGoarch,
	},
	{
		ImportPath: "internal/runtime/atomic",
		// stubs.go declares the primitives without bodies (assembly backends
		// provide them); atomic_baremetal.go defines them in pure Go.
		Delete:  []string{"stubs.go"},
		Applies: needsBareMetalGoarch,
	},
	{
		// abi_test.s defines FuncPCTestFn/FuncPCTestFnAddr, referenced only
		// from internal/abi's own tests. Its hand-written PTRSIZE switch has
		// no riscv32/xtensa case (it would emit an 8-byte pointer slot) and
		// its GLOBL/DATA pointer relocations need an assembler backend.
		ImportPath: "internal/abi",
		Delete:     []string{"abi_test.s"},
		Applies:    needsBareMetalGoarch,
	},
	{
		// compare_generic.go is selected for GOARCH values Go has no port
		// for and pushes a //go:linkname definition of runtime.cmpstring that
		// collides with LLGo's runtime overlay; compare_baremetal.go supplies
		// Compare and CompareString without the linkname push.
		ImportPath: "internal/bytealg",
		Delete:     []string{"compare_generic.go"},
		Applies:    needsBareMetalGoarch,
	},
	{
		// runtime_hash32.go/runtime_hash64.go gate the map hash fallbacks on
		// an enumerated GOARCH list that has no riscv32/xtensa entry;
		// hash32_baremetal.go carries the 32-bit fallback for them.
		//
		// runtime.go/runtime_fast32.go/runtime_fast64.go/runtime_faststr.go
		// push //go:linkname definitions of runtime.mapaccess*/mapassign*/
		// mapdelete*, which collide with the map implementation in the
		// freestanding runtime overlay (runtime/freestanding.go). They are
		// removed for bare metal; runtime_baremetal.go keeps the external
		// helper declarations the swissmap package still needs.
		ImportPath: "internal/runtime/maps",
		Delete:     []string{"runtime.go", "runtime_fast32.go", "runtime_fast64.go", "runtime_faststr.go"},
		Applies:    needsBareMetalGoarch,
	},
	{
		// native_endian_little.go/native_endian_big.go gate NativeEndian on an
		// enumerated GOARCH list with no riscv32/xtensa entry.
		ImportPath: "encoding/binary",
		Applies:    needsBareMetalGoarch,
	},
	{
		// Bare-metal targets have no system entropy backend. Replace the
		// upstream reader, including its blocked-read warning timer.
		ImportPath: "crypto/internal/sysrand",
		Delete:     []string{"rand.go"},
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
	},
	{
		// The certified SP 800-90B timing-noise scratch buffer is 32 MiB;
		// bare-metal images replace the source with a 1 KiB buffer and the
		// matching index mask. This adaptation is not FIPS entropy credit.
		ImportPath: "crypto/internal/entropy/v1.0.0",
		Delete:     []string{"entropy.go"},
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
		MinGoMinor: 27,
	},
	{
		// arith_decl.go declares the vector arithmetic helpers without bodies
		// (arith_$GOARCH.s); riscv32 and xtensa have no assembly file, so the
		// overlay routes them to the pure-Go *_g implementations in arith.go.
		ImportPath: "math/big",
		Delete:     []string{"arith_decl.go"},
		Applies:    needsBareMetalGoarch,
	},
	{
		// Go 1.27's internal/strconv decimal helpers use uint64 division and
		// generic slice growth; the overlay keeps the same output bytes while
		// routing 32-bit values through uint32 hardware division and direct
		// digit stores on bare metal.
		ImportPath: "internal/strconv",
		Delete:     []string{"itoa.go"},
		Applies:    func(spec *target.Spec) bool { return spec.IsBareMetal() },
		MinGoMinor: 27,
	},
}

// needsBareMetalGoarch reports whether a bare-metal target's GOARCH has no
// upstream GOROOT port, so internal/goarch, internal/cpu and
// internal/runtime/atomic need LLGo's bare-metal sources.
func needsBareMetalGoarch(spec *target.Spec) bool {
	if spec == nil || !spec.IsBareMetal() {
		return false
	}
	switch spec.GOARCH {
	case "riscv32", "xtensa":
		return true
	}
	return false
}

func platformOverlayFor(pkgPath string) (platformOverlay, bool) {
	for _, po := range platformOverlays {
		if po.ImportPath == pkgPath {
			return po, true
		}
	}
	return platformOverlay{}, false
}

//go:embed _files/runtime/*.go _files/plugin/*.go _files/runtime_cgo/*.go _files/internal/goos/*.go _files/internal/goarch/*.go _files/internal/cpu/*.go _files/internal/runtime/atomic/*.go _files/internal/bytealg/*.go _files/internal/runtime/maps/*.go _files/internal/strconv/*.go _files/syscall/*.go _files/net/*.go _files/path/filepath/*.go _files/crypto/x509/*.go _files/crypto/tls/*.go _files/internal/filepathlite/*.go _files/time/*.go _files/internal/poll/*.go _files/os/*.go _files/encoding/binary/*.go _files/crypto/internal/sysrand/*.go _files/crypto/internal/entropy/v1.0.0/*.go _files/math/big/*.go
var embeddedFS embed.FS

// IsOverlaid reports whether pkgPath is one of the three overlaid stdlib packages.
func IsOverlaid(pkgPath string) bool {
	return pkgPath == "runtime" || pkgPath == "plugin" || pkgPath == "runtime/cgo"
}

// Config configures resolution of overlaid stdlib packages and GOROOT reuse.
type Config struct {
	Target            *target.Spec
	GOROOT            string   // Optional GOROOT path for reusing unmodified pure-Go runtime files & BuildOverlayMap
	GoVersion         string   // Optional version string (e.g. "go1.27.4" or "1.24")
	GoMinor           int      // Optional explicit minor version override (>= 24); 0 auto-detects
	Freestanding      bool     // Force freestanding zero-dependency runtime (auto-true for wasm/embedded)
	GCProfile         string   // Optional GC profile ("none", "compact", "precise"); defaults to Target.GC
	Scheduler         string   // Optional scheduler mode ("none", "stackless", "cooperative"); defaults to Target.Scheduler
	Sanitizer         bool     // True for -asan/-race/-msan builds (selects pthread_create workers on Linux)
	DisableMemProfile bool     // True when closed-world IPA proves MemProfile is unreachable (selects llgo_mprof_pruned)
	BuildTags         []string // Optional user build tags (normalized; protected target/runtime tags are ignored)
}

// CacheKey returns a deterministic cache key for BuildOverlayMap / Resolve
// incorporating normalized target, Go version, runtime profile, sanitizer, and
// user BuildTags fields.
func (c Config) CacheKey() string {
	var b strings.Builder
	writeField := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
		b.WriteByte('|')
	}
	var (
		goos, goarch, triple, wasmProvider          string
		ptrSize                                     int64
		bareMetal, bareMetalStdio, wasm, emscripten bool
		freestanding                                = c.Freestanding
		gcProfile                                   = strings.ToLower(strings.TrimSpace(c.GCProfile))
		scheduler                                   = strings.ToLower(strings.TrimSpace(c.Scheduler))
	)
	if c.Target != nil {
		goos = c.Target.GOOS
		goarch = c.Target.GOARCH
		triple = c.Target.Triple
		wasmProvider = c.Target.WasmProvider
		ptrSize = c.Target.PtrSize()
		bareMetal = c.Target.IsBareMetal()
		bareMetalStdio = isBareMetalStdioSpec(c.Target)
		wasm = c.Target.IsWasm()
		emscripten = isEmscriptenWasmSpec(c.Target)
		freestanding = isFreestandingConfig(c)
		if rtCap, err := rtcontract.ResolveRuntimeCapability(c.Target, c.GCProfile, c.Scheduler); err == nil {
			gcProfile = rtCap.GCName
			scheduler = rtCap.SchedName
		} else {
			if gcProfile == "" {
				gcProfile = strings.ToLower(strings.TrimSpace(c.Target.GC))
			}
			if scheduler == "" {
				scheduler = strings.ToLower(strings.TrimSpace(c.Target.Scheduler))
			}
			gcProfile = "invalid:" + gcProfile
			scheduler = "invalid:" + scheduler
		}
	}
	writeField(goos)
	writeField(goarch)
	writeField(triple)
	writeField(wasmProvider)
	writeField(strconv.FormatInt(ptrSize, 10))
	writeField(strconv.FormatBool(bareMetal))
	writeField(strconv.FormatBool(bareMetalStdio))
	writeField(strconv.FormatBool(wasm))
	writeField(strconv.FormatBool(emscripten))
	writeField(c.GOROOT)
	writeField(strings.TrimSpace(c.GoVersion))
	writeField(strconv.Itoa(c.GoMinor))
	writeField(strconv.FormatBool(freestanding))
	writeField(gcProfile)
	writeField(scheduler)
	writeField(strconv.FormatBool(c.Sanitizer))
	writeField(strconv.FormatBool(c.DisableMemProfile))
	tags := NormalizeBuildTags(c.BuildTags)
	writeField(strconv.Itoa(len(tags)))
	for _, tag := range tags {
		writeField(tag)
	}
	return b.String()
}

var protectedOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true,
	"freebsd": true, "hurd": true, "illumos": true, "ios": true,
	"js": true, "linux": true, "nacl": true, "netbsd": true,
	"none": true, "openbsd": true, "plan9": true, "solaris": true,
	"tamago": true, "wasip1": true, "windows": true, "zos": true,
}

var protectedArch = map[string]bool{
	"386": true, "amd64": true, "amd64p32": true, "arm": true, "armbe": true,
	"arm64": true, "arm64be": true, "avr": true, "loong64": true, "mips": true,
	"mipsle": true, "mips64": true, "mips64le": true, "mips64p32": true,
	"mips64p32le": true, "ppc": true, "ppc64": true, "ppc64le": true,
	"riscv": true, "riscv32": true, "riscv64": true, "s390": true, "s390x": true,
	"sparc": true, "sparc64": true, "wasm": true, "xtensa": true,
}

var protectedRuntimeTags = map[string]bool{
	"unix":              true,
	"llgo":              true,
	"gc":                true,
	"gccgo":             true,
	"cgo":               true,
	"embedded":          true,
	"baremetal":         true,
	"baremetal_stdio":   true,
	"freestanding":      true,
	"32bit":             true,
	"64bit":             true,
	"asan":              true,
	"race":              true,
	"msan":              true,
	"tsan":              true,
	"llgo_sanitizer":    true,
	"llgo_mprof_pruned": true,
	"wasm_emscripten":   true,
	"go1":               true,
	"goexperiment":      true,
}

// IsProtectedBuildTag reports whether tag is reserved for target, OS, arch,
// Go version, GC, scheduler, sanitizer, or freestanding runtime selection and
// therefore cannot be supplied or spoofed through Config.BuildTags.
func IsProtectedBuildTag(tag string) bool {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return true
	}
	if protectedOS[tag] || protectedArch[tag] || protectedRuntimeTags[tag] {
		return true
	}
	if strings.HasPrefix(tag, "go1.") ||
		strings.HasPrefix(tag, "goexperiment.") ||
		strings.HasPrefix(tag, "gc_") ||
		strings.HasPrefix(tag, "sched_") {
		return true
	}
	if prefix, _, ok := strings.Cut(tag, "."); ok && protectedArch[prefix] {
		return true
	}
	return false
}

// NormalizeBuildTags returns a canonical sorted, deduplicated list of trimmed
// user build tags with empty entries and protected target/runtime tags removed.
func NormalizeBuildTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		tag := strings.TrimSpace(raw)
		if tag == "" || IsProtectedBuildTag(tag) {
			continue
		}
		out = append(out, tag)
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// SourceFile represents one resolved Go source file in an overlaid package.
type SourceFile struct {
	Name       string // Virtual name or absolute GOROOT path when FromGOROOT is true
	Src        []byte
	FromGOROOT bool
}

// PackageSet is the deterministic set of source files and metadata for one
// resolved overlaid standard library package.
type PackageSet struct {
	ImportPath        string
	Dir               string
	GoVersion         string
	GoMinor           int
	Freestanding      bool
	GCProfile         string
	Scheduler         string
	Sanitizer         bool
	DisableMemProfile bool
	BuildTags         []string
	Sources           []SourceFile
	ReusedGOROOT      []string
	Hash              [32]byte
}

// Resolve selects and materializes the Go source files for pkgPath ("runtime",
// "plugin", "runtime/cgo", or an applicable bare-metal platform package)
// matching cfg.Target and the detected Go minor version (>= 1.24).
func Resolve(pkgPath string, cfg Config) (*PackageSet, error) {
	return resolvePackageSet(pkgPath, cfg, true)
}

func resolvePackageSet(pkgPath string, cfg Config, needHash bool) (*PackageSet, error) {
	po, isPlatform := platformOverlayFor(pkgPath)
	if !IsOverlaid(pkgPath) && !isPlatform {
		return nil, fmt.Errorf("overlay: package %q is not overlaid (only runtime, plugin, runtime/cgo)", pkgPath)
	}
	if cfg.Target == nil {
		return nil, fmt.Errorf("overlay: missing target.Spec")
	}
	if isPlatform && !po.Applies(cfg.Target) {
		return nil, fmt.Errorf("overlay: platform package %q has no overlay for target %s/%s", pkgPath, cfg.Target.GOOS, cfg.Target.GOARCH)
	}

	goMinor, goVer, err := resolveGoVersion(cfg)
	if err != nil {
		return nil, err
	}
	if isPlatform && goMinor < po.MinGoMinor {
		return nil, fmt.Errorf("overlay: platform package %q requires Go 1.%d+", pkgPath, po.MinGoMinor)
	}
	rtCap, err := rtcontract.ResolveRuntimeCapability(cfg.Target, cfg.GCProfile, cfg.Scheduler)
	if err != nil {
		return nil, fmt.Errorf("overlay: %w", err)
	}
	freestanding := isFreestandingConfig(cfg)

	var embedDir string
	switch pkgPath {
	case "runtime":
		embedDir = "_files/runtime"
	case "plugin":
		embedDir = "_files/plugin"
	case "runtime/cgo":
		embedDir = "_files/runtime_cgo"
	default:
		if isPlatform {
			embedDir = "_files/" + pkgPath
		}
	}

	entries, err := fs.ReadDir(embeddedFS, embedDir)
	if err != nil {
		// Platform overlays that only delete GOROOT files have no _files dir.
		if !isPlatform || !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("overlay: read embedded %s: %w", embedDir, err)
		}
		entries = nil
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})

	buildTags := NormalizeBuildTags(cfg.BuildTags)
	eval := makeTagEvaluator(cfg.Target, goMinor, freestanding, rtCap, cfg.Sanitizer, cfg.DisableMemProfile, buildTags)

	ps := &PackageSet{
		ImportPath:        pkgPath,
		Dir:               "<llgo/overlay/" + pkgPath + ">",
		GoVersion:         goVer,
		GoMinor:           goMinor,
		Freestanding:      freestanding,
		GCProfile:         rtCap.GCName,
		Scheduler:         rtCap.SchedName,
		Sanitizer:         cfg.Sanitizer,
		DisableMemProfile: cfg.DisableMemProfile,
		BuildTags:         buildTags,
	}

	if pkgPath == "runtime" {
		constsSrc := fmt.Sprintf(`package runtime

const (
	GOOS             = %q
	GOARCH           = %q
	defaultGOROOT    = %q
	defaultGoVersion = %q
)
`, cfg.Target.GOOS, cfg.Target.GOARCH, cfg.GOROOT, goVer)
		ps.Sources = append(ps.Sources, SourceFile{
			Name: "target_consts.go",
			Src:  []byte(constsSrc),
		})
	}

	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".go") {
			continue
		}
		data, err := embeddedFS.ReadFile(embedDir + "/" + ent.Name())
		if err != nil {
			return nil, fmt.Errorf("overlay: read %s/%s: %w", embedDir, ent.Name(), err)
		}
		matched, err := matchBuildTags(data, eval)
		if err != nil {
			return nil, fmt.Errorf("overlay: parse build tag in %s/%s: %w", embedDir, ent.Name(), err)
		}
		if !matched {
			continue
		}
		ps.Sources = append(ps.Sources, SourceFile{
			Name: ent.Name(),
			Src:  data,
		})
	}

	if pkgPath == "runtime" && !freestanding {
		reused := gorootReuseFiles()
		if cfg.GOROOT != "" {
			for _, rel := range reused {
				abs := filepath.Join(cfg.GOROOT, "src", "runtime", rel)
				data, err := os.ReadFile(abs)
				if err != nil {
					return nil, fmt.Errorf("overlay: reuse GOROOT src/runtime/%s: %w", rel, err)
				}
				ps.Sources = append(ps.Sources, SourceFile{
					Name:       abs,
					Src:        data,
					FromGOROOT: true,
				})
				ps.ReusedGOROOT = append(ps.ReusedGOROOT, rel)
			}
		} else {
			ps.ReusedGOROOT = append(ps.ReusedGOROOT, reused...)
		}
	}

	if needHash {
		ps.Hash = computePackageHash(ps)
	}
	return ps, nil
}

// BuildOverlayMap constructs a virtual file overlay map suitable for
// packages.Config.Overlay covering all three overlaid stdlib packages
// ("runtime", "plugin", "runtime/cgo") under cfg.GOROOT/src/.
//
// Existing non-reused GOROOT .go/.s files in those three directories are marked
// deleted (nil bytes), unmodified reused pure-Go GOROOT files are preserved,
// and selected overlay files are materialized with their //go:build gate
// stripped so downstream loaders need no custom build tags.
func BuildOverlayMap(cfg Config) (map[string][]byte, error) {
	if cfg.GOROOT == "" {
		return nil, fmt.Errorf("overlay: BuildOverlayMap requires Config.GOROOT")
	}
	if cfg.Target == nil {
		return nil, fmt.Errorf("overlay: BuildOverlayMap requires Config.Target")
	}

	ov := make(map[string][]byte, 256)
	for _, pkgPath := range OverlaidPackages {
		ps, err := resolvePackageSet(pkgPath, cfg, false)
		if err != nil {
			return nil, err
		}
		pkgDir := filepath.Join(cfg.GOROOT, "src", filepath.FromSlash(pkgPath))
		reusedSet := make(map[string]bool, len(ps.ReusedGOROOT))
		for _, r := range ps.ReusedGOROOT {
			reusedSet[r] = true
		}

		if entries, err := os.ReadDir(pkgDir); err == nil {
			for _, ent := range entries {
				if ent.IsDir() {
					continue
				}
				name := ent.Name()
				if !strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, ".s") && !strings.HasSuffix(name, ".h") {
					continue
				}
				if reusedSet[name] {
					continue
				}
				ov[filepath.Join(pkgDir, name)] = nil
			}
		}

		for _, sf := range ps.Sources {
			if sf.FromGOROOT {
				continue
			}
			vpath := filepath.Join(pkgDir, "llgo_overlay_"+sf.Name)
			ov[vpath] = stripLeadingBuildTag(sf.Src)
		}
	}

	goMinor, _, err := resolveGoVersion(cfg)
	if err != nil {
		return nil, err
	}
	for _, po := range platformOverlays {
		if !po.Applies(cfg.Target) || goMinor < po.MinGoMinor {
			continue
		}
		ps, err := resolvePackageSet(po.ImportPath, cfg, false)
		if err != nil {
			return nil, err
		}
		pkgDir := filepath.Join(cfg.GOROOT, "src", filepath.FromSlash(po.ImportPath))
		for _, name := range po.Delete {
			ov[filepath.Join(pkgDir, name)] = nil
		}
		for _, sf := range ps.Sources {
			if sf.FromGOROOT {
				continue
			}
			ov[filepath.Join(pkgDir, "llgo_overlay_"+sf.Name)] = stripLeadingBuildTag(sf.Src)
		}
	}
	return ov, nil
}

// addBareMetalGOOSOverlay synthesizes internal/goos/llgo_overlay_zgoos_none.go
// from GOROOT's zgoos_wasip1.go when targeting bare-metal (effective GOOS="none")
// so unmodified stdlib packages referencing internal/goos compile cleanly across
// all Go 1.24+ versions without GOROOT source patches.
func addBareMetalGOOSOverlay(ov map[string][]byte, goroot string) {
	goosDir := filepath.Join(goroot, "src", "internal", "goos")
	raw, err := os.ReadFile(filepath.Join(goosDir, "zgoos_wasip1.go"))
	if err != nil {
		return
	}
	src := string(stripLeadingBuildTag(raw))
	src = strings.ReplaceAll(src, "`wasip1`", "`none`")
	src = strings.ReplaceAll(src, `"wasip1"`, `"none"`)
	src = strings.ReplaceAll(src, "= 1", "= 0")
	ov[filepath.Join(goosDir, "llgo_overlay_zgoos_none.go")] = []byte(src)
}

func isFreestandingConfig(cfg Config) bool {
	if cfg.Freestanding {
		return true
	}
	if cfg.Target == nil {
		return false
	}
	if cfg.Target.IsBareMetal() {
		return true
	}
	// WebAssembly uses the full GOROOT-backed runtime overlay (SwissMap,
	// stdlib hooks, reflect, os/syscall) whenever GOROOT is supplied, and uses
	// the zero-dependency freestanding runtime when GOROOT is omitted.
	return cfg.Target.IsWasm() && strings.TrimSpace(cfg.GOROOT) == ""
}

func gorootReuseFiles() []string {
	return []string{"complex.go", "float.go", "utf8.go"}
}

func is32BitTarget(spec *target.Spec) bool {
	if spec == nil {
		return false
	}
	if ps := spec.PtrSize(); ps == 4 {
		return true
	} else if ps == 8 {
		return false
	}
	switch spec.GOARCH {
	case "386", "arm", "wasm", "mips", "mipsle", "riscv":
		return true
	default:
		return false
	}
}

func resolveGoVersion(cfg Config) (minor int, version string, err error) {
	version = strings.TrimSpace(cfg.GoVersion)
	if version == "" && cfg.GOROOT != "" {
		if data, rerr := os.ReadFile(filepath.Join(cfg.GOROOT, "VERSION")); rerr == nil {
			first, _, _ := strings.Cut(strings.TrimSpace(string(data)), "\n")
			version = strings.TrimSpace(first)
		}
	}
	if cfg.GoMinor > 0 {
		minor = cfg.GoMinor
		if version == "" {
			version = fmt.Sprintf("go1.%d", minor)
		}
	} else if version != "" {
		minor = parseGoMinor(version)
	}
	if minor == 0 {
		minor = 27
		if version == "" {
			version = "go1.27"
		}
	}
	if minor < MinGoMinor {
		return 0, "", fmt.Errorf("overlay: Go 1.%d is unsupported (minimum is Go 1.%d)", minor, MinGoMinor)
	}
	if !strings.HasPrefix(version, "go") {
		version = "go" + version
	}
	return minor, version, nil
}

func parseGoMinor(ver string) int {
	s := strings.TrimSpace(ver)
	s = strings.TrimPrefix(s, "go")
	if !strings.HasPrefix(s, "1.") {
		return 0
	}
	rest := s[2:]
	n := 0
	for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
		n++
	}
	if n == 0 {
		return 0
	}
	v, err := strconv.Atoi(rest[:n])
	if err != nil {
		return 0
	}
	return v
}

func isEmscriptenWasmSpec(spec *target.Spec) bool {
	if spec == nil || !spec.IsWasm() || !strings.EqualFold(spec.GOOS, "js") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(spec.WasmProvider), "emscripten") ||
		slices.Contains(spec.BuildTags, "llgo.wasm.emscripten") ||
		slices.Contains(spec.BuildTags, "llgo.wasm.emscripten.memory64") ||
		spec.PtrSize() == 8
}

func isBareMetalStdioSpec(spec *target.Spec) bool {
	if spec == nil || !spec.IsBareMetal() {
		return false
	}
	return slices.Contains(spec.BuildTags, "llgo.baremetal.stdio") ||
		slices.Contains(spec.BuildTags, "esp")
}

func makeTagEvaluator(spec *target.Spec, goMinor int, freestanding bool, rtCap rtcontract.RuntimeCapability, sanitizer, disableMemProfile bool, buildTags []string) func(string) bool {
	isWasm := spec.IsWasm()
	isEmscripten := isEmscriptenWasmSpec(spec)
	isEmbedded := spec.IsBareMetal()
	isBareMetalStdio := isBareMetalStdioSpec(spec)
	isAVR := strings.EqualFold(spec.GOARCH, "avr") || strings.HasPrefix(strings.ToLower(strings.TrimSpace(spec.Triple)), "avr")
	isESP := slices.Contains(spec.BuildTags, "esp")
	// Bare-metal builds compile with GOOS=none even when a legacy board JSON
	// still names a host GOOS.
	goos := spec.GOOS
	if isEmbedded {
		goos = "none"
	}
	var userTags map[string]bool
	if len(buildTags) > 0 {
		userTags = make(map[string]bool, len(buildTags))
		for _, tag := range buildTags {
			if tag != "" && !IsProtectedBuildTag(tag) {
				userTags[tag] = true
			}
		}
	}
	return func(tag string) bool {
		if isEmbedded {
			switch tag {
			case "darwin", "linux", "windows", "unix", "wasip1", "js":
				return false
			}
		}
		switch tag {
		case "llgo":
			return true
		case goos, spec.GOARCH:
			return true
		case "unix":
			switch spec.GOOS {
			case "aix", "android", "darwin", "dragonfly", "freebsd", "hurd", "illumos", "ios", "linux", "netbsd", "openbsd", "solaris":
				return true
			}
			return false
		case "wasm":
			return isWasm
		case "wasm_emscripten":
			return isEmscripten
		case "avr":
			return isAVR
		case "esp":
			return isESP
		case "embedded", "baremetal":
			return isEmbedded
		case "baremetal_stdio":
			return isBareMetalStdio
		case "freestanding":
			return freestanding
		case "gc_nogc":
			return rtCap.OverlayNoGC
		case "sched_none":
			return rtCap.OverlaySchedNone
		case "sched_coop":
			return rtCap.SchedMode == rtcontract.SchedCooperative
		case "sched_m":
			return rtCap.SchedMode == rtcontract.SchedMultiM
		case "llgo_sanitizer":
			return sanitizer
		case "llgo_mprof_pruned":
			return disableMemProfile
		case "32bit":
			return is32BitTarget(spec)
		case "64bit":
			return !is32BitTarget(spec)
		}
		if strings.HasPrefix(tag, "go1.") {
			if m := parseGoMinor(tag); m > 0 {
				return goMinor >= m
			}
			return false
		}
		if IsProtectedBuildTag(tag) {
			return false
		}
		return userTags[tag]
	}
}

func matchBuildTags(src []byte, eval func(string) bool) (bool, error) {
	expr, err := extractBuildConstraint(src)
	if err != nil {
		return false, err
	}
	if expr == nil {
		return true, nil
	}
	return expr.Eval(eval), nil
}

func extractBuildConstraint(src []byte) (constraint.Expr, error) {
	lines := bytes.Split(src, []byte{'\n'})
	for _, raw := range lines {
		line := strings.TrimSpace(string(raw))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "package ") {
			return nil, nil
		}
		if constraint.IsGoBuild(line) {
			return constraint.Parse(line)
		}
	}
	return nil, nil
}

func stripLeadingBuildTag(src []byte) []byte {
	lines := bytes.Split(src, []byte{'\n'})
	out := make([][]byte, 0, len(lines))
	stripped := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(string(line))
		if !stripped && constraint.IsGoBuild(trimmed) {
			stripped = true
			continue
		}
		out = append(out, line)
	}
	return bytes.Join(out, []byte{'\n'})
}

func computePackageHash(ps *PackageSet) [32]byte {
	return computePackageHashWithTag(ps, "llgo-runtime-overlay-v2\x00")
}

func computePackageHashWithTag(ps *PackageSet, tag string) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeStr := func(s string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	h.Write([]byte(tag))
	writeStr(ps.ImportPath)
	writeStr(ps.GoVersion)
	binary.LittleEndian.PutUint64(buf[:], uint64(ps.GoMinor))
	h.Write(buf[:])
	if ps.Freestanding {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	if ps.Sanitizer {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	if ps.DisableMemProfile {
		h.Write([]byte{1})
	} else {
		h.Write([]byte{0})
	}
	writeStr(ps.GCProfile)
	writeStr(ps.Scheduler)
	binary.LittleEndian.PutUint64(buf[:], uint64(len(ps.BuildTags)))
	h.Write(buf[:])
	for _, tag := range ps.BuildTags {
		writeStr(tag)
	}
	binary.LittleEndian.PutUint64(buf[:], uint64(len(ps.Sources)))
	h.Write(buf[:])
	for _, sf := range ps.Sources {
		writeStr(sf.Name)
		binary.LittleEndian.PutUint64(buf[:], uint64(len(sf.Src)))
		h.Write(buf[:])
		h.Write(sf.Src)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}
