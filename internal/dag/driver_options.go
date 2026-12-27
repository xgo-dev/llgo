package dag

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"go/token"
	"go/version"
	"os"
	"path/filepath"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/internal/parser"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
)

type parsedNodeFiles struct {
	node       *packages.GraphNode
	fset       *token.FileSet
	files      []*parser.ParsedFile
	rawSources map[string][]byte
	rawBytes   int64
	diags      []diag.Diagnostic
}

func (d *Driver) parseNodeGoFiles(node *packages.GraphNode, spec *target.Spec, overlay map[string][]byte) (*parsedNodeFiles, error) {
	res := &parsedNodeFiles{
		node:       node,
		fset:       token.NewFileSet(),
		files:      make([]*parser.ParsedFile, 0, len(node.GoFiles)),
		rawSources: make(map[string][]byte, len(node.GoFiles)),
	}
	var hook func(string)
	if d != nil {
		if fn := d.parseHook.Load(); fn != nil {
			hook = *fn
		}
	}
	for _, gf := range node.GoFiles {
		srcBytes, err := readSourceBytes(gf, node, overlay)
		if err != nil {
			return res, fmt.Errorf("dag: read %s: %w", gf, err)
		}
		res.rawSources[gf] = srcBytes
		res.rawBytes += int64(len(srcBytes))
		if hook != nil {
			hook(gf)
		}
		pf, parseErr := parser.ParseFile(res.fset, gf, srcBytes, spec.GOOS, spec.GOARCH, node.Scope())
		if pf != nil {
			res.diags = append(res.diags, pf.Diagnostics()...)
		}
		if parseErr != nil {
			return res, fmt.Errorf("dag: parse %s: %w", gf, parseErr)
		}
		if pf == nil || pf.AST == nil {
			return res, fmt.Errorf("dag: parse %s: empty AST", gf)
		}
		res.files = append(res.files, pf)
	}
	return res, nil
}

func validateBuildConfig(cfg build.Config) error {
	if cfg.ASan && cfg.Race {
		return errors.New("dag: -asan and -race cannot be enabled together")
	}
	if cfg.MSan && (cfg.ASan || cfg.Race) {
		return errors.New("dag: -msan cannot be enabled together with -asan or -race")
	}
	if cfg.PthreadStackSize < 0 {
		return fmt.Errorf("dag: -pthread-stack-size must be >= 0 (got %d)", cfg.PthreadStackSize)
	}
	if !cfg.DebugArtifact.Valid() {
		return fmt.Errorf("dag: invalid debug artifact mode %d", uint8(cfg.DebugArtifact))
	}
	if cfg.Cover {
		return errors.New("dag: -cover coverage instrumentation is not yet supported")
	}
	if pgo := strings.TrimSpace(cfg.PGOProfile); pgo != "" && !strings.EqualFold(pgo, "off") {
		return fmt.Errorf("dag: -pgo=%q is not yet supported (omit -pgo or pass -pgo=off)", cfg.PGOProfile)
	}
	if _, err := parseLTOMode(cfg.LTO); err != nil {
		return err
	}
	if !cfg.CRTMode.Valid() {
		return fmt.Errorf("dag: unsupported CRT mode %s", cfg.CRTMode)
	}
	if _, err := build.ParseWindowsCRT(cfg.WindowsCRT); err != nil {
		return fmt.Errorf("dag: %w", err)
	}
	if !cfg.PCLNMode.Valid() {
		return fmt.Errorf("dag: invalid PCLN mode %d", uint8(cfg.PCLNMode))
	}
	if !cfg.PCLNLoad.Valid() {
		return fmt.Errorf("dag: invalid PCLN loading policy %q", cfg.PCLNLoad)
	}
	if err := build.ValidateModMode(cfg.ModMode); err != nil {
		return fmt.Errorf("dag: %w", err)
	}
	if gv := strings.TrimSpace(cfg.GoVersion); gv != "" && !version.IsValid(gv) {
		return fmt.Errorf("dag: invalid Go language version %q", cfg.GoVersion)
	}
	return nil
}

func (d *Driver) effectiveDiskCacheForConfig(cfg build.Config) (*DiskCache, error) {
	clean := strings.TrimSpace(cfg.CacheDir)
	if clean == "" {
		clean = d.diskCache.Dir()
	} else {
		clean = filepath.Clean(clean)
	}
	if !cfg.ForceRebuild && clean == d.diskCache.Dir() {
		return d.diskCache, nil
	}
	return OpenDiskCache(clean, DiskCacheOptions{
		Verify:      d.diskCache.Verify(),
		BypassReads: cfg.ForceRebuild,
	})
}

func effectiveUserOverlay(cfg build.Config) (map[string][]byte, error) {
	if strings.TrimSpace(cfg.OverlayFile) == "" {
		return cfg.Overlay, nil
	}
	fromFile, err := build.LoadOverlayFile(cfg.Dir, cfg.OverlayFile)
	if err != nil {
		return nil, err
	}
	return build.MergeOverlay(fromFile, cfg.Overlay), nil
}

func applyEffectiveGoVersion(node *packages.GraphNode, cfg build.Config) *packages.GraphNode {
	gv := strings.TrimSpace(cfg.GoVersion)
	if node == nil || gv == "" || node.IsStd() || node.GoVersion == gv {
		return node
	}
	cp := *node
	cp.GoVersion = gv
	return &cp
}

func resolveConfigFilePath(dir, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) && strings.TrimSpace(dir) != "" {
		p = filepath.Join(dir, p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func mixBuildOptionsDigest(base [32]byte, cfg build.Config) ([32]byte, error) {
	modMode := strings.TrimSpace(cfg.ModMode)
	modFile := strings.TrimSpace(cfg.ModFile)
	overlayFile := strings.TrimSpace(cfg.OverlayFile)
	if modMode == "" && modFile == "" && !cfg.ModCacheRW && overlayFile == "" {
		return base, nil
	}
	h := sha256.New()
	writeLenStr(h, "llgo-build-opts-v1")
	h.Write(base[:])
	writeLenStr(h, modMode)
	h.Write([]byte{boolByte(cfg.ModCacheRW)})
	for _, item := range []struct {
		tag  string
		path string
	}{
		{"modfile", modFile},
		{"overlay", overlayFile},
	} {
		writeLenStr(h, item.tag)
		if item.path == "" {
			h.Write([]byte{0})
			continue
		}
		abs := resolveConfigFilePath(cfg.Dir, item.path)
		raw, err := os.ReadFile(abs)
		if err != nil {
			return [32]byte{}, fmt.Errorf("dag: digest %s %q: %w", item.tag, item.path, err)
		}
		h.Write([]byte{1})
		writeLenStr(h, abs)
		sum := sha256.Sum256(raw)
		h.Write(sum[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out, nil
}

func hasBuildIDFlag(flags []string) bool {
	for _, f := range flags {
		if strings.Contains(f, "--build-id") {
			return true
		}
	}
	return false
}

// LoadPackageGraph resolves the package graph for patterns using the driver's
// effective target, Go toolchain, runtime overlay, and module/overlay options.
func (d *Driver) LoadPackageGraph(cfg build.Config, patterns ...string) (*packages.Graph, error) {
	if d == nil || d.closed.Load() {
		return nil, errors.New("dag: driver is nil or closed")
	}
	if err := validateBuildConfig(cfg); err != nil {
		return nil, err
	}
	spec, err := d.resolveTarget(cfg.Target)
	if err != nil {
		return nil, err
	}
	goTC, err := d.resolveGoToolchain(cfg)
	if err != nil {
		return nil, err
	}
	userOverlay, err := effectiveUserOverlay(cfg)
	if err != nil {
		return nil, err
	}
	effectiveOverlay, _, err := d.effectiveOverlayMapWithRuntime(spec, goTC, cfg.GCProfile, cfg.CoroMode, cfg.ASan || cfg.Race || cfg.MSan, cfg.BuildTags, userOverlay)
	if err != nil {
		return nil, err
	}
	effectiveTags := effectiveBuildTagsForConfig(cfg.BuildTags, cfg.GCProfile, spec)
	pkgCfg := packages.Config{
		Dir:         cfg.Dir,
		Target:      spec,
		GoToolchain: goTC,
		BuildTags:   effectiveTags,
		ModMode:     cfg.ModMode,
		ModFile:     cfg.ModFile,
		ModCacheRW:  cfg.ModCacheRW,
		Overlay:     effectiveOverlay,
	}
	return pkgCfg.LoadGraph(patterns...)
}
