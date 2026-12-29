package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/toolcompile"
	"github.com/xgo-dev/llgo/target"
)

func TestGCFlagsParsingAndOptOverride(t *testing.T) {
	if !gcFlagsDisableOpt([]string{"all=-N -l"}) {
		t.Fatal("expected all=-N -l to disable opt")
	}
	if !gcFlagsDisableOpt([]string{"-l"}) {
		t.Fatal("expected -l (level 1) to disable opt")
	}
	if !gcFlagsDisableOpt([]string{"./...=-l=1"}) {
		t.Fatal("expected ./...=-l=1 to disable opt")
	}
	if !gcFlagsDisableOpt([]string{"-N=1"}) {
		t.Fatal("expected -N=1 to disable opt")
	}
	if gcFlagsDisableOpt([]string{"all=-l=0"}) {
		t.Fatal("expected all=-l=0 (gc default: inlining on) NOT to disable opt")
	}
	if gcFlagsDisableOpt([]string{"-l -l"}) {
		t.Fatal("expected -l -l (level 2: inlining on) NOT to disable opt")
	}
	if gcFlagsDisableOpt([]string{"-l -l=0"}) {
		t.Fatal("expected -l -l=0 override NOT to disable opt")
	}
	if gcFlagsDisableOpt([]string{"-N=0"}) {
		t.Fatal("expected -N=0 NOT to disable opt")
	}
	if gcFlagsDisableOpt([]string{"-d=converthash=qy", "-l=4", "", `invalid "quote`}) {
		t.Fatal("expected -d=converthash=qy and -l=4 not to disable opt")
	}

	var fl cliFlags
	fl.opt.set(build.OptO2, true)
	if got := fl.optLevel(); got != build.OptO2 {
		t.Fatalf("optLevel = %v, want OptO2", got)
	}
	// Package-scoped -gcflags (including -N/-l) are resolved per package in
	// internal/dag rather than downgrading global cliFlags.optLevel().
	fl.gcflags = multiStringFlag{"nosuchpkg=-N -l"}
	if got := fl.optLevel(); got != build.OptO2 {
		t.Fatalf("optLevel with scoped -gcflags='nosuchpkg=-N -l' = %v, want OptO2", got)
	}
	fl.gcflags = multiStringFlag{"all=-N -l"}
	if got := fl.optLevel(); got != build.OptO2 {
		t.Fatalf("optLevel with -gcflags='all=-N -l' = %v, want OptO2 (per-package -N applies in dag)", got)
	}
	if err := fl.validate(); err != nil {
		t.Fatalf("validate valid -gcflags failed: %v", err)
	}

	flBad := cliFlags{gcflags: multiStringFlag{`all="-N`}}
	if err := flBad.validate(); err == nil {
		t.Fatal("expected error for unterminated quote in -gcflags")
	}

	// `llgo test` accepts -gcflags without flag error.
	if _, _, _, err := parseTestCLIArgs([]string{"-gcflags=all=-N -l", "-c", "."}, t.TempDir(), ioDiscard{}); err != nil {
		t.Fatalf("parseTestCLIArgs with -gcflags failed: %v", err)
	}
}

func TestDefaultOptLevelPolicy(t *testing.T) {
	nativeSpec := &target.Spec{GOOS: "linux", GOARCH: "amd64"}
	wasmSpec := &target.Spec{GOOS: "wasip1", GOARCH: "wasm"}
	bareSpec := &target.Spec{GOOS: "none", GOARCH: "arm", BuildTags: []string{"baremetal"}}

	var def cliFlags
	if got := def.resolveOptLevel(nativeSpec, ""); got != build.OptOs {
		t.Fatalf("native default opt = %v, want OptOs", got)
	}
	if got := def.resolveOptLevel(wasmSpec, ""); got != build.OptOz {
		t.Fatalf("wasm default opt = %v, want OptOz", got)
	}
	if got := def.resolveOptLevel(bareSpec, ""); got != build.OptOz {
		t.Fatalf("baremetal default opt = %v, want OptOz", got)
	}

	ltoFlags := cliFlags{lto: "full"}
	if got := ltoFlags.resolveOptLevel(nativeSpec, ""); got != build.OptO2 {
		t.Fatalf("native -lto=full default opt = %v, want OptO2", got)
	}
	if got := ltoFlags.resolveOptLevel(wasmSpec, ""); got != build.OptOz {
		t.Fatalf("wasm -lto=full default opt = %v, want OptOz", got)
	}

	// -pgo=auto defers the OptOs -> OptO2 upgrade to internal/dag after entry package load.
	if got := def.resolveOptLevel(nativeSpec, "auto"); got != build.OptOs {
		t.Fatalf("native -pgo=auto initial CLI opt = %v, want OptOs (upgraded in dag when profile exists)", got)
	}
	if got := def.resolveOptLevel(nativeSpec, "explicit.pgo"); got != build.OptO2 {
		t.Fatalf("native explicit -pgo = %v, want OptO2", got)
	}
	if got := def.resolveOptLevel(nativeSpec, "off"); got != build.OptOs {
		t.Fatalf("native -pgo=off default opt = %v, want OptOs", got)
	}

	cfgAuto, err := (&cliFlags{pgo: "auto"}).toBuildConfig(t.TempDir())
	if err != nil {
		t.Fatalf("toBuildConfig(-pgo=auto): %v", err)
	}
	if !cfgAuto.OptLevelAutoPGO {
		t.Fatal("expected OptLevelAutoPGO=true when no explicit -O* flag is set")
	}

	var explicitO0 cliFlags
	explicitO0.opt.set(build.OptO0, true)
	explicitO0.lto = "full"
	if got := explicitO0.resolveOptLevel(nativeSpec, "explicit.pgo"); got != build.OptO0 {
		t.Fatalf("explicit -O0 opt = %v, want OptO0", got)
	}
	cfgExplicit, err := explicitO0.toBuildConfig(t.TempDir())
	if err != nil {
		t.Fatalf("toBuildConfig(-O0): %v", err)
	}
	if cfgExplicit.OptLevelAutoPGO || cfgExplicit.OptLevel != build.OptO0 {
		t.Fatalf("explicit -O0 config = (opt=%v, autoPGO=%v), want (OptO0, false)", cfgExplicit.OptLevel, cfgExplicit.OptLevelAutoPGO)
	}

	// Disabling the active -O* flag clears explicit selection and restores target default.
	var fl cliFlags
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fl.bind(fs)
	if err := fs.Parse([]string{"-O2", "-O2=false"}); err != nil {
		t.Fatalf("Parse(-O2 -O2=false): %v", err)
	}
	if fl.hasExplicitOpt() {
		t.Fatal("expected -O2=false to clear explicit opt selection")
	}
	if got := fl.resolveOptLevel(nativeSpec, ""); got != build.OptOs {
		t.Fatalf("-O2 -O2=false native opt = %v, want OptOs", got)
	}
	if got := fl.resolveOptLevel(wasmSpec, ""); got != build.OptOz {
		t.Fatalf("-O2 -O2=false wasm opt = %v, want OptOz", got)
	}

	// Disabling the latest flag restores the most recently enabled prior flag (-O1, not -O3).
	var fl2 cliFlags
	fs2 := flag.NewFlagSet("test2", flag.ContinueOnError)
	fl2.bind(fs2)
	if err := fs2.Parse([]string{"-O3", "-O1", "-O2", "-O2=false"}); err != nil {
		t.Fatalf("Parse(-O3 -O1 -O2 -O2=false): %v", err)
	}
	if got := fl2.resolveOptLevel(nativeSpec, ""); got != build.OptO1 {
		t.Fatalf("-O3 -O1 -O2 -O2=false opt = %v, want OptO1", got)
	}

	// Shared optFlagState in wasmpackCLIFlags restores Wasm default (-Oz) on -O2 -O2=false
	// and preserves selection order on -O3 -O1 -O2 -O2=false.
	var wfl wasmpackCLIFlags
	wfs := flag.NewFlagSet("wasmpack", flag.ContinueOnError)
	wfl.bind(wfs)
	if err := wfs.Parse([]string{"-O2", "-O2=false"}); err != nil {
		t.Fatalf("wasmpack Parse(-O2 -O2=false): %v", err)
	}
	bfl := cliFlags{opt: wfl.opt}
	if got := bfl.resolveOptLevel(wasmSpec, ""); got != build.OptOz {
		t.Fatalf("wasmpack -O2 -O2=false opt = %v, want OptOz", got)
	}

	var wfl2 wasmpackCLIFlags
	wfs2 := flag.NewFlagSet("wasmpack2", flag.ContinueOnError)
	wfl2.bind(wfs2)
	if err := wfs2.Parse([]string{"-O3", "-O1", "-O2", "-O2=false"}); err != nil {
		t.Fatalf("wasmpack Parse(-O3 -O1 -O2 -O2=false): %v", err)
	}
	bfl2 := cliFlags{opt: wfl2.opt}
	if got := bfl2.resolveOptLevel(wasmSpec, ""); got != build.OptO1 {
		t.Fatalf("wasmpack -O3 -O1 -O2 -O2=false opt = %v, want OptO1", got)
	}
}

type ioDiscard struct{}

func (ioDiscard) Write(p []byte) (int, error) { return len(p), nil }

func TestToolSubcommandDispatchAndFlags(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"help", "tool"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "llgo tool") {
		t.Fatalf("help tool = (%d, %q, %q)", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("tool with no args = %d, want 2", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "-help"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "compile") {
		t.Fatalf("tool -help = (%d, %q, %q)", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "bogus"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("tool bogus = %d, want 2", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "compile", "-V"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), resolvedLLGoVersion()) {
		t.Fatalf("tool compile -V = (%d, %q, %q)", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "compile", "-V=full"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), resolvedLLGoVersion()) {
		t.Fatalf("tool compile -V=full = (%d, %q, %q)", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "compile", "-V=goexperiment"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("tool compile -V=goexperiment = (%d, %q, %q)", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "compile", "-V=bogus"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("tool compile -V=bogus = %d, want 2", code)
	}
	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "compile", "-l=4", "a.go"}, nil, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "only 0 and 1 are supported") {
		t.Fatalf("tool compile -l=4 = (%d, %q), want code 2 and 'only 0 and 1 are supported'", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "compile", "-help"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("tool compile -help = %d, want 0", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "compile"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("tool compile with no files = %d, want 2", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "compile", "-unknown-flag", "a.go"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("tool compile unknown flag = %d, want 2", code)
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"tool", "compile", "-env", "BADENV", "a.go"}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("tool compile invalid -env = %d, want 2", code)
	}
}

func TestCountFlagAndTrimPathHelpers(t *testing.T) {
	var c countFlag
	if !c.IsBoolFlag() {
		t.Fatal("countFlag must be a bool flag")
	}
	if err := c.Set("true"); err != nil || c != 1 || c.String() != "1" {
		t.Fatalf("Set(true) => %v, %d", err, c)
	}
	if err := c.Set("4"); err != nil || c != 4 {
		t.Fatalf("Set(4) => %v, %d", err, c)
	}
	if err := c.Set("false"); err != nil || c != 0 {
		t.Fatalf("Set(false) => %v, %d", err, c)
	}
	if err := c.Set("notanint"); err == nil {
		t.Fatal("expected error for non-integer countFlag")
	}

	if got := applyTrimPath("/work/src/a.go", "/work/src=>pkg"); got != "pkg/a.go" {
		t.Fatalf("applyTrimPath repl = %q, want pkg/a.go", got)
	}
	if got := applyTrimPath("/work/src/a.go", "/work/src"); got != "a.go" {
		t.Fatalf("applyTrimPath strip = %q, want a.go", got)
	}
	if got := applyTrimPath("/work/src", "/work/src=>pkg"); got != "pkg" {
		t.Fatalf("applyTrimPath exact repl = %q, want pkg", got)
	}
	if got := applyTrimPath("/work/src", "/work/src"); got != "" {
		t.Fatalf("applyTrimPath exact strip = %q, want empty", got)
	}
	if got := applyTrimPath("/other/a.go", ";/work/src=>pkg"); got != "/other/a.go" {
		t.Fatalf("applyTrimPath no match = %q", got)
	}
}

func TestToolCompileCLIEndToEndAndDiagnostics(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	// 1. Multi-package compilation: compile dep -> dep.o, then compile main with -I.
	depSrc := filepath.Join(dir, "dep.go")
	if err := os.WriteFile(depSrc, []byte("package dep\n\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	depObj := filepath.Join(dir, "dep.o")
	var out, errBuf bytes.Buffer
	code := runCLI([]string{
		"tool", "compile", "-e", "-N", "-l", "-m=2", "-wb=0", "-B", "-S", "-d=panic",
		"-p=dep", "-cache-dir=" + cacheDir, "-o", depObj, depSrc,
	}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("compile dep failed (code=%d): %s", code, errBuf.String())
	}

	mainSrc := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainSrc, []byte("package main\n\nimport \"dep\"\n\nfunc main() { _ = dep.Add(1, 2) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = runCLI([]string{
		"tool", "compile", "-e", "-I", dir, "-cache-dir=" + cacheDir, mainSrc,
	}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("compile main with -I failed (code=%d): %s", code, errBuf.String())
	}

	// 2. Error formatting with -C and -trimpath, plus -e=0 too many errors cap.
	var badSrc strings.Builder
	badSrc.WriteString("package p\n\nfunc f() {\n")
	for range 12 {
		badSrc.WriteString("\t_ = undefVar\n")
	}
	badSrc.WriteString("}\n")
	badPath := filepath.Join(dir, "bad.go")
	if err := os.WriteFile(badPath, []byte(badSrc.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	code = runCLI([]string{
		"tool", "compile", "-e=0", "-C", "-trimpath=" + dir, "-cache-dir=" + cacheDir, badPath,
	}, nil, &out, &errBuf)
	if code != 2 {
		t.Fatalf("compile bad.go exited %d, want 2", code)
	}
	gotErr := errBuf.String()
	if !strings.Contains(gotErr, "bad.go:4: undefined: undefVar") {
		t.Fatalf("expected trimmed -C diagnostic, got:\n%s", gotErr)
	}
	if !strings.Contains(gotErr, "bad.go:13: too many errors") {
		t.Fatalf("expected too many errors at 10th error line 13, got:\n%s", gotErr)
	}

	// 2b. -h halts after first error, and -L shows raw filename for //line directives.
	out.Reset()
	errBuf.Reset()
	code = runCLI([]string{
		"tool", "compile", "-e", "-h", "-C", "-trimpath=" + dir, "-cache-dir=" + cacheDir, badPath,
	}, nil, &out, &errBuf)
	if code != 2 {
		t.Fatalf("compile -h bad.go exited %d, want 2", code)
	}
	if lines := strings.Split(strings.TrimSpace(errBuf.String()), "\n"); len(lines) != 1 {
		t.Fatalf("expected -h to halt after 1 diagnostic, got %d:\n%s", len(lines), errBuf.String())
	}

	lineDirPath := filepath.Join(dir, "linedir.go")
	if err := os.WriteFile(lineDirPath, []byte("package p\n//line virtual.go:100\nvar _ = missingIdent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = runCLI([]string{
		"tool", "compile", "-e", "-C", "-L", "-trimpath=" + dir, "-cache-dir=" + cacheDir, lineDirPath,
	}, nil, &out, &errBuf)
	if code != 2 || !strings.Contains(errBuf.String(), "virtual.go:100[linedir.go:3]:") {
		t.Fatalf("expected -L to include [rawFile:rawLine], code=%d stderr=%q", code, errBuf.String())
	}

	// 3. Direct formatting of continuation lines and unlocated diagnostics.
	var diagBuf bytes.Buffer
	writeToolCompileDiagnostics(&diagBuf, []toolcompile.Diagnostic{
		{File: "/a/x.go", Line: 5, Col: 2, Message: "invalid recursive type A"},
		{File: "/a/x.go", Line: 6, Col: 3, Message: "\tA refers to A"},
		{File: "/a/x.go", Line: 7, Col: 2, Message: "label L already declared"},
		{File: "/a/x.go", Line: 4, Col: 2, Message: "\tother declaration of L"},
		{Message: "general error"},
		{Message: "\tcontinuation without pos"},
	}, false, true, false, "/a")
	formatted := diagBuf.String()
	if !strings.Contains(formatted, "x.go:5:2: invalid recursive type A\n\tx.go:6:3: A refers to A\n") {
		t.Fatalf("unexpected cycle continuation formatting:\n%s", formatted)
	}
	if !strings.Contains(formatted, "x.go:7:2: label L already declared\nx.go:4:2: \tother declaration of L\n") {
		t.Fatalf("unexpected secondary continuation formatting:\n%s", formatted)
	}
	if !strings.Contains(formatted, "general error\n\tcontinuation without pos\n") {
		t.Fatalf("unexpected unlocated formatting:\n%s", formatted)
	}
}
