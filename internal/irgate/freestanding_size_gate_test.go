package irgate_test

import (
	"context"
	"debug/macho"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

const freestandingHelloGateSrc = `package main

func main() {
	println("hello")
}
`

const freestandingFmtConstGateSrc = `package main

import "fmt"

func main() {
	fmt.Printf("%d %s\n", 42, "ok")
}
`

const reflectPruneFmtDynGateSrc = `package main

import (
	"fmt"
	"os"
)

type DeadUnboxed struct{ N int }

//go:noinline
func (d DeadUnboxed) String() string { return "dead-unboxed-string" }

//go:noinline
func (d DeadUnboxed) GoString() string { return "dead-unboxed-gostring" }

//go:noinline
func (d DeadUnboxed) Error() string { return "dead-unboxed-error" }

type LiveBoxed struct{ Tag string }

//go:noinline
func (b LiveBoxed) String() string { return b.Tag }

func main() {
	var d DeadUnboxed
	d.N = len(os.Args)
	if d.N < 0 {
		panic("unreachable")
	}
	dynFmt := "%d %s %v\n"
	if len(os.Args) > 99 {
		dynFmt = os.Args[1]
	}
	fmt.Printf(dynFmt, 42, "ok", LiveBoxed{Tag: "live"})
}
`

const reflectPruneJSONDynGateSrc = `package main

import (
	"encoding/json"
	"fmt"
	"os"
)

type DeadJSON struct{ Secret int }

//go:noinline
func (d DeadJSON) MarshalJSON() ([]byte, error) { return []byte("999"), nil }

//go:noinline
func (d DeadJSON) String() string { return "dead-json-string" }

type Payload struct {
	ID   int    ` + "`json:\"id\"`" + `
	Name string ` + "`json:\"name\"`" + `
	OK   bool   ` + "`json:\"ok\"`" + `
}

func main() {
	var dead DeadJSON
	dead.Secret = len(os.Args)
	if dead.Secret < 0 {
		panic("unreachable")
	}
	raw := ` + "`{\"id\":42,\"name\":\"bench\",\"ok\":true}`" + `
	dynFmt := "%s\n"
	if len(os.Args) > 99 {
		raw = os.Args[1]
		dynFmt = os.Args[2]
	}
	var p Payload
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		panic(err)
	}
	out, err := json.Marshal(&p)
	if err != nil {
		panic(err)
	}
	fmt.Printf(dynFmt, string(out))
}
`

func extractNormalizedIRGlobalsAndDecls(ir string) (globals []string, decls []string) {
	clean := func(s string) string {
		s = reIRTrailCmt.ReplaceAllString(s, "")
		s = reIRMeta.ReplaceAllString(s, "")
		s = reIRAttrGrp.ReplaceAllString(s, "")
		for {
			next := reIRRTTIHash.ReplaceAllString(s, "${1}.<hash>")
			if next == s {
				break
			}
			s = next
		}
		s = reIRStrHash.ReplaceAllString(s, `${1}<hash>"`)
		s = reIRAnonHash.ReplaceAllString(s, `${1}<hash>"`)
		return strings.TrimRight(s, " \t")
	}
	for _, line := range strings.Split(strings.ReplaceAll(ir, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "@") && strings.Contains(t, " = ") {
			globals = append(globals, clean(t))
		} else if strings.HasPrefix(t, "declare ") {
			decls = append(decls, clean(t))
		}
	}
	slices.Sort(globals)
	slices.Sort(decls)
	return globals, decls
}

func buildFreestandingModuleSnapshot(title string, ir string) string {
	mod := parseIRModule(ir)
	globals, decls := extractNormalizedIRGlobalsAndDecls(ir)
	var b strings.Builder
	fmt.Fprintf(&b, "; === %s ===\n", title)
	b.WriteString("; Globals:\n")
	if len(globals) == 0 {
		b.WriteString(";   (none)\n")
	}
	for _, g := range globals {
		b.WriteString(g)
		b.WriteByte('\n')
	}
	b.WriteString("; Declares:\n")
	for _, d := range decls {
		b.WriteString(d)
		b.WriteByte('\n')
	}
	b.WriteString("; Defines:\n")
	names := slices.Clone(mod.order)
	slices.Sort(names)
	for _, name := range names {
		b.WriteString(normalizeFuncBodyIR(mod.funcs[name].raw))
		b.WriteString("\n\n")
	}
	return b.String()
}

// TestFreestandingMinimalIRSnapshot locks the exact normalized LLGo-emitted
// LLVM IR, global declarations, and external calls of minimal println("hello")
// and fmt_const programs under pinned linux/amd64 -O2 TrimPath=true so any
// accidental writable __DATA global, __llgo_argc/__llgo_argv leak, or runtime
// pull fails deterministically across Linux, macOS, and Windows CI hosts.
func TestFreestandingMinimalIRSnapshot(t *testing.T) {
	t.Parallel()
	env := newShowcaseEnv(t)

	inspectProgram := func(name, src string) string {
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/"+name+"\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", src)
		arts := env.inspectO2(t, dir)
		if err := verifyArtifactsParallel(env.clangPath, arts); err != nil {
			t.Fatalf("%s: verifyArtifactsParallel: %v", name, err)
		}
		if len(arts) != 1 || arts["main"] == nil {
			var keys []string
			for k := range arts {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			t.Fatalf("%s: expected only package main (zero runtime/fmt/os pulls), got %v", name, keys)
		}
		ir := arts["main"].IR
		globals, _ := extractNormalizedIRGlobalsAndDecls(ir)
		for _, g := range globals {
			if strings.Contains(g, " global ") && !strings.Contains(g, " constant ") {
				t.Fatalf("%s: unexpected mutable writable global in freestanding IR: %s", name, g)
			}
		}
		return ir
	}

	helloIR := inspectProgram("hello", freestandingHelloGateSrc)
	fmtConstIR := inspectProgram("fmtconst", freestandingFmtConstGateSrc)

	var snap strings.Builder
	snap.WriteString("; LLGo Canonical Normalized Freestanding Minimal LLVM IR Snapshot (target: linux/amd64, -O2)\n")
	snap.WriteString("; Regenerate intentionally with: go test ./internal/irgate -run TestFreestandingMinimalIRSnapshot -update-ir-snapshots\n\n")
	snap.WriteString(buildFreestandingModuleSnapshot("freestanding: println(\"hello\")", helloIR))
	snap.WriteString(buildFreestandingModuleSnapshot("freestanding: fmt_const", fmtConstIR))

	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "freestanding_minimal.ir.snap"), snap.String())
}

// TestFreestandingMinimalBinarySectionAndSizeGate builds native hello and
// fmt_const executables, executes them, and verifies zero writable __DATA
// payload (and stripped Mach-O size <= 36 KiB on darwin/arm64, tracking the
// 32.7 KiB C puts Mach-O physical floor).
func TestFreestandingMinimalBinarySectionAndSizeGate(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	drv, _ := sharedTestDriverWithBackend(t)

	cases := []struct {
		name       string
		src        string
		wantStdout string
		wantStderr string
	}{
		{
			name:       "hello",
			src:        freestandingHelloGateSrc,
			wantStderr: "hello",
		},
		{
			name:       "fmt_const",
			src:        freestandingFmtConstGateSrc,
			wantStdout: "42 ok",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			outBin := filepath.Join(t.TempDir(), tc.name)
			if spec.IsWindows() {
				outBin += ".exe"
			}
			writeTestFile(t, modDir, "go.mod", "module example.com/fsgate_"+tc.name+"\n\ngo 1.24\n")
			writeTestFile(t, modDir, "main.go", tc.src)

			cfg := build.Config{
				Dir:        modDir,
				Target:     spec,
				OptLevel:   build.OptO2,
				OutputPath: outBin,
			}
			if _, err := drv.Build(context.Background(), cfg, "."); err != nil {
				t.Fatalf("drv.Build(%s): %v", tc.name, err)
			}

			gotOut, gotErr := runNativeBinaryStreams(t, outBin)
			if gotOut != tc.wantStdout || gotErr != tc.wantStderr {
				t.Fatalf("%s output = (stdout=%q, stderr=%q), want (stdout=%q, stderr=%q)",
					tc.name, gotOut, gotErr, tc.wantStdout, tc.wantStderr)
			}

			assertSymbolsAbsent(t, binarySymbolNames(t, outBin),
				"__llgo_argc", "__llgo_argv", "runtime.init", "runtime.rtEnableMultiM")

			if runtime.GOOS == "darwin" {
				mf, err := macho.Open(outBin)
				if err != nil {
					t.Fatalf("macho.Open(%s): %v", outBin, err)
				}
				for _, load := range mf.Loads {
					if seg, ok := load.(*macho.Segment); ok && seg.Name == "__DATA" {
						mf.Close()
						t.Fatalf("%s unexpectedly emitted writable __DATA segment (filesz=%d, memsz=%d)",
							tc.name, seg.Filesz, seg.Memsz)
					}
				}
				for _, sec := range mf.Sections {
					if sec.Seg == "__DATA" {
						mf.Close()
						t.Fatalf("%s unexpectedly emitted writable __DATA section %s (size=%d)",
							tc.name, sec.Name, sec.Size)
					}
				}
				mf.Close()

				if stripPath, err := exec.LookPath("strip"); err == nil && runtime.GOARCH == "arm64" {
					stripped := outBin + ".stripped"
					raw, err := os.ReadFile(outBin)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(stripped, raw, 0o755); err != nil {
						t.Fatal(err)
					}
					if out, err := exec.Command(stripPath, stripped).CombinedOutput(); err != nil {
						t.Fatalf("strip %s: %v\n%s", tc.name, err, string(out))
					}
					fi, err := os.Stat(stripped)
					if err != nil {
						t.Fatal(err)
					}
					const maxStrippedMachO = 36 * 1024
					t.Logf("%s stripped darwin/arm64 Mach-O size = %d B (%.1f KiB, ceiling %d B)",
						tc.name, fi.Size(), float64(fi.Size())/1024, maxStrippedMachO)
					if fi.Size() > maxStrippedMachO {
						t.Fatalf("%s stripped darwin/arm64 size = %d B exceeds ceiling %d B (36 KiB)",
							tc.name, fi.Size(), maxStrippedMachO)
					}
				}
			}
		})
	}
}

// TestReflectPruneDynIRAndSymbolGate locks closed-world per-receiver reflect
// pruning on fmt_dyn and json_dyn scenarios: dead unboxed matching-signature
// methods and unreachable reflect.makeMethodValue/funcLayout must stay pruned
// from emitted LLVM IR while live boxed methods and dynamic formatting/JSON
// round-trips stay intact.
func TestReflectPruneDynIRAndSymbolGate(t *testing.T) {
	t.Parallel()
	env := newShowcaseEnv(t)

	t.Run("fmt_dyn", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/fmtdyngate\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", reflectPruneFmtDynGateSrc)
		arts := env.inspectO2(t, dir)
		if err := verifyArtifactsParallel(env.clangPath, arts); err != nil {
			t.Fatalf("fmt_dyn verifyArtifactsParallel: %v", err)
		}
		mainMod := parseIRModule(arts["main"].IR)
		if mainMod.funcs["(main.DeadUnboxed).String"] != nil ||
			mainMod.funcs["(main.DeadUnboxed).GoString"] != nil ||
			mainMod.funcs["(main.DeadUnboxed).Error"] != nil {
			t.Fatalf("fmt_dyn retained dead unboxed DeadUnboxed methods in main IR: %v", mainMod.order)
		}
		if mainMod.funcs["(main.LiveBoxed).String"] == nil {
			t.Fatalf("fmt_dyn missing live boxed (main.LiveBoxed).String in main IR: %v", mainMod.order)
		}
		reflArt := arts["reflect"]
		if reflArt == nil {
			t.Fatal("fmt_dyn missing expected reflect package")
		}
		reflMod := parseIRModule(reflArt.IR)
		for _, pruned := range []string{"reflect.makeMethodValue", "reflect.funcLayout"} {
			if reflMod.funcs[pruned] != nil {
				t.Fatalf("fmt_dyn unexpectedly retained pruned %s in reflect IR", pruned)
			}
		}
		const maxReflectDefinedFuncs = 140
		t.Logf("fmt_dyn reflect defined funcs = %d (ceiling %d)", len(reflMod.order), maxReflectDefinedFuncs)
		if len(reflMod.order) > maxReflectDefinedFuncs {
			t.Fatalf("fmt_dyn reflect defined func count %d exceeds ceiling %d", len(reflMod.order), maxReflectDefinedFuncs)
		}
	})

	t.Run("json_dyn", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		writeTestFile(t, dir, "go.mod", "module example.com/jsondyngate\n\ngo 1.24\n")
		writeTestFile(t, dir, "main.go", reflectPruneJSONDynGateSrc)
		arts := env.inspectO2(t, dir)
		if err := verifyArtifactsParallel(env.clangPath, arts); err != nil {
			t.Fatalf("json_dyn verifyArtifactsParallel: %v", err)
		}
		mainMod := parseIRModule(arts["main"].IR)
		if mainMod.funcs["(main.DeadJSON).MarshalJSON"] != nil ||
			mainMod.funcs["(main.DeadJSON).String"] != nil {
			t.Fatalf("json_dyn retained dead unboxed DeadJSON methods in main IR: %v", mainMod.order)
		}
		reflArt := arts["reflect"]
		if reflArt == nil {
			t.Fatal("json_dyn missing expected reflect package")
		}
		reflMod := parseIRModule(reflArt.IR)
		for _, pruned := range []string{"reflect.makeMethodValue", "reflect.funcLayout"} {
			if reflMod.funcs[pruned] != nil {
				t.Fatalf("json_dyn unexpectedly retained pruned %s in reflect IR", pruned)
			}
		}
	})
}
