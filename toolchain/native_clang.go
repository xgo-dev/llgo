package toolchain

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

func anchorDirForClang(clangPath string) string {
	dir := filepath.Dir(clangPath)
	info, err := os.Lstat(clangPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return dir
	}
	if realPath, err := filepath.EvalSymlinks(clangPath); err == nil && realPath != "" {
		return filepath.Dir(realPath)
	}
	return dir
}

func probeClangLLVMVersion(clangPath string) (version, major string) {
	if out, err := runTrimmed(clangPath, "--version"); err == nil && out != "" {
		firstLine := out
		if i := strings.IndexByte(firstLine, '\n'); i >= 0 {
			firstLine = firstLine[:i]
		}
		if strings.Contains(firstLine, "Apple ") {
			return "", ""
		}
		if v := parseClangVersionToken(firstLine); v != "" {
			return v, versionMajor(v)
		}
	}
	if out, err := runTrimmed(clangPath, "-dumpversion"); err == nil && out != "" {
		if m := versionMajor(out); m != "" {
			return out, m
		}
	}
	return "", ""
}

func parseClangVersionToken(line string) string {
	const marker = "clang version "
	idx := strings.Index(line, marker)
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(line[idx+len(marker):])
	if rest == "" {
		return ""
	}
	if sp := strings.IndexAny(rest, " \t("); sp >= 0 {
		rest = rest[:sp]
	}
	if versionMajor(rest) == "" {
		return ""
	}
	return rest
}

func versionMajor(ver string) string {
	ver = strings.TrimSpace(ver)
	i := 0
	for i < len(ver) && ver[i] >= '0' && ver[i] <= '9' {
		i++
	}
	if i == 0 {
		return ""
	}
	return ver[:i]
}

// wellKnownPathMatchesMajor reports whether a well-known LLVM/LLD tool path
// either carries no explicit major suffix (e.g. /opt/homebrew/opt/llvm/bin/llvm-config)
// or matches wantMajor (e.g. llvm-23 / llvm@23 / lld@23).
func wellKnownPathMatchesMajor(cand, wantMajor string) bool {
	for _, prefix := range []string{"llvm-", "llvm@", "lld-", "lld@"} {
		if idx := strings.Index(cand, prefix); idx >= 0 {
			if m := versionMajor(cand[idx+len(prefix):]); m != "" {
				return m == wantMajor
			}
		}
	}
	return true
}

func probeLLDMajorVersion(linkerPath string) string {
	out, err := runTrimmed(linkerPath, "--version")
	if err != nil || out == "" {
		return ""
	}
	firstLine := out
	if i := strings.IndexByte(firstLine, '\n'); i >= 0 {
		firstLine = firstLine[:i]
	}
	const marker = "LLD "
	idx := strings.Index(firstLine, marker)
	if idx < 0 {
		return ""
	}
	return versionMajor(strings.TrimSpace(firstLine[idx+len(marker):]))
}

// anchoredLLVMConfigCandidates returns the exact ordered, deduplicated list of
// existing llvm-config executables considered by clang-anchored discovery for
// anchorDir and clangMajor. Both cold discovery and warm-cache revalidation
// derive from this single candidate list.
func anchoredLLVMConfigCandidates(anchorDir, clangMajor string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(cand string) {
		p, ok := checkExecutable(cand)
		if !ok || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	if anchorDir != "" {
		add(filepath.Join(anchorDir, withExe("llvm-config")))
	}
	if clangMajor == "" {
		return out
	}
	for _, cand := range wellKnownLLVMToolPaths("llvm-config") {
		if !wellKnownPathMatchesMajor(cand, clangMajor) {
			continue
		}
		add(cand)
	}
	for _, name := range []string{"llvm-config-" + clangMajor, "llvm-config"} {
		if p, err := exec.LookPath(name); err == nil {
			add(p)
		}
	}
	return out
}

// anchoredClangXXCandidates returns the exact ordered, deduplicated list of
// existing clang++ executables considered by clang-anchored discovery:
// anchorDir sibling first, then binDir sibling (from a matched llvm-config),
// then major-compatible well-known prefixes and PATH entries (or all
// well-known/PATH fallbacks when clangMajor is unknown, such as Apple clang).
func anchoredClangXXCandidates(anchorDir, binDir, clangMajor string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(cand string) {
		p, ok := checkExecutable(cand)
		if !ok || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	if anchorDir != "" {
		add(filepath.Join(anchorDir, withExe("clang++")))
	}
	if binDir != "" && binDir != anchorDir {
		add(filepath.Join(binDir, withExe("clang++")))
	}
	for _, cand := range wellKnownLLVMToolPaths("clang++") {
		if clangMajor != "" && !wellKnownPathMatchesMajor(cand, clangMajor) {
			continue
		}
		add(cand)
	}
	var pathNames []string
	if clangMajor != "" {
		pathNames = []string{"clang++-" + clangMajor, "clang++"}
	} else {
		pathNames = []string{"clang++-23", "clang++-22", "clang++-21", "clang++-20", "clang++-19", "clang++"}
	}
	for _, name := range pathNames {
		if p, err := exec.LookPath(name); err == nil {
			add(p)
		}
	}
	return out
}

// resolveAnchoredClangXX selects the highest-priority clang++ matching the
// anchored clang toolchain (accepting anchorDir and matched-llvm-config binDir
// siblings directly, requiring a major match on broader fallbacks when
// clangMajor is known, and falling back unfiltered when clangMajor is unknown)
// and returns the prefix of rejected higher-priority candidates.
func resolveAnchoredClangXX(anchorDir, binDir, clangMajor string) (selected string, rejected []string) {
	cands := anchoredClangXXCandidates(anchorDir, binDir, clangMajor)
	anchorSibling := findToolInDir(anchorDir, "clang++")
	binSibling := ""
	if binDir != "" && binDir != anchorDir {
		binSibling = findToolInDir(binDir, "clang++")
	}
	for i, cand := range cands {
		if (anchorSibling != "" && cand == anchorSibling) || (binSibling != "" && cand == binSibling) {
			return cand, cands[:i]
		}
		if clangMajor == "" {
			return cand, cands[:i]
		}
		if _, m := probeClangLLVMVersion(cand); m == clangMajor {
			return cand, cands[:i]
		}
	}
	return "", cands
}

func statToolPath(p string) (cachedToolStat, bool) {
	info, err := os.Stat(p)
	if err != nil {
		return cachedToolStat{}, false
	}
	return cachedToolStat{
		Path:      p,
		Size:      info.Size(),
		ModTimeNS: info.ModTime().UnixNano(),
		IsDir:     info.IsDir(),
	}, true
}

func statToolPaths(paths []string) ([]cachedToolStat, bool) {
	if len(paths) == 0 {
		return nil, true
	}
	stats := make([]cachedToolStat, 0, len(paths))
	for _, p := range paths {
		st, ok := statToolPath(p)
		if !ok {
			return nil, false
		}
		stats = append(stats, st)
	}
	return stats, true
}

func cachedToolStatMatches(st cachedToolStat) bool {
	info, err := os.Stat(st.Path)
	if err != nil {
		return false
	}
	return info.IsDir() == st.IsDir && info.Size() == st.Size && info.ModTime().UnixNano() == st.ModTimeNS
}

func cachedToolStatsMatchPaths(recorded []cachedToolStat, currentPaths []string) bool {
	if len(recorded) != len(currentPaths) {
		return false
	}
	for i, st := range recorded {
		if st.Path != currentPaths[i] || !cachedToolStatMatches(st) {
			return false
		}
	}
	return true
}

func cachedPrefixMatches(recorded []cachedToolStat, currentCands []string, selected string) bool {
	if selected == "" {
		return cachedToolStatsMatchPaths(recorded, currentCands)
	}
	idx := slices.Index(currentCands, selected)
	if idx < 0 {
		return false
	}
	return cachedToolStatsMatchPaths(recorded, currentCands[:idx])
}

func findToolInDir(dir, name string) string {
	if dir == "" {
		return ""
	}
	if p, ok := checkExecutable(filepath.Join(dir, withExe(name))); ok {
		return p
	}
	return ""
}

func usesNativeDarwinLD64(spec *target.Spec) bool {
	if spec != nil && spec.Linker != "" {
		return false
	}
	return runtime.GOOS == "darwin" && (spec == nil || spec.IsDarwin())
}

func isLLDToolName(name string) bool {
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(name), ".exe"))
	return base == "wasm-ld" || base == "ld.lld" || base == "lld-link" || base == "ld64.lld"
}

func hostSupportsSystemELFLD(hostOS string) bool {
	return hostOS != "darwin" && hostOS != "windows"
}

func anchoredLinkerToolNames(spec *target.Spec) (lldNames []string, customName string, allowSystemLD bool) {
	return anchoredLinkerToolNamesForHost(runtime.GOOS, spec)
}

func anchoredLinkerToolNamesForHost(hostOS string, spec *target.Spec) (lldNames []string, customName string, allowSystemLD bool) {
	if spec != nil && spec.Linker != "" {
		if isLLDToolName(spec.Linker) {
			return []string{spec.Linker}, "", false
		}
		return nil, spec.Linker, false
	}
	if spec != nil && spec.IsWasm() {
		return []string{"wasm-ld"}, "", false
	}
	if (spec != nil && spec.IsWindows()) || (spec == nil && hostOS == "windows") {
		return []string{"lld-link", "ld.lld"}, "", false
	}
	if (spec != nil && spec.IsDarwin()) || (spec == nil && hostOS == "darwin") {
		return []string{"ld64.lld", "ld.lld"}, "", false
	}
	return []string{"ld.lld"}, "", hostSupportsSystemELFLD(hostOS)
}

// anchoredLinkerCandidates returns the exact ordered, deduplicated list of
// existing linker executables considered by clang-anchored discovery:
// anchorDir siblings first, then matched-llvm-config binDir siblings, then
// major-compatible well-known prefixes and PATH entries (or unfiltered
// well-known/PATH fallbacks when clangMajor is unknown, such as Apple clang),
// plus system ld on ELF hosts. Both cold discovery and warm-cache revalidation
// share this list.
func anchoredLinkerCandidates(anchorDir, binDir, clangMajor string, spec *target.Spec) []string {
	return anchoredLinkerCandidatesForHost(runtime.GOOS, anchorDir, binDir, clangMajor, spec)
}

func anchoredLinkerCandidatesForHost(hostOS, anchorDir, binDir, clangMajor string, spec *target.Spec) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(cand string) {
		p, ok := checkExecutable(cand)
		if !ok || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	lldNames, customName, allowSystemLD := anchoredLinkerToolNamesForHost(hostOS, spec)
	if customName != "" {
		if anchorDir != "" {
			add(filepath.Join(anchorDir, withExe(customName)))
		}
		if binDir != "" && binDir != anchorDir {
			add(filepath.Join(binDir, withExe(customName)))
		}
		for _, cand := range wellKnownLLVMToolPaths(customName) {
			add(cand)
		}
		if p, err := exec.LookPath(customName); err == nil {
			add(p)
		}
		return out
	}
	for _, name := range lldNames {
		if anchorDir != "" {
			add(filepath.Join(anchorDir, withExe(name)))
		}
	}
	if binDir != "" && binDir != anchorDir {
		for _, name := range lldNames {
			add(filepath.Join(binDir, withExe(name)))
		}
	}
	for _, name := range lldNames {
		for _, cand := range wellKnownLLVMToolPaths(name) {
			if clangMajor != "" && !wellKnownPathMatchesMajor(cand, clangMajor) {
				continue
			}
			add(cand)
		}
		var pathNames []string
		if clangMajor != "" {
			pathNames = []string{name + "-" + clangMajor, name}
		} else {
			pathNames = []string{name + "-23", name + "-22", name + "-21", name + "-20", name + "-19", name}
		}
		for _, pn := range pathNames {
			if p, err := exec.LookPath(pn); err == nil {
				add(p)
			}
		}
	}
	if allowSystemLD {
		if p, err := exec.LookPath("ld"); err == nil {
			add(p)
		}
	}
	return out
}

// resolveAnchoredLinker resolves the highest-priority linker matching the
// anchored clang toolchain (native ld64 on macOS host for Darwin targets;
// otherwise anchorDir and matched-llvm-config binDir siblings directly,
// major-verified LLD fallbacks when clangMajor is known or unfiltered LLD
// fallbacks when unknown, and system ld on ELF hosts) and returns the prefix
// of rejected higher-priority candidates.
func resolveAnchoredLinker(anchorDir, binDir, clangMajor string, spec *target.Spec) (selected string, rejected []string) {
	return resolveAnchoredLinkerForHost(runtime.GOOS, anchorDir, binDir, clangMajor, spec)
}

func resolveAnchoredLinkerForHost(hostOS, anchorDir, binDir, clangMajor string, spec *target.Spec) (selected string, rejected []string) {
	if hostOS == "darwin" && (spec == nil || (spec.Linker == "" && spec.IsDarwin())) {
		if out, err := runTrimmed("xcrun", "-find", "ld"); err == nil && out != "" {
			return out, nil
		}
		if p, ok := checkExecutable("/usr/bin/ld"); ok {
			return p, nil
		}
		return "", nil
	}
	lldNames, customName, allowSystemLD := anchoredLinkerToolNamesForHost(hostOS, spec)
	cands := anchoredLinkerCandidatesForHost(hostOS, anchorDir, binDir, clangMajor, spec)
	if customName != "" {
		if len(cands) > 0 {
			return cands[0], nil
		}
		return "", nil
	}
	trusted := make(map[string]bool)
	for _, name := range lldNames {
		if p := findToolInDir(anchorDir, name); p != "" {
			trusted[p] = true
		}
		if binDir != "" && binDir != anchorDir {
			if p := findToolInDir(binDir, name); p != "" {
				trusted[p] = true
			}
		}
	}
	var sysLD string
	if allowSystemLD {
		if p, err := exec.LookPath("ld"); err == nil {
			if resolved, ok := checkExecutable(p); ok {
				sysLD = resolved
			}
		}
	}
	for i, cand := range cands {
		if trusted[cand] {
			return cand, cands[:i]
		}
		if sysLD != "" && cand == sysLD {
			return cand, cands[:i]
		}
		if clangMajor == "" {
			return cand, cands[:i]
		}
		if probeLLDMajorVersion(cand) == clangMajor {
			return cand, cands[:i]
		}
	}
	return "", cands
}
