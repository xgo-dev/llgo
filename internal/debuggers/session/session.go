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

// Package session orchestrates native and GDB Remote Serial Protocol (RSP)
// debugger sessions across LLDB, GDB, QEMU, OpenOCD, and Darwin LTO symbols.
package session

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/debugabi"
	"github.com/xgo-dev/llgo/internal/debuggers/gdb"
	"github.com/xgo-dev/llgo/internal/debuggers/lldb"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

// Backend selects which native debugger frontend runs a session.
type Backend string

const (
	BackendAuto Backend = "auto"
	BackendLLDB Backend = "lldb"
	BackendGDB  Backend = "gdb"
)

// TargetKind classifies a resolved target.Spec for debugger backend routing.
type TargetKind uint8

const (
	TargetNative TargetKind = iota
	TargetEmbedded
	TargetWasm
)

// Options configures debugger selection, remote RSP endpoints, and session hooks.
type Options struct {
	Backend   Backend
	LLDBPath  string
	GDBPath   string
	Remote    string
	Server    string
	Load      bool
	LTO       bool
	Toolchain *toolchain.NativeToolchain
}

// Config describes a complete native or remote RSP debug session.
type Config struct {
	Artifact     string
	Target       *target.Spec
	DebuggerArgs []string
	Options      Options
}

// ServerPlan describes a local RSP debug server subprocess or existing remote endpoint.
type ServerPlan struct {
	Command []string
	Address string
	Load    bool
	Stdio   bool
	OpenOCD bool
}

// SchemaInfo returns the active LLGo debugger ABI schema metadata.
func SchemaInfo() (debugabi.Schema, error) {
	return debugabi.ParseSchemaV1()
}

// Validate checks that o specifies a supported native debugger backend.
func (o Options) Validate() error {
	switch o.Backend {
	case "", BackendAuto, BackendLLDB, BackendGDB:
		return nil
	default:
		return fmt.Errorf("llgo debug: unknown backend %q; use auto, lldb, or gdb", o.Backend)
	}
}

// ClassifyTarget categorizes spec as native, embedded, or Wasm.
func ClassifyTarget(spec *target.Spec) TargetKind {
	if spec == nil {
		return TargetNative
	}
	if spec.IsWasm() {
		return TargetWasm
	}
	if spec.IsEmbedded() || spec.IsBareMetal() ||
		spec.DebugServer != "" || spec.OpenOCDInterface != "" || spec.OpenOCDTarget != "" {
		return TargetEmbedded
	}
	return TargetNative
}

// SelectBackend chooses LLDB or GDB for the given target classification.
func SelectBackend(requested Backend, kind TargetKind) (Backend, error) {
	if requested == "" {
		requested = BackendAuto
	}
	if kind == TargetWasm {
		return "", errors.New("llgo debug: native/RSP session does not support WebAssembly targets")
	}
	if requested != BackendAuto {
		switch requested {
		case BackendLLDB, BackendGDB:
			return requested, nil
		default:
			return "", fmt.Errorf("llgo debug: backend %s cannot debug this target", requested)
		}
	}
	if kind == TargetEmbedded {
		return BackendGDB, nil
	}
	return BackendLLDB, nil
}

// ValidateTarget verifies that spec can be debugged on the current host with opts.
func ValidateTarget(spec *target.Spec, selected Backend, opts Options) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	if spec == nil {
		return nil
	}
	kind := ClassifyTarget(spec)
	if kind == TargetWasm {
		return errors.New("llgo debug: native/RSP session does not support WebAssembly targets")
	}
	if kind == TargetNative && opts.Remote == "" {
		goos := spec.GOOS
		if goos == "" {
			goos = runtime.GOOS
		}
		goarch := spec.GOARCH
		if goarch == "" {
			goarch = runtime.GOARCH
		}
		if goos != runtime.GOOS || goarch != runtime.GOARCH {
			return fmt.Errorf("llgo debug: cannot launch a %s/%s program on %s/%s without -remote", goos, goarch, runtime.GOOS, runtime.GOARCH)
		}
	}
	if selected != BackendLLDB && selected != BackendGDB {
		return fmt.Errorf("llgo debug: unsupported backend %q", selected)
	}
	return nil
}

// SplitDebuggerArgs splits CLI arguments on the first "--" separator into
// command arguments and passthrough debugger arguments.
func SplitDebuggerArgs(args []string) (command, debugger []string) {
	for i, arg := range args {
		if arg == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

// ArtifactExtension returns the conventional output filename extension for spec.
func ArtifactExtension(spec *target.Spec) string {
	if spec == nil {
		if runtime.GOOS == "windows" {
			return ".exe"
		}
		return ""
	}
	if spec.IsWasm() {
		return ".wasm"
	}
	if ClassifyTarget(spec) == TargetEmbedded {
		return ".elf"
	}
	if spec.IsWindows() || strings.EqualFold(spec.GOOS, "windows") {
		return ".exe"
	}
	return ""
}

// Run executes a native or remote RSP debug session from start to finish.
func Run(cfg Config, stdin io.Reader, stdout, stderr io.Writer) error {
	if cfg.Artifact == "" {
		return errors.New("llgo debug: artifact path is empty")
	}
	if err := cfg.Options.Validate(); err != nil {
		return err
	}
	kind := ClassifyTarget(cfg.Target)
	selected, err := SelectBackend(cfg.Options.Backend, kind)
	if err != nil {
		return err
	}
	if err := ValidateTarget(cfg.Target, selected, cfg.Options); err != nil {
		return err
	}

	plan, err := MakeServerPlan(cfg.Target, cfg.Artifact, cfg.Options)
	if err != nil {
		return err
	}
	var server *Server
	if plan != nil && len(plan.Command) > 0 {
		server, err = StartServer(*plan)
		if err != nil {
			return err
		}
		defer server.Stop()
		plan.Address = server.Address()
	}

	extra := append([]string(nil), cfg.DebuggerArgs...)
	if selected == BackendLLDB && plan == nil {
		ltoArgs, cleanup, err := PrepareDarwinLTOSymbols(cfg.Artifact, cfg.Options.LTO)
		if err != nil {
			return err
		}
		defer cleanup()
		extra = append(ltoArgs, extra...)
	}

	args, err := DebuggerArguments(selected, cfg.Artifact, extra, plan)
	if err != nil {
		return err
	}

	var debugErr error
	switch selected {
	case BackendLLDB:
		if err := lldb.RunForTarget(cfg.Options.LLDBPath, cfg.Target, cfg.Options.Toolchain, args, stdin, stdout, stderr); err != nil {
			debugErr = fmt.Errorf("llgo debug: %w", err)
		}
	case BackendGDB:
		if err := gdb.RunForTarget(cfg.Options.GDBPath, cfg.Target, cfg.Options.Toolchain, args, stdin, stdout, stderr); err != nil {
			debugErr = err
		}
	default:
		debugErr = fmt.Errorf("llgo debug: backend %s is not implemented", selected)
	}

	if server != nil {
		select {
		case err := <-server.WaitCh():
			server.markFinished()
			if err != nil && debugErr == nil {
				debugErr = fmt.Errorf("llgo debug: debug server exited: %w", err)
			}
		default:
		}
	}
	if debugErr != nil && server != nil {
		if output := server.LogOutput(); output != "" {
			return fmt.Errorf("%w\ndebug server output:\n%s", debugErr, output)
		}
	}
	return debugErr
}

// MakeServerPlan computes the RSP server or remote connection plan for spec.
func MakeServerPlan(spec *target.Spec, artifact string, opts Options) (*ServerPlan, error) {
	isEmbedded := spec != nil && ClassifyTarget(spec) == TargetEmbedded
	if !isEmbedded {
		if opts.Server != "" {
			return nil, errors.New("llgo debug: -server requires an embedded target")
		}
		if opts.Remote == "" {
			if opts.Load {
				return nil, errors.New("llgo debug: -load requires a remote debug server")
			}
			return nil, nil
		}
		return &ServerPlan{Address: normalizeRemoteAddress(opts.Remote), Load: opts.Load}, nil
	}

	if opts.Remote != "" {
		if opts.Server != "" {
			return nil, errors.New("llgo debug: -remote and -server are mutually exclusive")
		}
		return &ServerPlan{Address: normalizeRemoteAddress(opts.Remote), Load: opts.Load}, nil
	}

	serverTemplate := opts.Server
	if serverTemplate == "" {
		serverTemplate = spec.DebugServer
	}
	if serverTemplate != "" {
		stdio := strings.Contains(serverTemplate, "{debug-stdio}")
		port := 0
		if !stdio {
			var err error
			port, err = FreeTCPPort()
			if err != nil {
				return nil, fmt.Errorf("llgo debug: allocate debug-server port: %w", err)
			}
		}
		command, err := ParseServerCommand(serverTemplate, artifact, port)
		if err != nil {
			return nil, err
		}
		address := ""
		if !stdio {
			address = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		}
		return &ServerPlan{
			Command: command,
			Address: address,
			Load:    opts.Load,
			Stdio:   stdio,
		}, nil
	}

	if spec.OpenOCDInterface == "" && spec.OpenOCDTarget == "" {
		return nil, fmt.Errorf("llgo debug: target %s has no debug server; use -remote or -server", spec.Name)
	}
	command := []string{"openocd", "-c", "gdb_port pipe", "-c", "tcl_port disabled", "-c", "telnet_port disabled"}
	if spec.OpenOCDInterface != "" {
		command = append(command, "-f", "interface/"+spec.OpenOCDInterface+".cfg")
	}
	if spec.OpenOCDTransport != "" {
		command = append(command, "-c", "transport select "+spec.OpenOCDTransport)
	}
	for _, cmd := range spec.OpenOCDCommands {
		if strings.TrimSpace(cmd) != "" {
			command = append(command, "-c", cmd)
		}
	}
	if spec.OpenOCDTarget != "" {
		command = append(command, "-f", "target/"+spec.OpenOCDTarget+".cfg")
	}
	return &ServerPlan{
		Command: command,
		Load:    true,
		Stdio:   true,
		OpenOCD: true,
	}, nil
}

// ParseServerCommand expands a debug-server template into an argv slice.
func ParseServerCommand(template, artifact string, port int) ([]string, error) {
	replacer := strings.NewReplacer(
		"{debug-stdio}", "stdio",
		"{debug-port}", strconv.Itoa(port),
		"{root}", quoteServerArgument(target.ResolveLLGORoot()),
		"{tmpDir}", quoteServerArgument(os.TempDir()),
		"{elf}", quoteServerArgument(artifact),
		"{}", quoteServerArgument(artifact),
	)
	command, err := parseShellCommand(replacer.Replace(template))
	if err != nil {
		return nil, fmt.Errorf("llgo debug: parse debug-server command: %w", err)
	}
	if len(command) == 0 {
		return nil, errors.New("llgo debug: debug-server command is empty")
	}
	return command, nil
}

// DebuggerArguments builds the debugger argument vector for local or RSP sessions.
func DebuggerArguments(selected Backend, artifact string, extra []string, plan *ServerPlan) ([]string, error) {
	if plan == nil {
		return append([]string{artifact}, extra...), nil
	}
	if plan.Address == "" {
		return nil, errors.New("llgo debug: remote debug-server address is empty")
	}
	switch selected {
	case BackendGDB:
		args := []string{"--quiet", artifact}
		remoteCommand := "target remote " + plan.Address
		if plan.Load {
			remoteCommand = "target extended-remote " + plan.Address
		}
		args = append(args, "-ex", remoteCommand)
		if plan.Load {
			args = append(args, "-ex", "monitor reset halt", "-ex", "load", "-ex", "monitor reset halt")
		}
		return append(args, extra...), nil
	case BackendLLDB:
		args := []string{
			artifact,
			"-o", "gdb-remote " + plan.Address,
		}
		load := "target modules load --file " + quoteLLDBArgument(artifact) + " --slide 0"
		if plan.Load {
			args = append(args, "-o", "process plugin packet monitor reset halt")
			load += " --load"
		}
		args = append(args, "-o", load)
		if plan.Load {
			args = append(args, "-o", "process plugin packet monitor reset halt")
		}
		return append(args, extra...), nil
	default:
		return nil, fmt.Errorf("llgo debug: backend %s does not use GDB Remote", selected)
	}
}

func normalizeRemoteAddress(address string) string {
	address = strings.TrimPrefix(address, "tcp://")
	if strings.HasPrefix(address, ":") {
		return "127.0.0.1" + address
	}
	return address
}

func quoteServerArgument(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

func quoteLLDBArgument(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(filepath.ToSlash(value)) + `"`
}
