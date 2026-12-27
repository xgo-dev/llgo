package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"runtime"
	"strings"

	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/toolchain"
)

type bugFlags struct {
	printOnly bool
	dir       string
}

func bindBugFlags(fs *flag.FlagSet, f *bugFlags) {
	fs.StringVar(&f.dir, "C", "", "change to dir before running the command (must be first flag)")
	fs.BoolVar(&f.printOnly, "n", false, "print the bug report without opening a browser")
}

var openBrowserFunc = openSystemBrowser

func openSystemBrowser(link string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", link)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", link)
	default:
		cmd = exec.Command("xdg-open", link)
	}
	return cmd.Run()
}

func buildBugReport(workDir string) string {
	fileEnv, _ := loadCLIConfigEnv()
	clangPath := pickEnvValue("LLGO_CLANG", fileEnv, "")
	clangVer := "none"
	if be, err := llvm.New(llvm.Config{ClangPath: clangPath}); err == nil {
		clangVer = be.ClangVersion()
		_ = be.Close()
	}

	goVer := runtime.Version()
	if gr := pickEnvValue("GOROOT", fileEnv, ""); gr != "" {
		if tc, err := toolchain.ResolveGo(toolchain.GoOptions{GOROOT: gr}); err == nil && tc.Version != "" {
			goVer = tc.Version
		}
	} else if tc, err := toolchain.ResolveGo(toolchain.GoOptions{}); err == nil && tc.Version != "" {
		goVer = tc.Version
	}

	envPath, _ := resolveLLGOEnvPath()
	entries, _ := collectEnvEntriesInDir("", fileEnv, envPath, workDir)
	envByName := make(map[string]string, len(entries))
	for _, e := range entries {
		envByName[e.name] = e.value
	}

	var envLines strings.Builder
	for _, key := range []string{
		"GOOS", "GOARCH", "LLGO_TARGET", "LLGO_TRIPLE",
		"LLGO_GC", "LLGO_SCHEDULER", "LLGO_CRT", "GOFLAGS",
	} {
		if val, ok := envByName[key]; ok {
			fmt.Fprintf(&envLines, "%s=%q\n", key, val)
		}
	}

	return fmt.Sprintf(
		"### What did you do?\n\n\n### What did you expect to see?\n\n\n### What did you see instead?\n\n\n### Toolchain\n\n```text\n%s\nclang %s\ngo %s\nbuilt with %s\n%s/%s\n```\n\n### Environment\n\n```text\n%s```\n",
		formatVersion(clangVer),
		clangVer,
		goVer,
		runtime.Version(),
		runtime.GOOS,
		runtime.GOARCH,
		envLines.String(),
	)
}

func runBug(preWorkDir string, args []string, stdout, stderr io.Writer) int {
	wd, rest, code, err := resolveSubcommandWorkDir(preWorkDir, args)
	if err != nil {
		fmt.Fprintf(stderr, "llgo bug: %v\n", err)
		return code
	}

	fs := flag.NewFlagSet("bug", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl bugFlags
	bindBugFlags(fs, &fl)
	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(fl.dir) != "" {
		fmt.Fprintln(stderr, "llgo bug: -C flag must be first")
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "llgo bug: unexpected arguments: %v\n", fs.Args())
		return 2
	}

	body := buildBugReport(wd)
	if fl.printOnly {
		_, _ = io.WriteString(stdout, body)
		return 0
	}
	link := "https://github.com/xgo-dev/llgo/issues/new?" + url.Values{"body": {body}}.Encode()
	if err := openBrowserFunc(link); err != nil {
		_, _ = io.WriteString(stdout, body)
		fmt.Fprintf(stderr, "llgo bug: open browser: %v (report printed above)\n", err)
		return 1
	}
	return 0
}
