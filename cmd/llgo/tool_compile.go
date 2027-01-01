package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/internal/toolcompile"
)

const defaultToolCompileMaxErrors = 10

// countFlag implements Go cmd/compile counter/boolean flags such as -l, -l=1,
// -m, -m=2, -wb=0, -live, and -+.
type countFlag int

func (c *countFlag) String() string { return strconv.Itoa(int(*c)) }
func (c *countFlag) IsBoolFlag() bool {
	return true
}
func (c *countFlag) Set(s string) error {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true":
		*c++
		return nil
	case "false":
		*c = 0
		return nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return err
	}
	*c = countFlag(n)
	return nil
}

// versionFlag implements Go cmd/compile's -V flag (matching objabi.AddVersionFlag),
// accepting -V, -V=true, -V=false, -V=full, and -V=goexperiment.
type versionFlag string

func (v *versionFlag) String() string   { return string(*v) }
func (v *versionFlag) IsBoolFlag() bool { return true }
func (v *versionFlag) enabled() bool    { return *v != "" }
func (v *versionFlag) Set(s string) error {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "true":
		*v = "default"
		return nil
	case "false":
		*v = ""
		return nil
	case "full":
		*v = "full"
		return nil
	case "goexperiment":
		*v = "goexperiment"
		return nil
	default:
		return fmt.Errorf("invalid -V value %q (expected full, goexperiment, or boolean)", s)
	}
}

type toolCompileFlags struct {
	replay          string
	unlimitedErrs   bool
	noColumns       bool
	showRawFilename bool
	output          string
	emit            string
	compilerMode    compilerMode
	pkgPath         string
	includeDirs     multiStringFlag
	localImportDir  string
	importCfg       string
	lang            string
	std             bool
	compilingRT     countFlag
	complete        bool
	noLocalImports  bool
	trimpath        string
	version         versionFlag
	haltOnErr       bool
	envFlags        multiStringFlag
	cacheDir        string
	disableInline   countFlag

	// Accepted for Go cmd/compile CLI compatibility (gc/backend-specific options).
	debugFlags        multiStringFlag
	pctFlag           countFlag
	disableBounds     countFlag
	debugExport       countFlag
	debugMissingLines countFlag
	disableOpt        countFlag
	asmListing        countFlag
	debugParseTree    countFlag
	optDecisions      countFlag
	debugWrappers     countFlag
	traceDebug        countFlag
	unsortedErrs      countFlag
	verbose           countFlag
	debugTypecheck    countFlag
	debugInit         countFlag
	liveDebug         countFlag
	writeBarrier      countFlag
	dwarf             countFlag
	dwarfLocLists     countFlag
	dwarfBaseEntries  countFlag
	asan              bool
	clobberdead       bool
	clobberdeadreg    bool
	dynlink           bool
	errorURL          bool
	linkshared        bool
	msan              bool
	pack              bool
	race              bool
	shared            bool
	smallframes       bool
	concurrency       int
	genDwarfInl       int
	memProfileRate    int
	asmhdr            string
	bench             string
	blockprofile      string
	buildid           string
	coveragecfg       string
	cpuprofile        string
	embedcfg          string
	goversion         string
	installsuffix     string
	jsonOut           string
	linkobj           string
	memprofile        string
	mutexprofile      string
	pgoprofile        string
	spectre           string
	symabis           string
	traceprofile      string
}

func (f *toolCompileFlags) bind(fs *flag.FlagSet) {
	f.writeBarrier = 1
	f.dwarf = 1
	f.dwarfLocLists = 1

	fs.BoolVar(&f.unlimitedErrs, "e", false, "no limit on number of errors reported")
	fs.BoolVar(&f.noColumns, "C", false, "disable printing of columns in error messages")
	fs.BoolVar(&f.showRawFilename, "L", false, "also show actual file names for //line positions")
	fs.StringVar(&f.output, "o", "", "write L1 export data or the requested artifact to file")
	f.compilerMode.bind(fs)
	fs.StringVar(&f.emit, "emit", "", "export for L1 data or package for frozen GoIR. Use -p, -o and explicit -importcfg packagefiles for dependencies. No -I, -D, -complete, -L, -embedcfg, -symabis, -pack or importmap. Package output rejects //go:embed. With -replay use package, plan or llvm and -o only, without -p or -importcfg")
	fs.StringVar(&f.replay, "replay", "", "replay a trusted package, plan or llvm manifest from build -work")
	fs.StringVar(&f.pkgPath, "p", "", "set expected package import path")
	fs.Var(&f.includeDirs, "I", "add directory to import search path")
	fs.StringVar(&f.localImportDir, "D", "", "set relative path for local imports")
	fs.StringVar(&f.importCfg, "importcfg", "", "read import configuration from file")
	fs.StringVar(&f.lang, "lang", "", "Go language version source code expects")
	fs.BoolVar(&f.std, "std", false, "compiling standard library")
	fs.Var(&f.compilingRT, "+", "compiling runtime")
	fs.BoolVar(&f.complete, "complete", false, "compiling complete package")
	fs.BoolVar(&f.noLocalImports, "nolocalimports", false, "reject local (relative) imports")
	fs.StringVar(&f.trimpath, "trimpath", "", "remove prefix from recorded source file paths")
	fs.Var(&f.version, "V", "print version and exit (supports -V=full, -V=goexperiment)")
	fs.BoolVar(&f.haltOnErr, "h", false, "halt after the first error diagnostic")
	fs.Var(&f.envFlags, "env", "add key=value to environment")
	fs.StringVar(&f.cacheDir, "cache-dir", "", "on-disk artifact cache directory")
	fs.Var(&f.disableInline, "l", "disable inlining (only 0 and 1 are supported)")

	// Compatible gc/backend options accepted without failing flag parsing.
	fs.Var(&f.debugFlags, "d", "accepted for gc CLI compatibility (gc debug settings)")
	fs.Var(&f.pctFlag, "%", "debug non-static initializers")
	fs.Var(&f.disableBounds, "B", "disable bounds checking")
	fs.Var(&f.debugExport, "E", "debug symbol export")
	fs.Var(&f.debugMissingLines, "K", "debug missing line numbers")
	fs.Var(&f.disableOpt, "N", "disable optimizations")
	fs.Var(&f.asmListing, "S", "print assembly listing")
	fs.Var(&f.debugParseTree, "W", "debug parse tree after type checking")
	fs.Var(&f.optDecisions, "m", "print optimization decisions")
	fs.Var(&f.debugWrappers, "r", "debug generated wrappers")
	fs.Var(&f.traceDebug, "t", "enable tracing for debugging the compiler")
	fs.Var(&f.unsortedErrs, "u", "emit unsorted warnings/errors")
	fs.Var(&f.verbose, "v", "increase debug verbosity")
	fs.Var(&f.debugTypecheck, "w", "debug type checking")
	fs.Var(&f.debugInit, "j", "debug runtime-initialized variables")
	fs.Var(&f.liveDebug, "live", "debug liveness analysis")
	fs.Var(&f.writeBarrier, "wb", "enable write barrier")
	fs.Var(&f.dwarf, "dwarf", "generate DWARF symbols")
	fs.Var(&f.dwarfLocLists, "dwarflocationlists", "add location lists to DWARF")
	fs.Var(&f.dwarfBaseEntries, "dwarfbasentries", "use base address selection entries in DWARF")

	fs.BoolVar(&f.asan, "asan", false, "build code compatible with address sanitizer")
	fs.BoolVar(&f.clobberdead, "clobberdead", false, "clobber dead stack slots")
	fs.BoolVar(&f.clobberdeadreg, "clobberdeadreg", false, "clobber dead registers")
	fs.BoolVar(&f.dynlink, "dynlink", false, "support shared library references")
	fs.BoolVar(&f.errorURL, "errorurl", false, "print explanatory URL with error message")
	fs.BoolVar(&f.linkshared, "linkshared", false, "generate code for Go shared libraries")
	fs.BoolVar(&f.msan, "msan", false, "build code compatible with memory sanitizer")
	fs.BoolVar(&f.pack, "pack", false, "write to file.a instead of file.o")
	fs.BoolVar(&f.race, "race", false, "enable race detector")
	fs.BoolVar(&f.shared, "shared", false, "generate code for shared library")
	fs.BoolVar(&f.smallframes, "smallframes", false, "reduce size limit for stack allocated objects")

	fs.IntVar(&f.concurrency, "c", 1, "concurrency during compilation")
	fs.IntVar(&f.genDwarfInl, "gendwarfinl", 2, "generate DWARF inline info records")
	fs.IntVar(&f.memProfileRate, "memprofilerate", 0, "set runtime.MemProfileRate")

	fs.StringVar(&f.asmhdr, "asmhdr", "", "write assembly header to file")
	fs.StringVar(&f.bench, "bench", "", "append benchmark times to file")
	fs.StringVar(&f.blockprofile, "blockprofile", "", "write block profile to file")
	fs.StringVar(&f.buildid, "buildid", "", "record build id in export metadata")
	fs.StringVar(&f.coveragecfg, "coveragecfg", "", "read coverage configuration from file")
	fs.StringVar(&f.cpuprofile, "cpuprofile", "", "write cpu profile to file")
	fs.StringVar(&f.embedcfg, "embedcfg", "", "read go:embed configuration from file")
	fs.StringVar(&f.goversion, "goversion", "", "required version of the runtime")
	fs.StringVar(&f.installsuffix, "installsuffix", "", "set package directory suffix")
	fs.StringVar(&f.jsonOut, "json", "", "JSON compiler detail output")
	fs.StringVar(&f.linkobj, "linkobj", "", "write linker-specific object to file")
	fs.StringVar(&f.memprofile, "memprofile", "", "write memory profile to file")
	fs.StringVar(&f.mutexprofile, "mutexprofile", "", "write mutex profile to file")
	fs.StringVar(&f.pgoprofile, "pgoprofile", "", "read pprof profile from file")
	fs.StringVar(&f.spectre, "spectre", "", "enable spectre mitigations")
	fs.StringVar(&f.symabis, "symabis", "", "read symbol ABIs from file")
	fs.StringVar(&f.traceprofile, "traceprofile", "", "write execution trace to file")
}

func runTool(workDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: llgo tool <tool> [args...]")
		fmt.Fprintln(stderr, "available tools: compile, reduce, symbolize")
		return 2
	}
	switch args[0] {
	case "-h", "-help", "--help":
		fmt.Fprintln(stdout, "usage: llgo tool <tool> [args...]")
		fmt.Fprintln(stdout, "available tools:")
		fmt.Fprintln(stdout, "  compile    check source, emit LLGo exports or GoIR, or replay a compiler action")
		fmt.Fprintln(stdout, "  reduce     minimize a captured -work compiler action reproducer via delta debugging")
		fmt.Fprintln(stdout, "  symbolize  symbolize raw hex PCs or stack traces using .llgo_pcln or .pclntab")
		return 0
	case "compile":
		if len(args) == 2 && args[1] == "-action" {
			return serveCompilerAction(stdin, stdout, stderr)
		}
		return runToolCompile(workDir, args[1:], stdout, stderr)
	case "reduce":
		return runToolReduce(workDir, args[1:], stdout, stderr)
	case "symbolize":
		return runToolSymbolize(workDir, args[1:], stdin, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "llgo tool: unknown tool %q\n", args[0])
		return 2
	}
}

func runToolCompile(workDir string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("compile", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var fl toolCompileFlags
	fl.bind(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fl.replay != "" {
		fl.replay = resolvePathFromDir(workDir, fl.replay)
		fl.output = resolvePathFromDir(workDir, fl.output)
		return replayCompilerAction(fs, fl, stderr)
	}
	if fl.version.enabled() {
		printToolCompileVersion(stdout, string(fl.version))
		return 0
	}
	if fl.disableInline < 0 || fl.disableInline > 1 {
		fmt.Fprintf(stderr, "llgo tool compile: invalid -l value %d: only 0 and 1 are supported\n", fl.disableInline)
		return 2
	}

	if fl.emit != "" && fl.emit != "package" && fl.emit != "export" {
		fmt.Fprintf(stderr, "llgo tool compile: unsupported -emit=%s\n", fl.emit)
		return 2
	}
	if fl.compilerMode == modeExec && fl.emit == "" {
		fmt.Fprintln(stderr, "llgo tool compile: -compiler-mode=exec requires -emit=package or -emit=export")
		return 2
	}
	if fl.emit != "" && (fl.embedcfg != "" || fl.symabis != "" || fl.pack) {
		fmt.Fprintf(stderr, "llgo tool compile: -emit=%s does not support -embedcfg, -symabis or -pack\n", fl.emit)
		return 2
	}

	files := fs.Args()
	if len(files) == 0 {
		fmt.Fprintln(stderr, "usage: llgo tool compile [options] file.go...")
		return 2
	}

	envOverrides := make(map[string]string, len(fl.envFlags))
	for _, entry := range fl.envFlags {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(k) == "" {
			fmt.Fprintf(stderr, "llgo tool compile: invalid -env %q (expected key=value)\n", entry)
			return 2
		}
		envOverrides[strings.TrimSpace(k)] = v
	}

	wd := workDir
	if wd == "" {
		var err error
		wd, err = os.Getwd()
		if err != nil {
			fmt.Fprintf(stderr, "llgo tool compile: %v\n", err)
			return 2
		}
	}

	client, err := fl.compilerMode.client()
	if err != nil {
		fmt.Fprintf(stderr, "llgo tool compile: %v\n", err)
		return 1
	}
	if client != nil {
		defer client.Close()
	}
	res, err := toolcompile.Compile(context.Background(), toolcompile.Options{
		Emit:            fl.emit,
		Compiler:        client,
		Dir:             wd,
		TrimPath:        fl.trimpath,
		Files:           files,
		PkgPath:         fl.pkgPath,
		OutputPath:      fl.output,
		IncludeDirs:     []string(fl.includeDirs),
		LocalImportDir:  fl.localImportDir,
		ImportCfg:       fl.importCfg,
		Lang:            fl.lang,
		Std:             fl.std,
		CompilingRT:     fl.compilingRT > 0,
		Complete:        fl.complete,
		NoLocalImports:  fl.noLocalImports,
		UnlimitedErrs:   fl.unlimitedErrs,
		HaltOnErr:       fl.haltOnErr,
		ShowRawFilename: fl.showRawFilename,
		CacheDir:        fl.cacheDir,
		EnvOverrides:    envOverrides,
	})
	if err != nil {
		fmt.Fprintf(stderr, "llgo tool compile: %v\n", err)
		return 2
	}

	if res != nil && len(res.Diagnostics) > 0 {
		writeToolCompileDiagnostics(stderr, res.Diagnostics, fl.noColumns, fl.unlimitedErrs, fl.haltOnErr, fl.trimpath)
	}
	if res != nil && res.Failed {
		return 2
	}
	return 0
}

func printToolCompileVersion(w io.Writer, mode string) {
	goexp := strings.TrimSpace(os.Getenv("GOEXPERIMENT"))
	if mode == "goexperiment" {
		fmt.Fprintln(w, goexp)
		return
	}
	extra := ""
	if goexp != "" {
		extra += " X:" + goexp
	}
	ver := resolvedLLGoVersion()
	if mode == "full" {
		extra += " buildID=" + ver
	}
	fmt.Fprintf(w, "compile version %s (%s/%s)%s\n", ver, runtime.GOOS, runtime.GOARCH, extra)
}

func writeToolCompileDiagnostics(
	w io.Writer,
	diags []toolcompile.Diagnostic,
	noColumns bool,
	unlimited bool,
	haltOnErr bool,
	trimpath string,
) {
	emitted := 0
	lastLoc := ""
	for _, d := range diags {
		isContinuation := strings.HasPrefix(d.Message, "\t")
		if haltOnErr && !isContinuation && emitted >= 1 {
			return
		}
		if !unlimited && !isContinuation && emitted >= defaultToolCompileMaxErrors {
			loc := lastLoc
			if loc == "" {
				loc = formatCompileDiagLocation(d, noColumns, trimpath)
			}
			if loc != "" {
				fmt.Fprintf(w, "%s: too many errors\n", loc)
			} else {
				fmt.Fprintln(w, "too many errors")
			}
			return
		}
		loc := formatCompileDiagLocation(d, noColumns, trimpath)
		if isContinuation {
			msg := strings.TrimPrefix(d.Message, "\t")
			if strings.Contains(msg, " refers to ") {
				if loc != "" {
					fmt.Fprintf(w, "\t%s: %s\n", loc, msg)
				} else {
					fmt.Fprintf(w, "\t%s\n", msg)
				}
			} else if loc != "" {
				fmt.Fprintf(w, "%s: \t%s\n", loc, msg)
			} else {
				fmt.Fprintf(w, "\t%s\n", msg)
			}
			continue
		}
		if loc != "" {
			fmt.Fprintf(w, "%s: %s\n", loc, d.Message)
			lastLoc = loc
		} else {
			fmt.Fprintln(w, d.Message)
		}
		emitted++
	}
}

func formatCompileDiagLocation(d toolcompile.Diagnostic, noColumns bool, trimpath string) string {
	base := formatFileLineCol(applyTrimPath(d.File, trimpath), d.Line, d.Col, noColumns)
	if base == "" {
		return ""
	}
	if d.RawFile != "" && d.RawLine > 0 {
		raw := formatFileLineCol(applyTrimPath(d.RawFile, trimpath), d.RawLine, d.RawCol, noColumns)
		if raw != "" && raw != base {
			return base + "[" + raw + "]"
		}
	}
	return base
}

func formatFileLineCol(file string, line, col int, noColumns bool) string {
	if file == "" || line <= 0 {
		return ""
	}
	if !noColumns && col > 0 {
		return fmt.Sprintf("%s:%d:%d", file, line, col)
	}
	return fmt.Sprintf("%s:%d", file, line)
}

func applyTrimPath(file, trimpath string) string {
	if file == "" || trimpath == "" {
		return file
	}
	cleanFile := filepath.ToSlash(file)
	for _, rule := range strings.Split(trimpath, ";") {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			continue
		}
		prefix, repl, hasRepl := strings.Cut(rule, "=>")
		prefix = filepath.ToSlash(prefix)
		if prefix == "" {
			continue
		}
		if cleanFile == prefix {
			if hasRepl {
				return repl
			}
			return ""
		}
		trimmedPrefix := strings.TrimSuffix(prefix, "/") + "/"
		if strings.HasPrefix(cleanFile, trimmedPrefix) {
			rest := strings.TrimPrefix(cleanFile, trimmedPrefix)
			if hasRepl && repl != "" {
				return strings.TrimSuffix(repl, "/") + "/" + rest
			}
			return rest
		}
	}
	return file
}
