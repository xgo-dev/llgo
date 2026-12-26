package toolchain

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// wellKnownPathMatchesMajor reports whether a well-known LLVM tool path either
// carries no explicit major suffix (e.g. /opt/homebrew/opt/llvm/bin/llvm-config)
// or matches wantMajor (e.g. llvm-23 / llvm@23).
func wellKnownPathMatchesMajor(cand, wantMajor string) bool {
	for _, prefix := range []string{"llvm-", "llvm@"} {
		if idx := strings.Index(cand, prefix); idx >= 0 {
			if m := versionMajor(cand[idx+len(prefix):]); m != "" {
				return m == wantMajor
			}
		}
	}
	return true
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

func findToolInDir(dir, name string) string {
	if dir == "" {
		return ""
	}
	if p, ok := checkExecutable(filepath.Join(dir, withExe(name))); ok {
		return p
	}
	return ""
}

func findLinkerInDir(dir string, spec *target.Spec) string {
	if dir == "" {
		return ""
	}
	if spec != nil && spec.Linker != "" {
		if p := findToolInDir(dir, spec.Linker); p != "" {
			return p
		}
	}
	if spec != nil && spec.IsWasm() {
		return findToolInDir(dir, "wasm-ld")
	}
	if (spec != nil && spec.IsWindows()) || (spec == nil && runtime.GOOS == "windows") {
		if p := findToolInDir(dir, "lld-link"); p != "" {
			return p
		}
		return findToolInDir(dir, "ld.lld")
	}
	if (spec != nil && spec.IsDarwin()) || (spec == nil && runtime.GOOS == "darwin") {
		if runtime.GOOS == "darwin" {
			return ""
		}
		if p := findToolInDir(dir, "ld64.lld"); p != "" {
			return p
		}
		return findToolInDir(dir, "ld.lld")
	}
	return findToolInDir(dir, "ld.lld")
}
