package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/objpcln"
)

func buildFreshLLGOBinary(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("native CLI E2E test requires unix host, got %s", runtime.GOOS)
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang unavailable on PATH")
	}
	bin := filepath.Join(t.TempDir(), "llgo")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build cmd/llgo failed: %v\n%s", err, out)
	}
	return bin
}

func runFreshLLGO(t *testing.T, llgoBin, dir string, extraEnv []string, stdin string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.Command(llgoBin, args...)
	cmd.Dir = dir
	env := append(os.Environ(), "LLGOENV=off")
	env = append(env, extraEnv...)
	cmd.Env = env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			t.Fatalf("exec %s %v failed: %v", llgoBin, args, err)
		}
	}
	return code, stdout.String(), stderr.String()
}

func TestE2E_GoCLIParity_TestJSONExecTraceAndSubcommands(t *testing.T) {
	llgoBin := buildFreshLLGOBinary(t)
	cacheDir := filepath.Join(t.TempDir(), "cache")
	modDir := t.TempDir()

	writeFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(modDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("go.mod", "module example.com/paritye2e\n\ngo 1.24\n")
	writeFile("cmd/hello/main.go", `package main

import (
	"fmt"
	"os"
)

var tag = "default"

func main() {
	fmt.Printf("hello:%s:%s\n", tag, os.Getenv("EXEC_WRAP_MARK"))
}
`)
	writeFile("calc/calc.go", "package calc\n\nfunc Add(a, b int) int { return a + b }\n")
	writeFile("calc/calc_test.go", `package calc

import (
	"os"
	"testing"
)

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatal("bad sum")
	}
	t.Log("wrap=" + os.Getenv("EXEC_WRAP_MARK"))
}

func TestFailOnEnv(t *testing.T) {
	if os.Getenv("FORCE_TEST_FAIL") == "1" {
		t.Fatal("forced failure")
	}
}
`)
	writeFile("notest/lib.go", "package notest\n\nfunc Identity(x int) int { return x }\n")

	// Wrapper script for -exec verification in both `llgo run` and `llgo test`.
	wrapScript := filepath.Join(t.TempDir(), "wrap.sh")
	if err := os.WriteFile(wrapScript, []byte("#!/bin/sh\nexport EXEC_WRAP_MARK=\"$1\"\nshift\nexec \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. `llgo test -json` streaming valid Go test JSON events (including no-test-files & failure).
	code, stdout, stderr := runFreshLLGO(t, llgoBin, modDir, nil, "",
		"test", "-json", "-cache-dir="+cacheDir, "./calc", "./notest")
	if code != 0 {
		t.Fatalf("llgo test -json exited %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	var seenCalcPass, seenTestAddPass, seenNoTestSkip bool
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev struct {
			Action  string
			Package string
			Test    string
			Output  string
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid JSON line %q: %v", line, err)
		}
		if ev.Package == "example.com/paritye2e/calc" && ev.Test == "TestAdd" && ev.Action == "pass" {
			seenTestAddPass = true
		}
		if ev.Package == "example.com/paritye2e/calc" && ev.Test == "" && ev.Action == "pass" {
			seenCalcPass = true
		}
		if ev.Package == "example.com/paritye2e/notest" && ev.Test == "" && ev.Action == "skip" {
			seenNoTestSkip = true
		}
	}
	if !seenCalcPass || !seenTestAddPass || !seenNoTestSkip {
		t.Fatalf("missing expected JSON events (calc=%v TestAdd=%v skip=%v):\n%s", seenCalcPass, seenTestAddPass, seenNoTestSkip, stdout)
	}

	// 1b. `llgo test -json` failing test emits valid fail JSON events and non-zero exit code.
	code, stdout, stderr = runFreshLLGO(t, llgoBin, modDir, []string{"FORCE_TEST_FAIL=1"}, "",
		"test", "-json", "-cache-dir="+cacheDir, "./calc")
	if code == 0 {
		t.Fatalf("expected failing llgo test -json to exit non-zero\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	var seenTestFail, seenPkgFail bool
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev struct {
			Action  string
			Package string
			Test    string
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("invalid fail JSON line %q: %v", line, err)
		}
		if ev.Package == "example.com/paritye2e/calc" && ev.Test == "TestFailOnEnv" && ev.Action == "fail" {
			seenTestFail = true
		}
		if ev.Package == "example.com/paritye2e/calc" && ev.Test == "" && ev.Action == "fail" {
			seenPkgFail = true
		}
	}
	if !seenTestFail || !seenPkgFail {
		t.Fatalf("missing fail JSON events (test=%v pkg=%v):\n%s", seenTestFail, seenPkgFail, stdout)
	}

	// 2. `llgo test -exec` and `llgo run -exec` + `-C` before and after subcommand.
	code, stdout, stderr = runFreshLLGO(t, llgoBin, t.TempDir(), nil, "",
		"test", "-C", modDir, "-v", "-exec", wrapScript+" from-test-exec", "-cache-dir="+cacheDir, "./calc")
	if code != 0 || !strings.Contains(stdout, "wrap=from-test-exec") {
		t.Fatalf("llgo test -C -exec failed (code=%d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	code, stdout, stderr = runFreshLLGO(t, llgoBin, t.TempDir(), nil, "",
		"-C", modDir, "run", "-exec", wrapScript+" from-run-exec", "-cache-dir="+cacheDir, "./cmd/hello")
	if code != 0 || strings.TrimSpace(stdout) != "hello:default:from-run-exec" {
		t.Fatalf("llgo -C run -exec = (code=%d, stdout=%q, stderr=%q)", code, stdout, stderr)
	}

	// 3. `-trace` (execution trace -> -test.trace) decoupled from `-debug-trace` (Chrome build trace),
	//    alongside `-fullpath`, `-shuffle=1`, `-outputdir`, `-cpuprofile`, `-memprofile`.
	profDir := filepath.Join(t.TempDir(), "profiles")
	buildTrace := filepath.Join(t.TempDir(), "compiler-build-trace.json")
	code, stdout, stderr = runFreshLLGO(t, llgoBin, modDir, nil, "",
		"test",
		"-cache-dir="+cacheDir,
		"-debug-trace="+buildTrace,
		"-outputdir="+profDir,
		"-trace=exec.trace",
		"-cpuprofile=cpu.prof",
		"-memprofile=mem.prof",
		"-memprofilerate=1",
		"-fullpath",
		"-shuffle=1",
		"./calc",
	)
	if code != 0 {
		t.Fatalf("llgo test profile/trace flags failed (code=%d)\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if raw, err := os.ReadFile(buildTrace); err != nil || !strings.Contains(string(raw), `"traceEvents"`) {
		t.Fatalf("expected Chrome build trace JSON at %s: err=%v", buildTrace, err)
	}
	if info, err := os.Stat(filepath.Join(profDir, "exec.trace")); err != nil || info.Size() == 0 {
		t.Fatalf("expected non-empty Go execution trace at %s/exec.trace: err=%v", profDir, err)
	}
	if _, err := os.Stat(filepath.Join(profDir, "cpu.prof")); err != nil {
		t.Fatalf("expected cpu.prof in %s: %v", profDir, err)
	}

	// 4. `llgo install` into GOBIN + executing installed binary.
	gobin := filepath.Join(t.TempDir(), "gobin")
	code, _, stderr = runFreshLLGO(t, llgoBin, modDir, []string{"GOBIN=" + gobin}, "",
		"install", "-cache-dir="+cacheDir, "-p", "2", "./cmd/hello")
	if code != 0 {
		t.Fatalf("llgo install failed (code=%d): %s", code, stderr)
	}
	installedOut, err := exec.Command(filepath.Join(gobin, "hello")).CombinedOutput()
	if err != nil || strings.TrimSpace(string(installedOut)) != "hello:default:" {
		t.Fatalf("installed binary output = (%q, %v)", string(installedOut), err)
	}

	// 5. Delegated `llgo list`, `llgo list -m`, `llgo vet`, and `llgo bug -n`.
	code, stdout, stderr = runFreshLLGO(t, llgoBin, t.TempDir(), nil, "", "list", "-C", modDir, "./calc")
	if code != 0 || strings.TrimSpace(stdout) != "example.com/paritye2e/calc" {
		t.Fatalf("llgo list -C = (code=%d, stdout=%q, stderr=%q)", code, stdout, stderr)
	}
	code, stdout, stderr = runFreshLLGO(t, llgoBin, modDir, nil, "", "list", "-m")
	if code != 0 || strings.TrimSpace(stdout) != "example.com/paritye2e" {
		t.Fatalf("llgo list -m = (code=%d, stdout=%q, stderr=%q)", code, stdout, stderr)
	}
	code, _, stderr = runFreshLLGO(t, llgoBin, modDir, nil, "", "vet", "./...")
	if code != 0 {
		t.Fatalf("llgo vet failed (code=%d): %s", code, stderr)
	}
	code, stdout, stderr = runFreshLLGO(t, llgoBin, modDir, nil, "", "bug", "-n")
	if code != 0 || !strings.Contains(stdout, "llgo version") || !strings.Contains(stdout, "### Toolchain") {
		t.Fatalf("llgo bug -n = (code=%d, stdout=%q, stderr=%q)", code, stdout, stderr)
	}
}

func TestE2E_GoCLIParity_BuildFlagsCacheOverlayExtLDLangAndSymbolize(t *testing.T) {
	llgoBin := buildFreshLLGOBinary(t)
	cacheDir := filepath.Join(t.TempDir(), "cache")
	modDir := t.TempDir()

	writeFile := func(rel, body string) {
		t.Helper()
		full := filepath.Join(modDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("go.mod", "module example.com/flagsdemo\n\ngo 1.24\n")
	writeFile("msg/msg.go", "package msg\n\nfunc Text() string { return \"orig\" }\n")
	writeFile("main.go", `package main

import "example.com/flagsdemo/msg"

var label = "base"

func leaf() string { return label + ":" + msg.Text() }

func main() {
	println(leaf())
}
`)

	// 1. GOFLAGS + CLI override + `-p 2` + `-a` force rebuild.
	binPath := filepath.Join(t.TempDir(), "demo")
	code, _, stderr := runFreshLLGO(t, llgoBin, modDir,
		[]string{`GOFLAGS='-ldflags=-X main.label=from-goflags' -p=2`},
		"",
		"build", "-v", "-cache-dir="+cacheDir, "-o", binPath, ".",
	)
	if code != 0 {
		t.Fatalf("cold GOFLAGS build failed (code=%d): %s", code, stderr)
	}
	if out, err := exec.Command(binPath).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "from-goflags:orig" {
		t.Fatalf("GOFLAGS binary output = (%q, %v)", string(out), err)
	}

	// Warm repeat hits cache.
	code, _, stderr = runFreshLLGO(t, llgoBin, modDir,
		[]string{`GOFLAGS='-ldflags=-X main.label=from-goflags'`},
		"",
		"build", "-v", "-cache-dir="+cacheDir, "-o", binPath, ".",
	)
	if code != 0 || !strings.Contains(stderr, "cgus_rebuilt=0") || !strings.Contains(stderr, "relinked=false") {
		t.Fatalf("expected warm cache hit (code=%d):\n%s", code, stderr)
	}

	// `-a` bypasses cache reads and rebuilds all CGUs while writing fresh entries.
	code, _, stderr = runFreshLLGO(t, llgoBin, modDir,
		[]string{`GOFLAGS='-ldflags=-X main.label=from-goflags'`},
		"",
		"build", "-a", "-v", "-cache-dir="+cacheDir, "-o", binPath, ".",
	)
	if code != 0 || !strings.Contains(stderr, "plan_cache_hit=false") || !strings.Contains(stderr, "cgus_cache_hit=0") || !strings.Contains(stderr, "relinked=true") {
		t.Fatalf("expected -a full rebuild (code=%d):\n%s", code, stderr)
	}

	// Subsequent normal build reuses fresh entries written by `-a`.
	code, _, stderr = runFreshLLGO(t, llgoBin, modDir,
		[]string{`GOFLAGS='-ldflags=-X main.label=from-goflags'`},
		"",
		"build", "-v", "-cache-dir="+cacheDir, "-o", binPath, ".",
	)
	if code != 0 || !strings.Contains(stderr, "cgus_rebuilt=0") || !strings.Contains(stderr, "relinked=false") {
		t.Fatalf("expected post--a warm cache hit (code=%d):\n%s", code, stderr)
	}

	// 2. `-overlay` replaces source file and invalidates cache.
	replPath := filepath.Join(t.TempDir(), "msg_repl.go")
	if err := os.WriteFile(replPath, []byte("package msg\n\nfunc Text() string { return \"overlaid\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ovPath := filepath.Join(modDir, "overlay.json")
	ovContent := fmt.Sprintf(`{"Replace": {"msg/msg.go": %q}}`, replPath)
	if err := os.WriteFile(ovPath, []byte(ovContent), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runFreshLLGO(t, llgoBin, modDir, nil, "",
		"build", "-cache-dir="+cacheDir, "-overlay=overlay.json", "-o", binPath, ".")
	if code != 0 {
		t.Fatalf("overlay build failed (code=%d): %s", code, stderr)
	}
	if out, err := exec.Command(binPath).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "base:overlaid" {
		t.Fatalf("overlay binary output = (%q, %v)", string(out), err)
	}

	// 2b. `-mod=vendor` and `-modfile` E2E builds.
	vendorModDir := t.TempDir()
	writeModFile := func(dir, rel, body string) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeModFile(vendorModDir, "go.mod", "module example.com/vdemo\n\ngo 1.24\n\nrequire example.com/vdep v1.0.0\n")
	writeModFile(vendorModDir, "vendor/modules.txt", "# example.com/vdep v1.0.0\n## explicit; go 1.24\nexample.com/vdep\n")
	writeModFile(vendorModDir, "vendor/example.com/vdep/vdep.go", "package vdep\n\nfunc Val() string { return \"from-vendor\" }\n")
	writeModFile(vendorModDir, "main.go", "package main\n\nimport \"example.com/vdep\"\n\nfunc main() { println(vdep.Val()) }\n")
	vendorBin := filepath.Join(t.TempDir(), "vdemo")
	code, _, stderr = runFreshLLGO(t, llgoBin, vendorModDir, nil, "",
		"build", "-cache-dir="+cacheDir, "-mod=vendor", "-modcacherw", "-o", vendorBin, ".")
	if code != 0 {
		t.Fatalf("-mod=vendor build failed (code=%d): %s", code, stderr)
	}
	if out, err := exec.Command(vendorBin).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "from-vendor" {
		t.Fatalf("vendor binary output = (%q, %v)", string(out), err)
	}

	altDepDir := filepath.Join(t.TempDir(), "altdep")
	writeModFile(altDepDir, "go.mod", "module example.com/vdep\n\ngo 1.24\n")
	writeModFile(altDepDir, "vdep.go", "package vdep\n\nfunc Val() string { return \"from-modfile\" }\n")
	altModPath := filepath.Join(vendorModDir, "alt.mod")
	altModBody := fmt.Sprintf("module example.com/vdemo\n\ngo 1.24\n\nrequire example.com/vdep v1.0.0\n\nreplace example.com/vdep => %s\n", altDepDir)
	writeModFile(vendorModDir, "alt.mod", altModBody)
	modfileBin := filepath.Join(t.TempDir(), "modfile-demo")
	code, _, stderr = runFreshLLGO(t, llgoBin, vendorModDir, nil, "",
		"build", "-cache-dir="+cacheDir, "-mod=readonly", "-modfile="+altModPath, "-o", modfileBin, ".")
	if code != 0 {
		t.Fatalf("-modfile build failed (code=%d): %s", code, stderr)
	}
	if out, err := exec.Command(modfileBin).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "from-modfile" {
		t.Fatalf("modfile binary output = (%q, %v)", string(out), err)
	}

	// 3. `-ldflags="-extld=... -extldflags=... -compressdwarf=false"` invokes custom extld wrapper.
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Fatal(err)
	}
	extLog := filepath.Join(t.TempDir(), "extld.log")
	extWrapper := filepath.Join(t.TempDir(), "extld-wrap.sh")
	wrapBody := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nexec %q \"$@\"\n", extLog, clangPath)
	if err := os.WriteFile(extWrapper, []byte(wrapBody), 0o755); err != nil {
		t.Fatal(err)
	}
	extBin := filepath.Join(t.TempDir(), "extld-demo")
	ldFlagArg := fmt.Sprintf(`-extld=%s -extldflags="-L%s" -compressdwarf=false`, extWrapper, modDir)
	code, _, stderr = runFreshLLGO(t, llgoBin, modDir, nil, "",
		"build", "-cache-dir="+cacheDir, "-ldflags="+ldFlagArg, "-o", extBin, ".")
	if code != 0 {
		t.Fatalf("-extld build failed (code=%d): %s", code, stderr)
	}
	loggedArgs, err := os.ReadFile(extLog)
	if err != nil || !strings.Contains(string(loggedArgs), "-L"+modDir) {
		t.Fatalf("expected extld wrapper log containing -L%s, got (%q, %v)", modDir, string(loggedArgs), err)
	}

	// 4. `-gcflags="-lang=go1.21"` enforces frontend Go language version check.
	rangeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rangeDir, "go.mod"), []byte("module example.com/langchk\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rangeDir, "main.go"), []byte("package main\n\nfunc main() {\n\tsum := 0\n\tfor i := range 5 {\n\t\tsum += i\n\t}\n\tprintln(sum)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	langBin := filepath.Join(t.TempDir(), "langchk")
	code, _, stderr = runFreshLLGO(t, llgoBin, rangeDir, nil, "",
		"build", "-cache-dir="+cacheDir, "-gcflags=-lang=go1.21", "-o", langBin, ".")
	if code == 0 {
		t.Fatalf("expected -gcflags=-lang=go1.21 to reject range-over-int, but build succeeded")
	}
	code, _, stderr = runFreshLLGO(t, llgoBin, rangeDir, nil, "",
		"build", "-cache-dir="+cacheDir, "-gcflags=-lang=go1.22", "-o", langBin, ".")
	if code != 0 {
		t.Fatalf("expected -gcflags=-lang=go1.22 to accept range-over-int (code=%d): %s", code, stderr)
	}

	// 5. `llgo tool symbolize` on BOTH embedded `.llgo_pcln` AND external `.pclntab`.
	embBin := filepath.Join(t.TempDir(), "sym-emb")
	code, _, stderr = runFreshLLGO(t, llgoBin, modDir, nil, "",
		"build", "-cache-dir="+cacheDir, "-pclntab=embedded", "-o", embBin, ".")
	if code != 0 {
		t.Fatalf("embedded pclntab build failed (code=%d): %s", code, stderr)
	}
	embTbl, err := objpcln.LoadEmbeddedSymbolTable(embBin)
	if err != nil || len(embTbl.Entries) == 0 {
		t.Fatalf("LoadEmbeddedSymbolTable(%s) = (entries=%d, err=%v)", embBin, len(embTbl.Entries), err)
	}
	var mainPC uint64
	for _, ent := range embTbl.Entries {
		if ent.Payload != nil && ent.Payload.GoName == "main.main" {
			mainPC = ent.LinkedPC
			break
		}
	}
	if mainPC == 0 {
		t.Fatalf("did not find main.main in embedded .llgo_pcln table (%d entries)", len(embTbl.Entries))
	}
	hexPC := fmt.Sprintf("0x%x", mainPC)
	code, stdout, stderr := runFreshLLGO(t, llgoBin, modDir, nil, "", "tool", "symbolize", embBin, hexPC)
	if code != 0 || !strings.Contains(stdout, "main.main") || !strings.Contains(stdout, "main.go:") {
		t.Fatalf("llgo tool symbolize (embedded args) = (code=%d, stdout=%q, stderr=%q)", code, stdout, stderr)
	}

	// External `.pclntab` mode + stdin stack trace symbolization.
	extSymBin := filepath.Join(t.TempDir(), "sym-ext")
	code, _, stderr = runFreshLLGO(t, llgoBin, modDir, nil, "",
		"build", "-cache-dir="+cacheDir, "-pclntab=external", "-o", extSymBin, ".")
	if code != 0 {
		t.Fatalf("external pclntab build failed (code=%d): %s", code, stderr)
	}
	extTbl, err := objpcln.LoadExternalSymbolTable(extSymBin+".pclntab", extSymBin)
	if err != nil || len(extTbl.Entries) == 0 {
		t.Fatalf("LoadExternalSymbolTable = (%v, %v)", extTbl, err)
	}
	var extMainPC uint64
	for _, ent := range extTbl.Entries {
		if ent.Payload != nil && ent.Payload.GoName == "main.main" {
			extMainPC = ent.LinkedPC
			break
		}
	}
	if extMainPC == 0 {
		t.Fatalf("did not find main.main in external .pclntab table (%d entries)", len(extTbl.Entries))
	}
	traceIn := fmt.Sprintf("panic: test\n??? [pc=0x%x](...)\n\t???:0\n", extMainPC)
	code, stdout, stderr = runFreshLLGO(t, llgoBin, modDir, nil, traceIn, "tool", "symbolize", extSymBin)
	if code != 0 || !strings.Contains(stdout, "main.main(...)") || !strings.Contains(stdout, "main.go:") || strings.Contains(stdout, "???:0") {
		t.Fatalf("llgo tool symbolize (external stdin) = (code=%d, stdout=%q, stderr=%q)", code, stdout, stderr)
	}
}
