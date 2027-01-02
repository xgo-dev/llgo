package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/xgo-dev/llgo/build"
)

type runCLIFlags struct {
	cliFlags
	execProg string
	browser  bool
}

func (f *runCLIFlags) bind(fs *flag.FlagSet) {
	f.cliFlags.bindWithOutput(fs, false)
	fs.StringVar(&f.execProg, "exec", "", "invoke the compiled binary using xprog")
	fs.BoolVar(&f.browser, "browser", false, "serve js/wasm output over a local loopback HTTP server with COOP/COEP headers")
}

func buildRunExecCommand(execProg, binPath string, progArgs []string) (*exec.Cmd, error) {
	if strings.TrimSpace(execProg) == "" {
		return exec.Command(binPath, progArgs...), nil
	}
	parts, err := build.SplitFlagString(execProg)
	if err != nil {
		return nil, fmt.Errorf("invalid -exec %q: %w", execProg, err)
	}
	if len(parts) == 0 {
		return exec.Command(binPath, progArgs...), nil
	}
	argv := make([]string, 0, len(parts)-1+1+len(progArgs))
	argv = append(argv, parts[1:]...)
	argv = append(argv, binPath)
	argv = append(argv, progArgs...)
	return exec.Command(parts[0], argv...), nil
}

func runExec(preWorkDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return code
	}
	fileEnv, err := loadCLIConfigEnv()
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: read LLGOENV: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl runCLIFlags
	fl.bind(fs)
	if err := applyGOFLAGS(fs, fileEnv); err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 2
	}
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(fl.execProg) != "" {
		if _, err := build.SplitFlagString(fl.execProg); err != nil {
			fmt.Fprintf(stderr, "llgo run: invalid -exec %q: %v\n", fl.execProg, err)
			return 2
		}
	}
	pos := fs.Args()
	var patterns []string
	var progArgs []string
	if sep := slices.Index(pos, "--"); sep >= 0 {
		patterns = pos[:sep]
		progArgs = pos[sep+1:]
	} else if len(pos) > 0 && strings.HasSuffix(pos[0], ".go") {
		i := 0
		for i < len(pos) && strings.HasSuffix(pos[i], ".go") {
			i++
		}
		patterns = pos[:i]
		progArgs = pos[i:]
	} else if len(pos) > 0 {
		patterns = pos[:1]
		progArgs = pos[1:]
	}
	if len(patterns) == 0 {
		patterns = []string{"."}
	}

	cfg, err := fl.toBuildConfigWithEnv(wd, false, fileEnv)
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	if fl.browser && (cfg.Target == nil || !cfg.Target.IsWasm() || cfg.Target.GOOS != "js") {
		fmt.Fprintln(stderr, "llgo run: -browser requires a js/wasm target")
		return 2
	}
	if fl.emulator && (cfg.Target == nil || strings.TrimSpace(cfg.Target.Emulator) == "") {
		name := ""
		if cfg.Target != nil {
			name = cfg.Target.Name
		}
		fmt.Fprintf(stderr, "llgo run: target %q does not define an emulator\n", name)
		return 1
	}
	if err := validateHostRunTarget(cfg.Target, &fl); err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	tmpDir, err := os.MkdirTemp("", "llgo-run-*")
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	defer os.RemoveAll(tmpDir)

	binPath := filepath.Join(tmpDir, runBinaryFileName(cfg.Target))
	cfg.OutputPath = binPath

	drv, err := newDriverForCompilerMode(&cfg, fileEnv, wd, fl.compilerMode, nil)
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	cfg.Driver = drv
	sess, err := build.NewSession(cfg)
	if err != nil {
		_ = drv.Close()
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	defer sess.Close()

	ctx, stop := fl.compilerMode.buildContext()
	res, err := sess.Build(ctx, patterns...)
	stop() // Restore normal terminal signal handling before running the program.
	if err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	if fl.verbose {
		printMetrics(stderr, drv.LastMetrics())
	}
	if _, err := finalizePostLinkArtifacts(res.OutputPath, cfg.Target, cfg, &fl.cliFlags, stderr, stderr, false); err != nil {
		fmt.Fprintf(stderr, "llgo run: %v\n", err)
		return 1
	}
	return executeRunTarget(wd, res.OutputPath, cfg, &fl, progArgs, fileEnv, stdin, stdout, stderr)
}
