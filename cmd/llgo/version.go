package main

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/xgo-dev/llgo/target"
)

var (
	llgoVersion   = ""
	llgoCommit    = ""
	llgoBuildTime = ""
)

var (
	executablePath = os.Executable
	readBuildInfo  = debug.ReadBuildInfo
)

func resolveVersionInfo() (ver, commit, built string) {
	ver = strings.TrimSpace(llgoVersion)
	commit = strings.TrimSpace(llgoCommit)
	built = strings.TrimSpace(llgoBuildTime)

	if ver == "" || commit == "" || built == "" {
		if info, ok := readBuildInfo(); ok && info != nil {
			if ver == "" {
				mv := strings.TrimSpace(info.Main.Version)
				if mv != "" && mv != "(devel)" && !strings.HasSuffix(mv, "+dirty") {
					ver = mv
				}
			}
			var vcsRev, vcsTime string
			vcsModified := false
			for _, s := range info.Settings {
				switch s.Key {
				case "vcs.revision":
					vcsRev = strings.TrimSpace(s.Value)
				case "vcs.time":
					vcsTime = strings.TrimSpace(s.Value)
				case "vcs.modified":
					vcsModified = strings.TrimSpace(s.Value) == "true"
				}
			}
			if commit == "" && vcsRev != "" {
				if len(vcsRev) > 12 {
					vcsRev = vcsRev[:12]
				}
				if vcsModified {
					vcsRev += "-dirty"
				}
				commit = vcsRev
			}
			if built == "" && vcsTime != "" {
				built = vcsTime
			}
		}
	}
	if ver == "" {
		ver = "dev"
	}
	return ver, commit, built
}

func resolvedLLGoVersion() string {
	ver, _, _ := resolveVersionInfo()
	return ver
}

func formatVersion(clangVer string) string {
	ver, commit, built := resolveVersionInfo()
	parts := make([]string, 0, 4)
	parts = append(parts, runtime.GOOS+"/"+runtime.GOARCH)
	if commit != "" {
		parts = append(parts, "commit="+commit)
	}
	if built != "" {
		parts = append(parts, "built="+built)
	}
	parts = append(parts, "clang="+clangVer)
	return fmt.Sprintf("llgo version %s (%s)", ver, strings.Join(parts, ", "))
}

func resolveLLGORoot() string {
	return target.ResolveLLGORootWith(executablePath)
}
