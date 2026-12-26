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

func findLLVMConfigForMajor(wantMajor string) (string, string) {
	if wantMajor == "" {
		return "", ""
	}
	seen := make(map[string]bool)
	checkCand := func(cand string) (string, string, bool) {
		p, ok := checkExecutable(cand)
		if !ok || seen[p] {
			return "", "", false
		}
		seen[p] = true
		ver, err := runTrimmed(p, "--version")
		if err != nil || versionMajor(ver) != wantMajor {
			return "", "", false
		}
		return p, ver, true
	}
	for _, cand := range wellKnownLLVMToolPaths("llvm-config") {
		if !wellKnownPathMatchesMajor(cand, wantMajor) {
			continue
		}
		if p, ver, ok := checkCand(cand); ok {
			return p, ver
		}
	}
	for _, name := range []string{"llvm-config-" + wantMajor, "llvm-config"} {
		if p, err := exec.LookPath(name); err == nil {
			if cfg, ver, ok := checkCand(p); ok {
				return cfg, ver
			}
		}
	}
	return "", ""
}

func hasMajorMatchedLLVMConfigCandidate(major string) bool {
	if major == "" {
		return false
	}
	for _, cand := range wellKnownLLVMToolPaths("llvm-config") {
		if strings.Contains(cand, "llvm-"+major) || strings.Contains(cand, "llvm@"+major) {
			if _, ok := checkExecutable(cand); ok {
				return true
			}
		}
	}
	if _, err := exec.LookPath("llvm-config-" + major); err == nil {
		return true
	}
	return false
}

func findLinkerInDir(dir string, spec *target.Spec) string {
	if dir == "" {
		return ""
	}
	check := func(name string) string {
		if p, ok := checkExecutable(filepath.Join(dir, withExe(name))); ok {
			return p
		}
		return ""
	}
	if spec != nil && spec.Linker != "" {
		if p := check(spec.Linker); p != "" {
			return p
		}
	}
	if spec != nil && spec.IsWasm() {
		return check("wasm-ld")
	}
	if (spec != nil && spec.IsWindows()) || (spec == nil && runtime.GOOS == "windows") {
		if p := check("lld-link"); p != "" {
			return p
		}
		return check("ld.lld")
	}
	if (spec != nil && spec.IsDarwin()) || (spec == nil && runtime.GOOS == "darwin") {
		if runtime.GOOS == "darwin" {
			return ""
		}
		if p := check("ld64.lld"); p != "" {
			return p
		}
		return check("ld.lld")
	}
	return check("ld.lld")
}
