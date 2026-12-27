package crosscompile

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

// LinuxSysroot describes a resolved Linux cross-compilation sysroot directory.
type LinuxSysroot struct {
	Path   string
	Triple string
	Cached bool
}

// LinuxSysrootSpec describes a downloadable, SHA-256 pinned Linux sysroot
// archive for automated cache installation.
type LinuxSysrootSpec struct {
	Triple        string
	URL           string
	SHA256        string
	ArchiveSubDir string
}

func sanitizeSysrootTriple(triple string) string {
	triple = strings.TrimSpace(triple)
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		default:
			return '-'
		}
	}, triple)
}

// LinuxSysrootCacheDir returns the cache directory for a Linux target triple's
// sysroot under cfg.CrosscompileCacheDir().
func LinuxSysrootCacheDir(cfg EnvConfig, triple string) string {
	return filepath.Join(cfg.CrosscompileCacheDir(), "sysroot-"+sanitizeSysrootTriple(triple))
}

func validateSysrootDir(path string) (string, error) {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory")
	}
	return canonical, nil
}

// ResolveLinuxSysroot locates a Linux cross-compilation sysroot in precedence order:
//  1. explicit path (returns an error if invalid),
//  2. LLGO_LINUX_SYSROOT or SYSROOT from cfg (returns an error if invalid),
//  3. bundled <LLGORoot>/crosscompile/sysroot-<triple>,
//  4. cached <CacheDir>/crosscompile/sysroot-<triple>.
//
// When no explicit or environment sysroot is configured and no bundled or cached
// sysroot exists, ResolveLinuxSysroot returns a zero LinuxSysroot and nil error.
func ResolveLinuxSysroot(cfg EnvConfig, spec *target.Spec, explicit string) (LinuxSysroot, error) {
	triple := ""
	if spec != nil {
		triple = spec.EffectiveTriple()
	}

	if explicit = strings.TrimSpace(explicit); explicit != "" {
		canonical, err := validateSysrootDir(explicit)
		if err != nil {
			return LinuxSysroot{}, fmt.Errorf("linux sysroot %q: %w", explicit, err)
		}
		return LinuxSysroot{Path: canonical, Triple: triple}, nil
	}

	for _, envKey := range []string{"LLGO_LINUX_SYSROOT", "SYSROOT"} {
		if envPath := strings.TrimSpace(cfg.LookupEnv(envKey)); envPath != "" {
			canonical, err := validateSysrootDir(envPath)
			if err != nil {
				return LinuxSysroot{}, fmt.Errorf("%s %q: %w", envKey, envPath, err)
			}
			return LinuxSysroot{Path: canonical, Triple: triple}, nil
		}
	}

	if triple == "" {
		return LinuxSysroot{}, nil
	}

	if root := cfg.ResolveLLGORoot(); root != "" {
		bundled := filepath.Join(root, "crosscompile", "sysroot-"+sanitizeSysrootTriple(triple))
		if canonical, err := validateSysrootDir(bundled); err == nil {
			return LinuxSysroot{Path: canonical, Triple: triple}, nil
		}
	}

	cachedDir := LinuxSysrootCacheDir(cfg, triple)
	if canonical, err := validateSysrootDir(cachedDir); err == nil {
		return LinuxSysroot{Path: canonical, Triple: triple, Cached: true}, nil
	}

	return LinuxSysroot{}, nil
}

// EnsureLinuxSysroot ensures the Linux sysroot described by dl is downloaded,
// SHA-256 verified, extracted, and cached atomically under cfg.CrosscompileCacheDir().
func EnsureLinuxSysroot(cfg EnvConfig, dl LinuxSysrootSpec) (LinuxSysroot, error) {
	triple := strings.TrimSpace(dl.Triple)
	if triple == "" {
		return LinuxSysroot{}, fmt.Errorf("linux sysroot triple cannot be empty")
	}
	if strings.TrimSpace(dl.URL) == "" {
		return LinuxSysroot{}, fmt.Errorf("linux sysroot URL cannot be empty for %s", triple)
	}

	dstDir := LinuxSysrootCacheDir(cfg, triple)
	if canonical, err := validateSysrootDir(dstDir); err == nil {
		return LinuxSysroot{Path: canonical, Triple: triple, Cached: true}, nil
	}

	lockFile, err := acquireLock(dstDir + ".lock")
	if err != nil {
		return LinuxSysroot{}, fmt.Errorf("failed to acquire lock: %w", err)
	}
	defer releaseLock(lockFile)

	if canonical, err := validateSysrootDir(dstDir); err == nil {
		return LinuxSysroot{Path: canonical, Triple: triple, Cached: true}, nil
	}

	extracted := dstDir + ".extract"
	if err := os.RemoveAll(extracted); err != nil {
		return LinuxSysroot{}, err
	}
	defer os.RemoveAll(extracted)

	description := "Linux sysroot " + triple
	if err := downloadAndExtractArchiveWithChecksum(dl.URL, extracted, description, dl.SHA256); err != nil {
		return LinuxSysroot{}, err
	}

	srcDir := extracted
	if dl.ArchiveSubDir != "" {
		srcDir = filepath.Join(extracted, filepath.FromSlash(dl.ArchiveSubDir))
	}
	if _, err := validateSysrootDir(srcDir); err != nil {
		return LinuxSysroot{}, fmt.Errorf("extracted Linux sysroot %q: %w", srcDir, err)
	}
	if err := os.RemoveAll(dstDir); err != nil {
		return LinuxSysroot{}, err
	}
	if err := os.Rename(srcDir, dstDir); err != nil {
		return LinuxSysroot{}, fmt.Errorf("publish Linux sysroot %s: %w", triple, err)
	}
	canonical, err := validateSysrootDir(dstDir)
	if err != nil {
		return LinuxSysroot{}, err
	}
	return LinuxSysroot{Path: canonical, Triple: triple, Cached: true}, nil
}

// ApplyLinuxSysrootFlags appends --sysroot=<path> to export's CCFLAGS and
// LDFLAGS and records the resolved sysroot path on export.
func ApplyLinuxSysrootFlags(export *Export, sysroot LinuxSysroot) {
	if export == nil || sysroot.Path == "" {
		return
	}
	flag := "--sysroot=" + sysroot.Path
	if !slices.Contains(export.CCFLAGS, flag) {
		export.CCFLAGS = append(export.CCFLAGS, flag)
	}
	if !slices.Contains(export.LDFLAGS, flag) {
		export.LDFLAGS = append(export.LDFLAGS, flag)
	}
	export.Sysroot = sysroot.Path
	export.SDKPath = sysroot.Path
}
