/*
 * Copyright (c) 2026 The XGo Authors (xgo.dev). All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Package lldb launches LLDB with LLGo runtime presentation support.
package lldb

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/debugabi"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const (
	// MinimumUpstreamVersion is the minimum supported upstream LLDB major version.
	MinimumUpstreamVersion = 18
	// PluginFilename is the filename used when extracting the embedded LLDB plugin.
	PluginFilename = "llgo_plugin.py"
	// SchemaFilename is the companion debugger ABI schema filename loaded by the plugin.
	SchemaFilename = "llgo_debugger_schema_v1.json"

	configureTargetCommand = `script llgo_plugin.configure_target(lldb.debugger)`
)

var (
	//go:embed llgo_plugin.py
	pluginSource []byte

	upstreamLLDBVersionPattern = regexp.MustCompile(`(?i)\blldb\s+version\s+([0-9]+)`)
	appleLLDBVersionPattern    = regexp.MustCompile(`(?i)\blldb-([0-9]+)`)
)

type lldbVersion struct {
	major int
	apple bool
}

// PluginSource returns an independent copy of the embedded LLDB Python plugin.
func PluginSource() []byte {
	return bytes.Clone(pluginSource)
}

// ExtractPlugin writes the embedded LLDB plugin and canonical debug ABI schema
// into dir, returning their paths.
func ExtractPlugin(dir string) (pluginPath, schemaPath string, err error) {
	pluginPath = filepath.Join(dir, PluginFilename)
	if err = os.WriteFile(pluginPath, pluginSource, 0600); err != nil {
		return "", "", fmt.Errorf("llgo lldb: write plugin: %w", err)
	}
	schemaPath = filepath.Join(dir, SchemaFilename)
	if err = os.WriteFile(schemaPath, debugabi.SchemaV1(), 0600); err != nil {
		return "", "", fmt.Errorf("llgo lldb: write debugger schema: %w", err)
	}
	return pluginPath, schemaPath, nil
}

// CommandArgs builds the LLDB argument vector that imports pluginPath and
// configures the selected target before forwarding user/session args.
func CommandArgs(pluginPath string, args []string) []string {
	lldbArgs := make([]string, 0, len(args)+4)
	lldbArgs = append(lldbArgs, "-O", lldbImportCommand(pluginPath))
	lldbArgs = append(lldbArgs, "-o", configureTargetCommand)
	lldbArgs = append(lldbArgs, args...)
	return lldbArgs
}

// Candidates returns ordered LLDB executable candidates informed by tc and host OS.
func Candidates(tc *toolchain.NativeToolchain) []string {
	var out []string
	add := func(cand string) {
		cand = strings.TrimSpace(cand)
		if cand == "" || slices.Contains(out, cand) {
			return
		}
		out = append(out, cand)
	}
	exe := "lldb"
	if runtime.GOOS == "windows" {
		exe = "lldb.exe"
	}
	if tc != nil {
		for _, anchor := range []string{tc.Clang, tc.LLVMConfig} {
			if anchor != "" {
				add(filepath.Join(filepath.Dir(anchor), exe))
			}
		}
	}
	if runtime.GOOS == "windows" {
		for _, cand := range toolchain.WellKnownWindowsLLVMPaths("lldb", os.Getenv) {
			add(cand)
		}
		add("lldb")
		return out
	}
	add("/opt/homebrew/bin/lldb")
	add("/usr/local/bin/lldb")
	add("/usr/bin/lldb")
	add("lldb")
	return out
}

// Find locates and validates a supported LLDB executable.
func Find(configuredPath string) (string, error) {
	return FindWithToolchain(configuredPath, nil)
}

// FindWithToolchain locates and validates LLDB, preferring siblings of tc.
func FindWithToolchain(configuredPath string, tc *toolchain.NativeToolchain) (string, error) {
	return findLLDBFrom(configuredPath, os.Getenv("LLGO_LLDB"), Candidates(tc))
}

// Run starts LLDB with the embedded LLGo adapter.
func Run(configuredPath string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return RunWithToolchain(configuredPath, nil, args, stdin, stdout, stderr)
}

// RunWithToolchain starts LLDB using optional native toolchain discovery hints.
func RunWithToolchain(configuredPath string, tc *toolchain.NativeToolchain, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return RunForTarget(configuredPath, nil, tc, args, stdin, stdout, stderr)
}

// RunForTarget starts LLDB with target-aware environment adjustments.
func RunForTarget(configuredPath string, spec *target.Spec, tc *toolchain.NativeToolchain, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("llgo lldb: no executable specified")
	}

	path, err := FindWithToolchain(configuredPath, tc)
	if err != nil {
		return err
	}

	pluginDir, err := os.MkdirTemp("", "llgo-lldb-")
	if err != nil {
		return fmt.Errorf("llgo lldb: create plugin directory: %w", err)
	}
	defer os.RemoveAll(pluginDir)

	pluginPath, _, err := ExtractPlugin(pluginDir)
	if err != nil {
		return err
	}

	goos, goarch := runtime.GOOS, runtime.GOARCH
	if spec != nil && runtime.GOOS == "windows" && spec.GOARCH != "" {
		goarch = spec.GOARCH
	}

	command := exec.Command(path, CommandArgs(pluginPath, args)...)
	command.Env = lldbEnvironment(os.Environ(), goos, goarch)
	command.Stdin = stdin
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("llgo lldb: %w", err)
	}
	return nil
}

func findLLDBFrom(configuredPath, environmentPath string, candidates []string) (string, error) {
	if configuredPath != "" {
		return validateLLDB(configuredPath)
	}
	if environmentPath != "" {
		return validateLLDB(environmentPath)
	}

	seen := make(map[string]bool)
	for _, candidate := range candidates {
		path, err := exec.LookPath(candidate)
		if err != nil || seen[path] {
			continue
		}
		seen[path] = true
		if path, err = validateLLDB(path); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("llgo lldb: upstream LLDB %d or newer, or Apple LLDB not found; install LLDB or set LLGO_LLDB", MinimumUpstreamVersion)
}

func validateLLDB(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("llgo lldb: find %q: %w", name, err)
	}
	command := exec.Command(path, "--version")
	command.Env = lldbEnvironment(os.Environ(), runtime.GOOS, runtime.GOARCH)
	output, err := command.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("llgo lldb: query %q version: %w", path, err)
	}
	version, ok := parseLLDBVersion(string(output))
	if !ok {
		return "", fmt.Errorf("llgo lldb: cannot parse LLDB version from %q", strings.TrimSpace(string(output)))
	}
	// Apple reports an independent vendor build number (for example lldb-1703),
	// not the upstream LLVM major.
	if !version.apple && version.major < MinimumUpstreamVersion {
		return "", fmt.Errorf("llgo lldb: %q is upstream LLDB %d; version %d or newer is required", path, version.major, MinimumUpstreamVersion)
	}
	return path, nil
}

func parseLLDBVersion(output string) (lldbVersion, bool) {
	pattern := upstreamLLDBVersionPattern
	apple := false
	match := pattern.FindStringSubmatch(output)
	if len(match) != 2 {
		pattern = appleLLDBVersionPattern
		apple = true
		match = pattern.FindStringSubmatch(output)
		if len(match) != 2 {
			return lldbVersion{}, false
		}
	}
	major, err := strconv.Atoi(match[1])
	return lldbVersion{major: major, apple: apple}, err == nil
}

func lldbImportCommand(path string) string {
	path = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(path)
	return `command script import "` + path + `"`
}

// lldbEnvironment isolates Windows LLDB's embedded Python runtime and keeps
// the native Windows process plugin active on ARM64 for PAC mask setup.
func lldbEnvironment(environ []string, goos, goarch string) []string {
	if goos != "windows" {
		return environ
	}
	value := func(name string) string {
		for i := len(environ) - 1; i >= 0; i-- {
			key, val, ok := strings.Cut(environ[i], "=")
			if ok && strings.EqualFold(key, name) {
				return val
			}
		}
		return ""
	}
	if goarch == "arm64" && value("LLDB_USE_LLDB_SERVER") == "" {
		environ = append(slices.Clone(environ), "LLDB_USE_LLDB_SERVER=0")
	}
	home := value("LLGO_WINDOWS_LLDB_PYTHON_HOME")
	if home == "" {
		return environ
	}
	result := make([]string, 0, len(environ)+5)
	for _, item := range environ {
		key, _, _ := strings.Cut(item, "=")
		switch strings.ToUpper(key) {
		case "PATH", "PYTHONHOME", "PYTHONPATH", "PYTHONUTF8", "PYTHONIOENCODING":
			continue
		}
		result = append(result, item)
	}
	result = append(result, "PYTHONHOME="+home, "PATH="+home+";"+value("PATH"),
		"PYTHONUTF8=1", "PYTHONIOENCODING=utf-8")
	if pythonPath := value("LLGO_WINDOWS_LLDB_PYTHONPATH"); pythonPath != "" {
		result = append(result, "PYTHONPATH="+pythonPath)
	}
	return result
}
