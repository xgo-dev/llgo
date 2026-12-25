package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	llgoVersion   = "newgen-dev"
	llgoCommit    = ""
	llgoBuildTime = ""
)

var executablePath = os.Executable

func formatVersion(clangVer string) string {
	ver := strings.TrimSpace(llgoVersion)
	if ver == "" {
		ver = "newgen-dev"
	}
	parts := make([]string, 0, 4)
	parts = append(parts, runtime.GOOS+"/"+runtime.GOARCH)
	if commit := strings.TrimSpace(llgoCommit); commit != "" {
		parts = append(parts, "commit="+commit)
	}
	if built := strings.TrimSpace(llgoBuildTime); built != "" {
		parts = append(parts, "built="+built)
	}
	parts = append(parts, "clang="+clangVer)
	return fmt.Sprintf("llgo version %s (%s)", ver, strings.Join(parts, ", "))
}

func isLLGORoot(dir string) bool {
	if dir == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, "targets", "wasi.json"))
	return err == nil && !st.IsDir()
}

func resolveLLGORoot() string {
	if root := strings.TrimSpace(os.Getenv("LLGO_ROOT")); root != "" {
		return root
	}
	if exe, err := executablePath(); err == nil && strings.TrimSpace(exe) != "" {
		candidates := []string{exe}
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil && resolved != "" && resolved != exe {
			candidates = append(candidates, resolved)
		}
		for _, path := range candidates {
			exeDir := filepath.Dir(path)
			for _, root := range []string{filepath.Dir(exeDir), exeDir} {
				if isLLGORoot(root) {
					return root
				}
			}
		}
	}
	if wd, err := os.Getwd(); err == nil {
		cur := wd
		for {
			if isLLGORoot(cur) {
				return cur
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	return ""
}
