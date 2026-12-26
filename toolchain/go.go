package toolchain

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// MinGoMinor is the minimum supported target Go minor release (Go 1.24).
const MinGoMinor = 24

// ResolveGo discovers and fingerprints ONLY the Go toolchain (zero LLVM/native probing).
// Frontend and IDE consumers use ResolveGo so loading pure Go packages succeeds on
// hosts with no LLVM, Clang, or C linker installed.
func ResolveGo(opts GoOptions) (*GoToolchain, error) {
	goroot, err := findGOROOT(opts)
	if err != nil {
		return nil, err
	}

	version, versionRaw, err := readGoVersion(goroot)
	if err != nil {
		return nil, fmt.Errorf("toolchain: resolve Go version in %s: %w", goroot, err)
	}
	minor, ok := parseGoMinor(version)
	if !ok {
		return nil, fmt.Errorf("toolchain: unrecognized Go version %q in %s", version, goroot)
	}
	if minor < MinGoMinor {
		return nil, fmt.Errorf("toolchain: Go %s in %s is unsupported (minimum required: go1.%d)", version, goroot, MinGoMinor)
	}

	requested := strings.TrimSpace(opts.GOTOOLCHAIN)
	if requested == "" {
		requested = strings.TrimSpace(os.Getenv("GOTOOLCHAIN"))
	}
	if err := validateRequestedToolchain(requested, version, minor); err != nil {
		return nil, err
	}

	cgoTool := locateCgoTool(goroot)
	fp := fingerprintGoToolchain(goroot, version, minor, versionRaw, cgoTool)

	return &GoToolchain{
		GOROOT:      goroot,
		Version:     version,
		Minor:       minor,
		CgoTool:     cgoTool,
		fingerprint: fp,
	}, nil
}

func findGOROOT(opts GoOptions) (string, error) {
	// 1. Explicit option overrides everything (no PATH or subprocess needed).
	if gr := strings.TrimSpace(opts.GOROOT); gr != "" {
		return validateGOROOT(gr)
	}

	// 2. Explicit GOROOT environment variable.
	if gr := strings.TrimSpace(os.Getenv("GOROOT")); gr != "" {
		return validateGOROOT(gr)
	}

	// 3. Explicit GOTOOLCHAIN=go1.X.Y cached in CacheDir or GOMODCACHE.
	requested := strings.TrimSpace(opts.GOTOOLCHAIN)
	if requested == "" {
		requested = strings.TrimSpace(os.Getenv("GOTOOLCHAIN"))
	}
	if strings.HasPrefix(requested, "go1.") {
		if gr, ok := findCachedToolchainGOROOT(requested, opts.CacheDir); ok {
			return gr, nil
		}
	}

	// 4. Locate `go` on PATH and infer GOROOT from binary location without spawning
	// a subprocess when standard layout (<goroot>/bin/go or Homebrew <cellar>/libexec) matches.
	if goBin, err := exec.LookPath("go"); err == nil {
		if gr, ok := inferGOROOTFromBinary(goBin); ok {
			return gr, nil
		}
		if out, err := exec.Command(goBin, "env", "GOROOT").Output(); err == nil {
			if gr := strings.TrimSpace(string(out)); gr != "" {
				return validateGOROOT(gr)
			}
		}
	}

	// 5. Fallback to runtime.GOROOT() compiled into the host binary (may be empty
	// under -trimpath builds, so validate its filesystem presence).
	if gr := strings.TrimSpace(runtime.GOROOT()); gr != "" {
		if valid, err := validateGOROOT(gr); err == nil {
			return valid, nil
		}
	}

	// 6. On Linux, probe distro-versioned Go installations (for example,
	// Ubuntu 24.04's golang-1.24-go installs /usr/lib/go-1.24 without /usr/bin/go).
	if runtime.GOOS == "linux" {
		if gr, ok := findVersionedGoRoot(wellKnownLinuxGoRootParents); ok {
			return gr, nil
		}
	}

	return "", fmt.Errorf("toolchain: could not locate GOROOT (set GoOptions.GOROOT, GOROOT env, or put go in PATH)")
}

var wellKnownLinuxGoRootParents = []string{"/usr/lib"}

func findVersionedGoRoot(parents []string) (string, bool) {
	type candidate struct {
		minor int
		path  string
	}
	var cands []candidate
	for _, parent := range parents {
		entries, err := os.ReadDir(parent)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, "go-1.") {
				continue
			}
			minor, ok := parseGoMinor("go1." + strings.TrimPrefix(name, "go-1."))
			if !ok || minor < MinGoMinor {
				continue
			}
			cands = append(cands, candidate{
				minor: minor,
				path:  filepath.Join(parent, name),
			})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].minor != cands[j].minor {
			return cands[i].minor > cands[j].minor
		}
		return cands[i].path < cands[j].path
	})
	for _, c := range cands {
		valid, err := validateGOROOT(c.path)
		if err != nil {
			continue
		}
		ver, _, err := readGoVersion(valid)
		if err != nil {
			continue
		}
		if minor, ok := parseGoMinor(ver); ok && minor >= MinGoMinor {
			return valid, true
		}
	}
	return "", false
}

func validateGOROOT(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("toolchain: invalid GOROOT %q: %w", dir, err)
	}
	abs = filepath.Clean(abs)
	rtDir := filepath.Join(abs, "src", "runtime")
	st, err := os.Stat(rtDir)
	if err != nil || !st.IsDir() {
		return "", fmt.Errorf("toolchain: %s is not a valid GOROOT (missing src/runtime)", abs)
	}
	return abs, nil
}

func inferGOROOTFromBinary(goBin string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(goBin)
	if err != nil {
		resolved = goBin
	}
	// Standard layout: <goroot>/bin/go -> parent of bin is <goroot>.
	parent := filepath.Dir(filepath.Dir(resolved))
	if gr, err := validateGOROOT(parent); err == nil {
		return gr, true
	}
	// Homebrew layout: <prefix>/bin/go -> <prefix>/libexec.
	libexec := filepath.Join(parent, "libexec")
	if gr, err := validateGOROOT(libexec); err == nil {
		return gr, true
	}
	return "", false
}

func findCachedToolchainGOROOT(requested, cacheDir string) (string, bool) {
	// Strip "+auto" or "+path" suffixes from GOTOOLCHAIN syntax.
	ver, _, _ := strings.Cut(requested, "+")
	var searchDirs []string
	if cacheDir != "" {
		searchDirs = append(searchDirs,
			filepath.Join(cacheDir, ver),
			filepath.Join(cacheDir, "toolchains", ver),
		)
	}
	modCache := os.Getenv("GOMODCACHE")
	if modCache == "" {
		if gp := os.Getenv("GOPATH"); gp != "" {
			modCache = filepath.Join(filepath.SplitList(gp)[0], "pkg", "mod")
		} else if home, err := os.UserHomeDir(); err == nil {
			modCache = filepath.Join(home, "go", "pkg", "mod")
		}
	}
	if modCache != "" {
		tcDir := filepath.Join(modCache, "golang.org", "toolchain@v0.0.1-"+ver+"."+runtime.GOOS+"-"+runtime.GOARCH)
		searchDirs = append(searchDirs, tcDir)
	}
	for _, cand := range searchDirs {
		if gr, err := validateGOROOT(cand); err == nil {
			return gr, true
		}
	}
	return "", false
}

func readGoVersion(goroot string) (version string, raw []byte, err error) {
	verFile := filepath.Join(goroot, "VERSION")
	if data, rerr := os.ReadFile(verFile); rerr == nil {
		firstLine, _, _ := strings.Cut(string(data), "\n")
		firstLine = strings.TrimSpace(firstLine)
		if firstLine != "" {
			return firstLine, data, nil
		}
	}
	// Source-tree GOROOT fallback: read internal/goversion/goversion.go `const Version = N`.
	govFile := filepath.Join(goroot, "src", "internal", "goversion", "goversion.go")
	if data, rerr := os.ReadFile(govFile); rerr == nil {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "const Version = ") {
				numStr := strings.Fields(strings.TrimPrefix(line, "const Version = "))[0]
				if n, nerr := strconv.Atoi(numStr); nerr == nil && n > 0 {
					v := fmt.Sprintf("go1.%d", n)
					return v, data, nil
				}
			}
		}
	}
	return "", nil, fmt.Errorf("missing VERSION and src/internal/goversion/goversion.go")
}

func parseGoMinor(ver string) (int, bool) {
	s := strings.TrimSpace(ver)
	if !strings.HasPrefix(s, "go1.") {
		return 0, false
	}
	rest := strings.TrimPrefix(s, "go1.")
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return n, true
}

func validateRequestedToolchain(requested, resolvedVersion string, resolvedMinor int) error {
	if requested == "" || requested == "local" || requested == "auto" {
		return nil
	}
	base, suffix, hasSuffix := strings.Cut(requested, "+")
	if hasSuffix && suffix != "auto" && suffix != "path" {
		return fmt.Errorf("toolchain: invalid GOTOOLCHAIN %q", requested)
	}
	if base == "local" || base == "auto" {
		return nil
	}
	if !strings.HasPrefix(base, "go1.") {
		return fmt.Errorf("toolchain: invalid GOTOOLCHAIN %q", requested)
	}
	reqMinor, ok := parseGoMinor(base)
	if !ok {
		return fmt.Errorf("toolchain: invalid GOTOOLCHAIN %q", requested)
	}
	if reqMinor < MinGoMinor {
		return fmt.Errorf("toolchain: requested GOTOOLCHAIN %q is unsupported (minimum required: go1.%d)", requested, MinGoMinor)
	}
	// Exact match (e.g. "go1.27.4" == "go1.27.4") or minor prefix match ("go1.27" matches "go1.27.4").
	if resolvedVersion == base || strings.HasPrefix(resolvedVersion, base+".") || strings.HasPrefix(resolvedVersion, base+"rc") {
		return nil
	}
	if suffix == "auto" && resolvedMinor >= reqMinor {
		return nil
	}
	return fmt.Errorf("toolchain: requested GOTOOLCHAIN %q does not match resolved Go %s", requested, resolvedVersion)
}

func locateCgoTool(goroot string) string {
	name := "cgo"
	if runtime.GOOS == "windows" {
		name = "cgo.exe"
	}
	p := filepath.Join(goroot, "pkg", "tool", runtime.GOOS+"_"+runtime.GOARCH, name)
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p
	}
	return ""
}

func fingerprintGoToolchain(goroot, version string, minor int, versionRaw []byte, cgoTool string) [32]byte {
	h := sha256.New()
	h.Write([]byte("llgo-go-toolchain-v1\x00"))
	writeHashField(h, "goroot", goroot)
	writeHashField(h, "version", version)
	writeHashField(h, "minor", strconv.Itoa(minor))
	writeHashField(h, "host_os", runtime.GOOS)
	writeHashField(h, "host_arch", runtime.GOARCH)
	writeHashField(h, "cgo_tool", cgoTool)
	h.Write([]byte("version_raw="))
	h.Write(versionRaw)
	var fp [32]byte
	h.Sum(fp[:0])
	return fp
}
