package dag

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/linker"
	"github.com/xgo-dev/llgo/packages"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func (d *Driver) effectiveDiskCache(overrideDir string) (*DiskCache, error) {
	clean := strings.TrimSpace(overrideDir)
	if clean == "" || filepath.Clean(clean) == d.diskCache.Dir() {
		return d.diskCache, nil
	}
	return OpenDiskCache(clean, DiskCacheOptions{Verify: d.diskCache.verify})
}

func (d *Driver) resolveTarget(explicit *target.Spec) (*target.Spec, error) {
	if explicit != nil {
		return explicit, nil
	}
	d.tcMu.Lock()
	defer d.tcMu.Unlock()
	if d.defaultTgt != nil {
		return d.defaultTgt, nil
	}
	spec, err := target.Resolve("", "", "")
	if err != nil {
		return nil, err
	}
	d.defaultTgt = spec
	return spec, nil
}

func (d *Driver) resolveGoToolchain(cfg build.Config) (*toolchain.GoToolchain, error) {
	if cfg.Toolchain != nil && cfg.Toolchain.Go != nil {
		return cfg.Toolchain.Go, nil
	}
	d.tcMu.Lock()
	defer d.tcMu.Unlock()
	if d.goTC != nil {
		return d.goTC, nil
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		return nil, err
	}
	d.goTC = goTC
	return goTC, nil
}

func (d *Driver) resolveNativeToolchain(cfg build.Config, spec *target.Spec, cacheDir string) (*toolchain.NativeToolchain, error) {
	if cfg.Toolchain != nil && cfg.Toolchain.Native != nil {
		return cfg.Toolchain.Native, nil
	}
	key := spec.GOOS + "/" + spec.GOARCH + "/" + spec.Triple
	d.tcMu.Lock()
	if nt, ok := d.nativeByID[key]; ok {
		d.tcMu.Unlock()
		return nt, nil
	}
	if nt, ok := d.nativeByID["default"]; ok {
		d.tcMu.Unlock()
		return nt, nil
	}
	d.tcMu.Unlock()

	nt, err := toolchain.ResolveNative(toolchain.NativeOptions{Target: spec, CacheDir: cacheDir})
	if err != nil {
		clang, cerr := d.resolveClangPath(nil)
		if cerr != nil {
			return nil, err
		}
		nt = &toolchain.NativeToolchain{Clang: clang}
		if spec.IsDarwin() {
			if out, xerr := exec.Command("xcrun", "--show-sdk-path").Output(); xerr == nil {
				nt.SDKPath = strings.TrimSpace(string(out))
			}
			nt.Linker = "/usr/bin/ld"
		}
	}

	d.tcMu.Lock()
	d.nativeByID[key] = nt
	d.tcMu.Unlock()
	return nt, nil
}

func (d *Driver) resolveClangPath(native *toolchain.NativeToolchain) (string, error) {
	return resolveClangFromConfig(d.clangPath, native)
}

func resolveOutputPath(cfg build.Config, spec *target.Spec, entry *packages.GraphNode) string {
	if cfg.OutputPath != "" {
		if filepath.IsAbs(cfg.OutputPath) || cfg.Dir == "" {
			return cfg.OutputPath
		}
		return filepath.Join(cfg.Dir, cfg.OutputPath)
	}
	name := "a.out"
	if entry != nil {
		if base := filepath.Base(entry.Dir); base != "" && base != "." && base != string(filepath.Separator) {
			name = base
		}
	}
	if spec != nil && spec.IsWindows() && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		name += ".exe"
	}
	if cfg.Dir != "" {
		return filepath.Join(cfg.Dir, name)
	}
	return name
}

func toBackendOptLevel(l build.OptLevel) backend.OptLevel {
	switch l {
	case build.OptO0:
		return backend.OptO0
	case build.OptO1:
		return backend.OptO1
	case build.OptO2:
		return backend.OptO2
	case build.OptO3:
		return backend.OptO3
	case build.OptOs:
		return backend.OptOs
	case build.OptOz:
		return backend.OptOz
	default:
		return backend.OptO0
	}
}

func toLinkerBuildMode(m build.BuildMode) linker.BuildMode {
	switch m {
	case build.ModeCArchive:
		return linker.BuildModeCArchive
	case build.ModeCShared:
		return linker.BuildModeCShared
	case build.ModePlugin:
		return linker.BuildModePlugin
	default:
		return linker.BuildModeExe
	}
}

func toLinkerLTOMode(lto string) linker.LTOMode {
	switch strings.ToLower(strings.TrimSpace(lto)) {
	case "thin":
		return linker.LTOThin
	case "full":
		return linker.LTOFull
	default:
		return linker.LTOOff
	}
}

func appendUniqueStrings(dst []string, items ...string) []string {
	for _, it := range items {
		if it != "" && !slices.Contains(dst, it) {
			dst = append(dst, it)
		}
	}
	return dst
}

func computeTransitiveDeps(
	topo []*packages.GraphNode,
	pkgPathByID map[string]string,
	nodeByPkg map[string]*packages.GraphNode,
) map[string][]string {
	out := make(map[string][]string, len(topo))
	for _, n := range topo {
		p := pkgPathByID[n.ID]
		seen := make(map[string]struct{})
		var visit func(cur *packages.GraphNode)
		visit = func(cur *packages.GraphNode) {
			for _, depID := range cur.Imports {
				dp, ok := pkgPathByID[depID]
				if !ok || dp == p {
					continue
				}
				if _, dup := seen[dp]; dup {
					continue
				}
				seen[dp] = struct{}{}
				if dn := nodeByPkg[dp]; dn != nil {
					visit(dn)
				}
			}
		}
		visit(n)
		list := make([]string, 0, len(seen))
		for dp := range seen {
			list = append(list, dp)
		}
		slices.Sort(list)
		out[p] = list
	}
	return out
}

func hasSpecializableImport(graph *packages.Graph, entry *packages.GraphNode) bool {
	if entry == nil {
		return false
	}
	for _, depID := range entry.Imports {
		p := depID
		if graph != nil {
			if dn := graph.Node(depID); dn != nil && dn.PkgPath != "" {
				p = dn.PkgPath
			}
		}
		switch p {
		case "fmt", "encoding/binary", "encoding/json":
			return true
		}
	}
	return false
}
