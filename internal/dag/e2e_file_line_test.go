package dag_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/dag"
	"github.com/xgo-dev/llgo/target"
)

const fileLineCPkgSrc = `package c

type Char int8
type Int int32

//go:linkname SRC_FILE llgo.file
var SRC_FILE *Char

//go:linkname SRC_LINE llgo.line
var SRC_LINE Int

//go:linkname Strlen C.strlen
func Strlen(s *Char) uintptr

//go:linkname Strcmp C.strcmp
func Strcmp(a, b *Char) Int
`

// TestE2E_FileLine_IRPipelineAndDiagnostics verifies full frontend-to-LLVM-IR
// lowering for llgo.file and llgo.line without requiring clang on PATH:
//   - Cross-package c.SRC_FILE and c.SRC_LINE declarations emit zero globals in pkg c
//   - Private unnamed_addr NUL-terminated string constants are deduplicated
//   - //line directives override both file and line
//   - TrimPath: true rewrites paths to module-relative without leaking temp dir
//   - Toggling TrimPath on a warm shared cache produces exact untrimmed vs trimmed IR
//   - Negative compile-time diagnostics reject invalid declarations and uses
func TestE2E_FileLine_IRPipelineAndDiagnostics(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })

	cacheDir := filepath.Join(t.TempDir(), "cache")
	drv, err := dag.NewDriver(dag.DriverConfig{
		Backend:  be,
		CacheDir: cacheDir,
	})
	if err != nil {
		t.Fatalf("dag.NewDriver: %v", err)
	}

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/flir\n\ngo 1.24\n")
	writeTestFile(t, modDir, "c/c.go", fileLineCPkgSrc)

	absOther := "/abs/other.xgo"
	if runtime.GOOS == "windows" {
		absOther = "C:/abs/other.xgo"
	}
	mainSrc := "package main\n" + // 1
		"\n" + // 2
		"import \"example.com/flir/c\"\n" + // 3
		"\n" + // 4
		"var sinkFile *c.Char\n" + // 5
		"var sinkLine c.Int\n" + // 6
		"\n" + // 7
		"func main() {\n" + // 8
		"\tf1, f2 := c.SRC_FILE, c.SRC_FILE\n" + // 9
		"\tl1, l2 := c.SRC_LINE, c.SRC_LINE\n" + // 10
		"\tsinkFile = f1\n" + // 11
		"\tsinkFile = f2\n" + // 12
		"\tsinkLine = l1 + l2\n" + // 13
		"//line virtual.xgo:200\n" + // overrides next line to 200 (column 1 per Go spec)
		"\tsinkFile = c.SRC_FILE\n" + // 200
		"\tsinkLine = c.SRC_LINE\n" + // 201
		"//line " + absOther + ":300\n" + // absolute path override (column 1 per Go spec)
		"\tsinkFile = c.SRC_FILE\n" + // 300
		"\tsinkLine = c.SRC_LINE\n" + // 301
		"}\n"

	writeTestFile(t, modDir, "main.go", mainSrc)

	// 1. Inspect declaring pkg c directly: must emit zero storage for SRC_FILE/SRC_LINE.
	cArts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      modDir,
		Target:   spec,
		OptLevel: build.OptO0,
	}, false, "./c")
	if err != nil {
		t.Fatalf("InspectPackages(./c): %v", err)
	}
	cArt := cArts["example.com/flir/c"]
	if cArt == nil {
		t.Fatalf("missing pkg c artifact in %v", cArts)
	}
	if strings.Contains(cArt.IR, "SRC_FILE") || strings.Contains(cArt.IR, "SRC_LINE") {
		t.Fatalf("declaring pkg c IR must emit zero storage for SRC_FILE/SRC_LINE:\n%s", cArt.IR)
	}

	// 2. Untrimmed IR build of main.
	artsUntrimmed, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      modDir,
		Target:   spec,
		OptLevel: build.OptO0,
		TrimPath: false,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(untrimmed): %v", err)
	}
	mainArt := artsUntrimmed["example.com/flir"]
	if mainArt == nil {
		mainArt = artsUntrimmed["main"]
	}
	if mainArt == nil {
		t.Fatalf("missing main artifact in %v", artsUntrimmed)
	}
	mainUntrimmedIR := mainArt.IR
	normModDir := filepath.ToSlash(modDir)
	if !strings.Contains(mainUntrimmedIR, normModDir+"/main.go\\00") {
		t.Fatalf("untrimmed main IR missing full path %q:\n%s", normModDir+"/main.go\\00", mainUntrimmedIR)
	}
	if !strings.Contains(mainUntrimmedIR, `c"`+normModDir+`/virtual.xgo\00"`) {
		t.Fatalf("untrimmed main IR missing relative //line override %s/virtual.xgo:\n%s", normModDir, mainUntrimmedIR)
	}
	if !strings.Contains(mainUntrimmedIR, `c"`+absOther+`\00"`) {
		t.Fatalf("untrimmed main IR missing absolute //line override %s:\n%s", absOther, mainUntrimmedIR)
	}
	// Equal file strings in main.go must be deduplicated into a single private unnamed_addr constant.
	wantLit := `c"` + normModDir + `/main.go\00"`
	if got := strings.Count(mainUntrimmedIR, wantLit); got != 1 {
		t.Fatalf("expected deduplicated single constant %s, got %d occurrences:\n%s", wantLit, got, mainUntrimmedIR)
	}
	if !strings.Contains(mainUntrimmedIR, "private unnamed_addr constant") {
		t.Fatalf("expected private unnamed_addr constant in main IR:\n%s", mainUntrimmedIR)
	}

	// 2. Trimmed IR build on the SAME driver & cache: must switch to module-relative path and never leak modDir.
	artsTrimmed, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      modDir,
		Target:   spec,
		OptLevel: build.OptO0,
		TrimPath: true,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(trimmed): %v", err)
	}
	mainTrimArt := artsTrimmed["example.com/flir"]
	if mainTrimArt == nil {
		mainTrimArt = artsTrimmed["main"]
	}
	if mainTrimArt == nil {
		t.Fatalf("missing trimmed main artifact in %v", artsTrimmed)
	}
	mainTrimmedIR := mainTrimArt.IR
	if !strings.Contains(mainTrimmedIR, `c"example.com/flir/main.go\00"`) {
		t.Fatalf("trimmed main IR missing module-relative path:\n%s", mainTrimmedIR)
	}
	if strings.Contains(mainTrimmedIR, normModDir) {
		t.Fatalf("trimmed main IR leaked local modDir %q:\n%s", normModDir, mainTrimmedIR)
	}
	if !strings.Contains(mainTrimmedIR, `c"example.com/flir/virtual.xgo\00"`) {
		t.Fatalf("trimmed main IR missing trimmed relative //line override example.com/flir/virtual.xgo:\n%s", mainTrimmedIR)
	}
	if !strings.Contains(mainTrimmedIR, `c"`+absOther+`\00"`) {
		t.Fatalf("trimmed main IR lost absolute //line override %s:\n%s", absOther, mainTrimmedIR)
	}

	// 3. Negative compile-time diagnostics through the full driver.
	negCases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "assign_line",
			src:  "package main\nimport \"example.com/flir/c\"\nfunc main() { c.SRC_LINE = 3 }\n",
			want: "cannot assign",
		},
		{
			name: "inc_line",
			src:  "package main\nimport \"example.com/flir/c\"\nfunc main() { c.SRC_LINE++ }\n",
			want: "cannot assign",
		},
		{
			name: "addr_file",
			src:  "package main\nimport \"example.com/flir/c\"\nfunc main() { _ = &c.SRC_FILE }\n",
			want: "cannot take the address",
		},
		{
			name: "unknown_llgo_var",
			src:  "package main\n//go:linkname BAD llgo.bogus\nvar BAD *byte\nfunc main() { _ = BAD }\n",
			want: "LLGO0106",
		},
		{
			name: "wrong_line_type",
			src:  "package main\n//go:linkname BAD llgo.line\nvar BAD float64\nfunc main() { _ = BAD }\n",
			want: "LLGO0205",
		},
	}
	for _, tc := range negCases {
		t.Run("neg_"+tc.name, func(t *testing.T) {
			negDir := t.TempDir()
			writeTestFile(t, negDir, "go.mod", "module example.com/flir\n\ngo 1.24\n")
			writeTestFile(t, negDir, "c/c.go", fileLineCPkgSrc)
			writeTestFile(t, negDir, "main.go", tc.src)
			_, _, ierr := drv.InspectPackages(context.Background(), build.Config{
				Dir:    negDir,
				Target: spec,
			}, false, ".")
			if ierr == nil {
				t.Fatalf("%s: expected compile error containing %q, got nil", tc.name, tc.want)
			}
			if !strings.Contains(ierr.Error(), tc.want) {
				t.Fatalf("%s: error = %q, want substring %q", tc.name, ierr.Error(), tc.want)
			}
		})
	}
}

// TestE2E_FileLine_NativeExec compiles and executes a real native binary at
// both -O0 and -O2 (with and without -trimpath), asserting real NUL-terminated
// C strings via libc strlen/strcmp and exact line numbers across:
//   - cross-package c.SRC_FILE / c.SRC_LINE
//   - multiple lines and multiple uses on the same line (including deduplication)
//   - closures
//   - generic function bodies (reporting body position, not instantiation site)
//   - package-level variable initializers (static & dynamic)
//   - //line directive overrides
//   - -trimpath module-relative paths with zero local temp-dir leakage
func TestE2E_FileLine_NativeExec(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, sharedE2ECache(t))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/fileline\n\ngo 1.24\n")
	writeTestFile(t, modDir, "c/c.go", fileLineCPkgSrc)

	mainSrc := "package main\n" + // 1
		"\n" + // 2
		"import (\n" + // 3
		"\t\"unsafe\"\n" + // 4
		"\t\"example.com/fileline/c\"\n" + // 5
		")\n" + // 6
		"\n" + // 7
		"var initFile = c.SRC_FILE\n" + // 8
		"var initLine = c.SRC_LINE\n" + // 9
		"var dynLine = int(c.SRC_LINE) + dynOff()\n" + // 10
		"\n" + // 11
		"func dynOff() int { return 1000 }\n" + // 12
		"\n" + // 13
		"func cstrToGo(p *c.Char) string {\n" + // 14
		"\tn := c.Strlen(p)\n" + // 15
		"\treturn unsafe.String((*byte)(unsafe.Pointer(p)), n)\n" + // 16
		"}\n" + // 17
		"\n" + // 18
		"func genLoc[T any](v T) (*c.Char, c.Int) {\n" + // 19
		"\t_ = v\n" + // 20
		"\treturn c.SRC_FILE, c.SRC_LINE\n" + // 21
		"}\n" + // 22
		"\n" + // 23
		"func main() {\n" + // 24
		"\tf1, f2 := c.SRC_FILE, c.SRC_FILE\n" + // 25
		"\tl1, l2 := c.SRC_LINE, c.SRC_LINE\n" + // 26
		"\tclosure := func() (*c.Char, c.Int) {\n" + // 27
		"\t\treturn c.SRC_FILE, c.SRC_LINE\n" + // 28
		"\t}\n" + // 29
		"\tcf, cl := closure()\n" + // 30
		"\tgf1, gl1 := genLoc[int](1)\n" + // 31
		"\tgf2, gl2 := genLoc[string](\"hi\")\n" + // 32
		"//line other.go:100\n" + // relative override -> modDir/other.go (trimmed: example.com/fileline/other.go)
		"\tof, ol := c.SRC_FILE, c.SRC_LINE\n" + // 100
		"//line /abs/other.go:200\n" + // absolute override -> /abs/other.go
		"\taf, al := c.SRC_FILE, c.SRC_LINE\n" + // 200
		"\tif f1 != f2 {\n" +
		"\t\tpanic(\"expected deduplicated SRC_FILE pointer\")\n" +
		"\t}\n" +
		"\tif c.Strcmp(f1, initFile) != 0 || c.Strcmp(f1, cf) != 0 || c.Strcmp(f1, gf1) != 0 || c.Strcmp(f1, gf2) != 0 {\n" +
		"\t\tpanic(\"mismatched SRC_FILE content\")\n" +
		"\t}\n" +
		"\tprintln(\"FILE=\" + cstrToGo(f1))\n" +
		"\tprintln(\"LINES=\", initLine, dynLine, l1, l2, cl, gl1, gl2)\n" +
		"\tprintln(\"OVERRIDE_REL=\" + cstrToGo(of), ol)\n" +
		"\tprintln(\"OVERRIDE_ABS=\" + cstrToGo(af), al)\n" +
		"}\n"

	writeTestFile(t, modDir, "main.go", mainSrc)

	normModDir := filepath.ToSlash(modDir)
	for _, tc := range []struct {
		name     string
		opt      build.OptLevel
		trimPath bool
	}{
		{"O0_untrimmed", build.OptO0, false},
		{"O2_untrimmed", build.OptO2, false},
		{"O0_trimpath", build.OptO0, true},
		{"O2_trimpath", build.OptO2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binPath := filepath.Join(t.TempDir(), "fl_"+tc.name)
			res, err := drv.Build(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: binPath,
				Target:     spec,
				OptLevel:   tc.opt,
				TrimPath:   tc.trimPath,
			}, ".")
			if err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}
			got := runNativeBinary(t, res.OutputPath)
			lines := strings.Split(got, "\n")
			if len(lines) != 4 {
				t.Fatalf("%s: unexpected output (%d lines):\n%s", tc.name, len(lines), got)
			}

			wantFileLine := "FILE=" + normModDir + "/main.go"
			wantOverrideRel := "OVERRIDE_REL=" + normModDir + "/other.go 100"
			if tc.trimPath {
				wantFileLine = "FILE=example.com/fileline/main.go"
				wantOverrideRel = "OVERRIDE_REL=example.com/fileline/other.go 100"
				if strings.Contains(lines[0], normModDir) || strings.Contains(lines[2], normModDir) {
					t.Fatalf("%s: -trimpath leaked local dir %q in output:\n%s", tc.name, normModDir, got)
				}
			}
			if lines[0] != wantFileLine {
				t.Fatalf("%s: line 0 = %q, want %q", tc.name, lines[0], wantFileLine)
			}
			wantLines := "LINES= 9 1010 26 26 28 21 21"
			if lines[1] != wantLines {
				t.Fatalf("%s: line 1 = %q, want %q", tc.name, lines[1], wantLines)
			}
			if lines[2] != wantOverrideRel {
				t.Fatalf("%s: line 2 = %q, want %q", tc.name, lines[2], wantOverrideRel)
			}
			wantOverrideAbs := "OVERRIDE_ABS=/abs/other.go 200"
			if lines[3] != wantOverrideAbs {
				t.Fatalf("%s: line 3 = %q, want %q", tc.name, lines[3], wantOverrideAbs)
			}
		})
	}
}
