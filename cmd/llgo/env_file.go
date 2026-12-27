package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

func defaultLLGOEnvPath() string {
	cfgDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(cfgDir) == "" {
		return ""
	}
	return filepath.Join(cfgDir, "llgo", "env")
}

func resolveLLGOEnvPath() (path string, disabled bool) {
	if raw := strings.TrimSpace(os.Getenv("LLGOENV")); raw != "" {
		if strings.EqualFold(raw, "off") {
			return "off", true
		}
		return raw, false
	}
	return defaultLLGOEnvPath(), false
}

func readEnvFile(path string) (map[string]string, error) {
	out := make(map[string]string)
	if path == "" {
		return out, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, nil
		}
		return nil, err
	}
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) == "" || strings.ContainsAny(k, " \t") {
			return nil, fmt.Errorf("invalid line %d in %s", i+1, path)
		}
		out[k] = v
	}
	return out, nil
}

var envFileMu sync.Mutex

func acquireEnvFileLock(lockPath string) (func(), error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if info, serr := os.Stat(lockPath); serr == nil && time.Since(info.ModTime()) > 30*time.Second {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for lock %s", lockPath)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func updateEnvFile(path string, updates map[string]string, unset []string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("cannot determine LLGOENV file path")
	}
	envFileMu.Lock()
	defer envFileMu.Unlock()

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	unlock, err := acquireEnvFileLock(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()

	perm := os.FileMode(0o644)
	var existingLines []string
	existed := false
	if info, serr := os.Stat(path); serr == nil {
		perm = info.Mode().Perm()
		existed = true
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		content := strings.TrimSuffix(string(raw), "\n")
		content = strings.TrimSuffix(content, "\r")
		if content != "" {
			existingLines = strings.Split(content, "\n")
		}
	} else if !errors.Is(serr, os.ErrNotExist) {
		return serr
	}

	if !existed && len(updates) == 0 {
		return nil
	}

	unsetSet := make(map[string]bool, len(unset))
	for _, k := range unset {
		unsetSet[k] = true
	}
	emitted := make(map[string]bool, len(updates))
	outLines := make([]string, 0, len(existingLines)+len(updates))
	changed := false

	for i, rawLine := range existingLines {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			outLines = append(outLines, line)
			continue
		}
		k, _, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) == "" || strings.ContainsAny(k, " \t") {
			return fmt.Errorf("invalid line %d in %s", i+1, path)
		}
		if unsetSet[k] {
			changed = true
			continue
		}
		if newVal, hasUpd := updates[k]; hasUpd {
			if !emitted[k] {
				outLines = append(outLines, k+"="+newVal)
				emitted[k] = true
			}
			changed = true
			continue
		}
		outLines = append(outLines, line)
	}

	var addedKeys []string
	for k := range updates {
		if !emitted[k] {
			addedKeys = append(addedKeys, k)
		}
	}
	slices.Sort(addedKeys)
	for _, k := range addedKeys {
		outLines = append(outLines, k+"="+updates[k])
		changed = true
	}
	if !changed {
		return nil
	}

	var sb strings.Builder
	for _, line := range outLines {
		sb.WriteString(line)
		sb.WriteByte('\n')
	}

	tmp, err := os.CreateTemp(dir, ".llgo-env-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := io.WriteString(tmp, sb.String()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func loadCLIConfigEnv() (map[string]string, error) {
	envPath, disabled := resolveLLGOEnvPath()
	if disabled || envPath == "" {
		return nil, nil
	}
	return readEnvFile(envPath)
}

func effectiveConfigValue(key string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v, nil
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(fileEnv[key]), nil
}

func pickEnvValue(key string, fileEnv map[string]string, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	if v := strings.TrimSpace(fileEnv[key]); v != "" {
		return v
	}
	return fallback
}
