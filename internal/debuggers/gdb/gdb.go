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

// Package gdb launches GNU GDB with LLGo runtime presentation support.
package gdb

import (
	"bytes"
	_ "embed"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/debugabi"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

const (
	// MinimumVersion is the minimum supported GNU GDB major version.
	MinimumVersion = 12
	// PluginFilename is the filename used when extracting the embedded GDB plugin.
	PluginFilename = "llgo_plugin.py"
	// SchemaFilename is the companion debugger ABI schema filename loaded by the plugin.
	SchemaFilename = "llgo_debugger_schema_v1.json"
)

const pythonProbeSentinel = "LLGO_GDB_PY_OK"

var (
	//go:embed llgo_plugin.py
	pluginSource []byte

	gdbVersionPattern = regexp.MustCompile(`(?im)^GNU gdb[^\n]*?([0-9]+)(?:\.[0-9]+)`)
)

// PluginSource returns an independent copy of the embedded GDB Python plugin.
func PluginSource() []byte {
	return bytes.Clone(pluginSource)
}

// CandidatesForTarget returns preferred GDB executable names for spec and
// optional native toolchain in priority order.
func CandidatesForTarget(spec *target.Spec, tc *toolchain.NativeToolchain) []string {
	var out []string
	add := func(cand string) {
		cand = strings.TrimSpace(cand)
		if cand == "" {
			return
		}
		for _, existing := range out {
			if existing == cand {
				return
			}
		}
		out = append(out, cand)
	}
	if spec != nil {
		for _, cand := range spec.GDB {
			add(cand)
		}
	}
	if tc != nil && tc.EspClang != "" {
		dir := filepath.Dir(tc.EspClang)
		add(filepath.Join(dir, "xtensa-esp-elf-gdb"))
	}
	return out
}

// ExtractPlugin writes the embedded GDB plugin and canonical debug ABI schema
// into dir, returning their paths.
func ExtractPlugin(dir string) (pluginPath, schemaPath string, err error) {
	pluginPath = filepath.Join(dir, PluginFilename)
	if err = os.WriteFile(pluginPath, pluginSource, 0600); err != nil {
		return "", "", fmt.Errorf("llgo gdb: write GDB plugin: %w", err)
	}
	schemaPath = filepath.Join(dir, SchemaFilename)
	if err = os.WriteFile(schemaPath, debugabi.SchemaV1(), 0600); err != nil {
		return "", "", fmt.Errorf("llgo gdb: write debugger schema: %w", err)
	}
	return pluginPath, schemaPath, nil
}

// CommandArgs builds the GDB argument vector that sources pluginPath before
// forwarding user/session args.
func CommandArgs(pluginPath string, args []string) []string {
	gdbArgs := make([]string, 0, len(args)+2)
	gdbArgs = append(gdbArgs, "-ex", gdbSourceCommand(pluginPath))
	gdbArgs = append(gdbArgs, args...)
	return gdbArgs
}

// Find locates and validates a GNU GDB executable with Python support.
// configuredPath and $LLGO_GDB take precedence over target candidates and defaults.
func Find(configuredPath string, candidates []string) (string, error) {
	return findGDBFrom(configuredPath, os.Getenv("LLGO_GDB"), candidates, []string{
		"gdb-multiarch",
		"gdb",
	})
}

// FindForTarget locates a GDB executable suitable for spec and tc.
func FindForTarget(configuredPath string, spec *target.Spec, tc *toolchain.NativeToolchain) (string, error) {
	return Find(configuredPath, CandidatesForTarget(spec, tc))
}

// Run starts GDB with the embedded LLGo adapter. Candidates are target-specific
// GDB commands in preference order; configuredPath and $LLGO_GDB take precedence.
func Run(configuredPath string, candidates, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	path, err := Find(configuredPath, candidates)
	if err != nil {
		return err
	}

	pluginDir, err := os.MkdirTemp("", "llgo-gdb-")
	if err != nil {
		return fmt.Errorf("llgo gdb: create GDB plugin directory: %w", err)
	}
	defer os.RemoveAll(pluginDir)

	pluginPath, _, err := ExtractPlugin(pluginDir)
	if err != nil {
		return err
	}

	command := exec.Command(path, CommandArgs(pluginPath, args)...)
	command.Stdin = stdin
	command.Stdout = stdout
	command.Stderr = stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("llgo gdb: GDB: %w", err)
	}
	return nil
}

// RunForTarget starts GDB using target-derived candidates and optional toolchain hints.
func RunForTarget(configuredPath string, spec *target.Spec, tc *toolchain.NativeToolchain, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return Run(configuredPath, CandidatesForTarget(spec, tc), args, stdin, stdout, stderr)
}

func findGDBFrom(configuredPath, environmentPath string, candidates, fallbacks []string) (string, error) {
	if configuredPath != "" {
		return validateGDB(configuredPath)
	}
	if environmentPath != "" {
		return validateGDB(environmentPath)
	}

	seen := make(map[string]bool)
	for _, candidate := range append(append([]string(nil), candidates...), fallbacks...) {
		path, err := exec.LookPath(candidate)
		if err != nil || seen[path] {
			continue
		}
		seen[path] = true
		if path, err = validateResolvedGDB(path); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("llgo gdb: GNU GDB %d or newer with Python support not found; install GDB or set LLGO_GDB", MinimumVersion)
}

func validateGDB(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("llgo gdb: find GDB %q: %w", name, err)
	}
	return validateResolvedGDB(path)
}

func validateResolvedGDB(path string) (string, error) {
	output, err := exec.Command(path, "--version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("llgo gdb: query GDB %q version: %w", path, err)
	}
	match := gdbVersionPattern.FindStringSubmatch(string(output))
	if len(match) != 2 {
		return "", fmt.Errorf("llgo gdb: cannot parse GDB version from %q", strings.TrimSpace(string(output)))
	}
	major, err := strconv.Atoi(match[1])
	if err != nil || major < MinimumVersion {
		return "", fmt.Errorf("llgo gdb: %q is GNU GDB %s; version %d or newer is required", path, match[1], MinimumVersion)
	}
	probe := exec.Command(path, "-q", "-nx",
		"-ex", fmt.Sprintf("python import json, re; print(%q)", pythonProbeSentinel),
		"-ex", "quit")
	probe.Stdin = strings.NewReader("")
	output, err = probe.CombinedOutput()
	if err != nil || !strings.Contains(string(output), pythonProbeSentinel) {
		return "", fmt.Errorf("llgo gdb: GDB %q requires Python support: %s", path, strings.TrimSpace(string(output)))
	}
	return path, nil
}

func gdbSourceCommand(path string) string {
	path = filepath.ToSlash(path)
	path = strings.NewReplacer(`\`, `\\`, ` `, `\ `, `"`, `\"`).Replace(path)
	return `source ` + path
}
