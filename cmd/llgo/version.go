package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/target"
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

func resolveLLGORoot() string {
	return target.ResolveLLGORootWith(executablePath)
}
