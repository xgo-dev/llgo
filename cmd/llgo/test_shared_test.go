package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

var (
	cmdSharedCacheDir string
	cmdSharedBinOnce  sync.Once
	cmdSharedBinPath  string
	cmdSharedBinDir   string
	cmdSharedBinErr   error
)

func TestMain(m *testing.M) {
	var tempCacheDir string
	if envCache := strings.TrimSpace(os.Getenv("LLGO_CACHE")); envCache != "" {
		if absCache, err := filepath.Abs(envCache); err == nil {
			cmdSharedCacheDir = filepath.Clean(absCache)
		} else {
			cmdSharedCacheDir = filepath.Clean(envCache)
		}
		_ = os.MkdirAll(cmdSharedCacheDir, 0o700)
	} else if dir, err := os.MkdirTemp("", "llgo-cmd-cache-*"); err == nil {
		tempCacheDir = dir
		cmdSharedCacheDir = filepath.Clean(dir)
	}
	code := m.Run()
	if cmdSharedBinDir != "" {
		_ = os.RemoveAll(cmdSharedBinDir)
	}
	if tempCacheDir != "" {
		_ = os.RemoveAll(tempCacheDir)
	}
	os.Exit(code)
}

func sharedCmdCache(t *testing.T) string {
	t.Helper()
	if cmdSharedCacheDir != "" {
		return cmdSharedCacheDir
	}
	return filepath.Join(t.TempDir(), "cache")
}

func hostExecutableName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

func sharedLLGOBinary(t *testing.T) string {
	t.Helper()
	cmdSharedBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "llgo-cmd-bin-*")
		if err != nil {
			cmdSharedBinErr = fmt.Errorf("create temp bin dir: %w", err)
			return
		}
		cmdSharedBinDir = dir
		bin := filepath.Join(dir, hostExecutableName("llgo"))
		cmd := exec.Command("go", "build", "-o", bin, ".")
		if out, err := cmd.CombinedOutput(); err != nil {
			cmdSharedBinErr = fmt.Errorf("go build cmd/llgo failed: %w\n%s", err, out)
			return
		}
		cmdSharedBinPath = bin
	})
	if cmdSharedBinErr != nil {
		t.Fatalf("%v", cmdSharedBinErr)
	}
	return cmdSharedBinPath
}
