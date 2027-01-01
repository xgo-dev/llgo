package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func findGoWasmExecFile(t *testing.T, filename string) string {
	t.Helper()
	goroot := runtime.GOROOT()
	for _, sub := range []string{"lib/wasm", "misc/wasm"} {
		cand := filepath.Join(goroot, filepath.FromSlash(sub), filename)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	return ""
}

// wasmtimeEnv returns the process environment with RAYON_NUM_THREADS bounded
// when unset so Cranelift parallel JIT does not spawn nproc threads and spike
// peak RSS when compiling large -O0 Wasm modules alongside parallel tests.
func wasmtimeEnv() []string {
	env := os.Environ()
	for _, kv := range env {
		if strings.HasPrefix(kv, "RAYON_NUM_THREADS=") {
			return env
		}
	}
	return append(env, "RAYON_NUM_THREADS=2")
}

// wasmNodeMinimalEnv builds a small environment for Node.js running Go's
// standard wasm_exec_node.js, whose Go.run enforces an 8 KiB combined limit on
// argv + env (default Windows CI runner environments exceed 10 KiB).
func wasmNodeMinimalEnv(extra ...string) []string {
	var env []string
	for _, key := range []string{"SystemRoot", "COMSPEC", "TEMP", "TMP", "HOME"} {
		if v := os.Getenv(key); v != "" && len(v) < 512 {
			env = append(env, key+"="+v)
		}
	}
	return append(env, extra...)
}

// TestE2E_WasmArgsEnvAndFlag verifies real os.Args, flag.Parse, os.Environ,
// os.Getenv/Setenv/Unsetenv, os.ReadFile, time.Sleep, runtime.Caller, large
// interface-keyed maps (32-bit Wasm SwissMap hashing), and syscall/js across
// both wasip1/wasm (wasmtime) and js/wasm (Node.js + unmodified Go wasm_exec).
func TestE2E_WasmArgsEnvAndFlag(t *testing.T) {
	t.Parallel()

	_, canWasmObj := probeClangForTriple(t, "wasm32-unknown-wasip1")
	wasmLD, _ := exec.LookPath("wasm-ld")
	if !canWasmObj || wasmLD == "" {
		t.Skip("clang(wasm32) or wasm-ld unavailable")
	}

	const cliSrc = `package main

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"
)

type keyNode struct{ id int }

func (k *keyNode) String() string { return fmt.Sprintf("k%d", k.id) }

//go:noinline
func checkCaller() (string, int, bool) {
	_, file, line, ok := runtime.Caller(1)
	return file, line, ok
}

func main() {
	mode := flag.String("mode", "unset", "mode")
	count := flag.Int("count", 0, "count")
	filePath := flag.String("file", "", "file")
	flag.Parse()

	if len(os.Args) < 1 {
		fmt.Fprintln(os.Stderr, "empty os.Args")
		os.Exit(1)
	}
	gotEnv := os.Getenv("WASM_TEST_ENV")
	foundInEnviron := false
	for _, kv := range os.Environ() {
		if kv == "WASM_TEST_ENV="+gotEnv {
			foundInEnviron = true
			break
		}
	}
	if !foundInEnviron {
		fmt.Fprintln(os.Stderr, "WASM_TEST_ENV missing from os.Environ()")
		os.Exit(1)
	}
	if err := os.Setenv("WASM_SET_KEY", "dyn-val"); err != nil {
		fmt.Fprintln(os.Stderr, "Setenv:", err)
		os.Exit(1)
	}
	dynVal := os.Getenv("WASM_SET_KEY")
	if err := os.Unsetenv("WASM_SET_KEY"); err != nil {
		fmt.Fprintln(os.Stderr, "Unsetenv:", err)
		os.Exit(1)
	}
	_, stillSet := os.LookupEnv("WASM_SET_KEY")

	data, err := os.ReadFile(*filePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ReadFile:", err)
		os.Exit(1)
	}

	time.Sleep(5 * time.Millisecond)

	cFile, cLine, cOK := checkCaller()
	if !cOK || cFile == "" || cLine <= 0 {
		fmt.Fprintf(os.Stderr, "Caller(1) failed: file=%q line=%d ok=%v\n", cFile, cLine, cOK)
		os.Exit(1)
	}
	callerDepth := 0
	for i := 0; i < 64; i++ {
		if _, _, _, ok := runtime.Caller(i); !ok {
			callerDepth = i
			break
		}
	}
	if callerDepth == 0 {
		fmt.Fprintln(os.Stderr, "Caller loop did not terminate")
		os.Exit(1)
	}

	// Grow both empty- and non-empty-interface keyed maps past multiple
	// SwissMap directory splits to verify 32-bit Wasm hash trimming under GC.
	const mapN = 2500
	anyMap := make(map[any]int)
	ifaceMap := make(map[fmt.Stringer]int)
	nodes := make([]*keyNode, mapN)
	for i := 0; i < mapN; i++ {
		n := &keyNode{id: i}
		nodes[i] = n
		anyMap[n] = i * 3
		ifaceMap[n] = i * 5
	}
	runtime.GC()
	if len(anyMap) != mapN || len(ifaceMap) != mapN || anyMap[nodes[1999]] != 1999*3 || ifaceMap[nodes[2499]] != 2499*5 {
		fmt.Fprintln(os.Stderr, "large interface map mismatch")
		os.Exit(1)
	}

	fmt.Printf("WASM-CLI-OK mode=%s count=%d env=%s dyn=%s unset=%v file=%s args=%v maps=%d\n",
		*mode, *count, gotEnv, dynVal, !stillSet, strings.TrimSpace(string(data)), flag.Args(), len(ifaceMap))
}
`

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/wasmcli\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", cliSrc)
	fixturePath := writeTestFile(t, modDir, "fixture.txt", "hello-wasm-io\n")

	t.Run("wasip1_wasmtime", func(t *testing.T) {
		t.Parallel()
		wasiOut := filepath.Join(t.TempDir(), "cli_wasi.wasm")
		llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: wasiOut,
			Opt:    "-O2",
			Env:    []string{"GOOS=wasip1", "GOARCH=wasm"},
		})

		wasmtime, err := exec.LookPath("wasmtime")
		if err != nil {
			t.Skip("wasmtime unavailable; wasip1/wasm build passed")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, wasmtime,
			"--dir="+modDir+"::/",
			"--env", "WASM_TEST_ENV=wasi-ok",
			wasiOut,
			"-mode=wasi", "-count=7", "-file=/fixture.txt", "pos1", "pos2",
		)
		cmd.Env = wasmtimeEnv()
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("wasmtime failed: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
		}
		want := "WASM-CLI-OK mode=wasi count=7 env=wasi-ok dyn=dyn-val unset=true file=hello-wasm-io args=[pos1 pos2] maps=2500"
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("wasmtime stdout = %q (stderr=%q), want %q", stdout.String(), stderr.String(), want)
		}
	})

	t.Run("js_wasm_node_cli", func(t *testing.T) {
		t.Parallel()
		jsOut := filepath.Join(t.TempDir(), "cli_js.wasm")
		llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: jsOut,
			Opt:    "-O2",
			Env:    []string{"GOOS=js", "GOARCH=wasm"},
		})

		nodePath, err := exec.LookPath("node")
		wasmExecNode := findGoWasmExecFile(t, "wasm_exec_node.js")
		if err != nil || wasmExecNode == "" {
			t.Skip("node or GOROOT wasm_exec_node.js unavailable; js/wasm build passed")
		}
		ctx, cancel := context.WithTimeout(context.Background(), wasmNodeExecTimeout())
		defer cancel()
		cmd := exec.CommandContext(ctx, nodePath, wasmExecNode, jsOut,
			"-mode=js", "-count=9", "-file="+fixturePath, "alpha", "beta",
		)
		cmd.Env = wasmNodeMinimalEnv("WASM_TEST_ENV=js-ok")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("node wasm_exec_node.js failed: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
		}
		want := "WASM-CLI-OK mode=js count=9 env=js-ok dyn=dyn-val unset=true file=hello-wasm-io args=[alpha beta] maps=2500"
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("node stdout = %q (stderr=%q), want %q", stdout.String(), stderr.String(), want)
		}
	})

	t.Run("js_wasm_syscall_js", func(t *testing.T) {
		t.Parallel()
		jsModDir := t.TempDir()
		writeTestFile(t, jsModDir, "go.mod", "module example.com/jsinterop\n\ngo 1.24\n")
		writeTestFile(t, jsModDir, "main.go", `package main

import (
	"fmt"
	"os"
	"syscall/js"
)

func main() {
	done := make(chan struct{})
	cb := js.FuncOf(func(this js.Value, args []js.Value) any {
		a := args[0].Int()
		b := args[1].Int()
		return fmt.Sprintf("SUM=%d ENV=%s ARGS=%v", a+b, os.Getenv("JS_PLAY_ENV"), os.Args)
	})
	finish := js.FuncOf(func(this js.Value, args []js.Value) any {
		close(done)
		return nil
	})
	js.Global().Set("llgoAdd", cb)
	js.Global().Set("llgoDone", finish)
	if ready := js.Global().Get("onGoReady"); ready.Type() == js.TypeFunction {
		ready.Invoke()
	}
	<-done
	cb.Release()
	finish.Release()
}
`)
		jsOut := filepath.Join(t.TempDir(), "interop_js.wasm")
		llgoBuild(t, buildOpts{
			Dir:    jsModDir,
			Output: jsOut,
			Opt:    "-O2",
			Env:    []string{"GOOS=js", "GOARCH=wasm"},
		})

		nodePath, err := exec.LookPath("node")
		wasmExec := findGoWasmExecFile(t, "wasm_exec.js")
		if err != nil || wasmExec == "" {
			t.Skip("node or GOROOT wasm_exec.js unavailable; js/wasm build passed")
		}
		harness := fmt.Sprintf(`const fs = require("fs");
require(%q);
const go = new Go();
go.argv = ["interop.wasm", "-play"];
go.env = { JS_PLAY_ENV: "play-ok" };
globalThis.onGoReady = () => {
  const syncRes = globalThis.llgoAdd(19, 23);
  setTimeout(() => {
    const asyncRes = globalThis.llgoAdd(100, 23);
    console.log("JS-SYNC:" + syncRes);
    console.log("JS-ASYNC:" + asyncRes);
    globalThis.llgoDone();
  }, 10);
};
const bytes = fs.readFileSync(process.argv[1]);
WebAssembly.instantiate(bytes, go.importObject).then(({ instance }) => {
  return go.run(instance);
}).catch((err) => {
  console.error(err);
  process.exit(1);
});`, wasmExec)

		ctx, cancel := context.WithTimeout(context.Background(), wasmNodeExecTimeout())
		defer cancel()
		cmd := exec.CommandContext(ctx, nodePath, "-e", harness, jsOut)
		cmd.Env = wasmNodeMinimalEnv()
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("node syscall/js harness failed: %v\nstdout=%q\nstderr=%q", err, stdout.String(), stderr.String())
		}
		out := stdout.String()
		wantSync := "JS-SYNC:SUM=42 ENV=play-ok ARGS=[interop.wasm -play]"
		wantAsync := "JS-ASYNC:SUM=123 ENV=play-ok ARGS=[interop.wasm -play]"
		if !strings.Contains(out, wantSync) || !strings.Contains(out, wantAsync) {
			t.Fatalf("syscall/js output = %q (stderr=%q), want %q and %q", out, stderr.String(), wantSync, wantAsync)
		}
	})
}

// TestE2E_WasmIxgoWasmCheck compiles and executes test/ixgo/wasmcheck (full
// reflect/reflectx/dyncall interpreter compatibility suite plus CLI args/env)
// on both wasip1/wasm (wasmtime) and js/wasm (Node.js wasm_exec_node.js).
func TestE2E_WasmIxgoWasmCheck(t *testing.T) {
	t.Parallel()

	_, canWasmObj := probeClangForTriple(t, "wasm32-unknown-wasip1")
	wasmLD, _ := exec.LookPath("wasm-ld")
	if !canWasmObj || wasmLD == "" {
		t.Skip("clang(wasm32) or wasm-ld unavailable")
	}

	testModDir := filepath.Join(resolvedRepoRoot, "test")

	for _, opt := range []string{"-O0", "-O2"} {
		opt := opt
		t.Run("wasip1_wasmtime_"+strings.TrimPrefix(opt, "-"), func(t *testing.T) {
			t.Parallel()
			outPath := filepath.Join(t.TempDir(), "wasmcheck_wasi_"+strings.TrimPrefix(opt, "-")+".wasm")
			llgoBuild(t, buildOpts{
				Dir:      testModDir,
				Output:   outPath,
				Opt:      opt,
				Jobs:     2,
				Env:      []string{"GOOS=wasip1", "GOARCH=wasm"},
				Patterns: []string{"./ixgo/wasmcheck"},
			})

			wasmtime, err := exec.LookPath("wasmtime")
			if err != nil {
				t.Skip("wasmtime unavailable; wasip1/wasm wasmcheck build passed")
			}
			runWasmtime := func(label string, extraArgs ...string) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				args := append([]string{"--env", "IXGO_WASMCHECK_ENV=wasi-ixgo"}, extraArgs...)
				args = append(args, outPath, "-mode=wasi", "argA", "argB")
				cmd := exec.CommandContext(ctx, wasmtime, args...)
				cmd.Env = wasmtimeEnv()
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				if err := cmd.Run(); err != nil {
					t.Fatalf("wasmtime ixgo wasmcheck (%s, %s) failed: %v (ctx=%v)\nstdout=%q\nstderr=%q",
						opt, label, err, ctx.Err(), stdout.String(), stderr.String())
				}
				combined := stdout.String() + "\n" + stderr.String()
				for _, want := range []string{
					"IXGO_WASM_CLI mode=wasi env=wasi-ixgo argc=4 args=[argA argB]",
					"direct-iface: embedded *P promoted value interface ok",
					"IXGO_WASM_ALL_OK",
				} {
					if !strings.Contains(combined, want) {
						t.Fatalf("wasmtime ixgo wasmcheck (%s, %s) missing %q in output:\n%s", opt, label, want, combined)
					}
				}
			}
			runWasmtime("default")
			if opt == "-O2" {
				runWasmtime("GOGC=1", "--env", "GOGC=1")
			}
		})
	}

	t.Run("js_wasm_node", func(t *testing.T) {
		t.Parallel()
		outPath := filepath.Join(t.TempDir(), "wasmcheck_js.wasm")
		llgoBuild(t, buildOpts{
			Dir:      testModDir,
			Output:   outPath,
			Opt:      "-O2",
			Jobs:     2,
			Env:      []string{"GOOS=js", "GOARCH=wasm"},
			Patterns: []string{"./ixgo/wasmcheck"},
		})

		nodePath, err := exec.LookPath("node")
		wasmExecNode := findGoWasmExecFile(t, "wasm_exec_node.js")
		if err != nil || wasmExecNode == "" {
			t.Skip("node or GOROOT wasm_exec_node.js unavailable; js/wasm wasmcheck build passed")
		}
		runNode := func(label string, extraEnv ...string) {
			ctx, cancel := context.WithTimeout(context.Background(), wasmNodeExecTimeout())
			defer cancel()
			cmd := exec.CommandContext(ctx, nodePath, wasmExecNode, outPath, "-mode=js", "argX", "argY")
			cmd.Env = wasmNodeMinimalEnv(append([]string{"IXGO_WASMCHECK_ENV=js-ixgo"}, extraEnv...)...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("node ixgo wasmcheck (%s) failed: %v\nstdout=%q\nstderr=%q", label, err, stdout.String(), stderr.String())
			}
			combined := stdout.String() + "\n" + stderr.String()
			for _, want := range []string{
				"IXGO_WASM_CLI mode=js env=js-ixgo argc=4 args=[argX argY]",
				"direct-iface: embedded *P promoted value interface ok",
				"IXGO_WASM_ALL_OK",
			} {
				if !strings.Contains(combined, want) {
					t.Fatalf("node ixgo wasmcheck (%s) missing %q in output:\n%s", label, want, combined)
				}
			}
		}
		runNode("default")
		runNode("GOGC=1", "GOGC=1")
	})
}
