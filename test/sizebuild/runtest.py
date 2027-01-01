#!/usr/bin/env python3
"""Size-build correctness and regression harness for LLGo."""

import argparse
import json
import os
import pathlib
import platform
import re
import shutil
import signal
import subprocess
import tempfile


ROOT = pathlib.Path(__file__).resolve().parents[2]
BENCH_ROOT = ROOT / "benchmark"

BINARY_SIZE_CASES = (
    ("println", "Hello, world"),
    ("println-scalars", "-17 42 true lab"),
    ("println-fields", "17 true false lab"),
    ("fmtprintf", "Hello, world"),
    ("fmtprintf-scalars", "-17 42 true lab 1.25 (2+3i)"),
    ("fmtprintf-struct", "{17 [true false] lab}"),
    ("fmtprintln-struct", "{17 [true false] lab}"),
    ("fmtprintf-dynamic-format", "42.12"),
    ("fmtprintf-dynamic-type", "42.125"),
)


def command(args, env, timeout=300, *, stdout_only=False, cwd=ROOT):
    try:
        result = subprocess.run(args, cwd=cwd, env=env, capture_output=True,
                                text=True, timeout=timeout)
    except subprocess.TimeoutExpired as error:
        # TimeoutExpired may hold bytes even with text=True, or None when the
        # process did not write to a stream before the deadline.
        output = "".join(part.decode(errors="replace") if isinstance(part, bytes)
                         else part or "" for part in (error.stdout, error.stderr))
        raise RuntimeError(f"{args!r} timed out after {timeout}s\n{output}") from error
    if result.returncode:
        raise RuntimeError(f"{args!r} failed ({result.returncode})\n"
                           f"{result.stdout}{result.stderr}")
    return result.stdout if stdout_only else result.stdout + result.stderr


def controlled_environment(source):
    env = dict(source, LLGO_ROOT=str(ROOT), LLGO_BUILD_CACHE="1")
    # Ambient compiler/linker flags can perturb size-build qualification.
    for name in ("LLGO_LTO_PLUGIN", "LLGO_PLAN9ASM_PKGS", "CCFLAGS", "CFLAGS", "LDFLAGS", "EMCC_CFLAGS"):
        env.pop(name, None)
    return env


def parse_size_report(output):
    report = json.loads(output)
    if report.get("version") != 1:
        raise RuntimeError(f"unexpected size report version: {report!r}")
    if report.get("file_size", 0) <= 0:
        raise RuntimeError(f"non-positive file_size in size report: {report!r}")
    total = report.get("total") or {}
    if total.get("code", 0) <= 0:
        raise RuntimeError(f"non-positive total.code in size report: {report!r}")
    if not report.get("artifacts"):
        raise RuntimeError(f"missing artifacts in size report: {report!r}")
    return report


def write_module(directory, module_name, files):
    directory.mkdir(parents=True, exist_ok=True)
    (directory / "go.mod").write_text(f"module {module_name}\n\ngo 1.24\n", encoding="utf-8")
    for rel_path, content in files.items():
        path = directory / rel_path
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
    return directory


def build_size_artifact(llgo, env, cache_dir, out_path, package, *,
                        cwd=BENCH_ROOT, target=None, opt="-Oz", lto=None,
                        force=False, size_json=False, extra_flags=()):
    args = [str(llgo), "build", f"-cache-dir={cache_dir}", opt, "-debug-artifact=none"]
    if target:
        args.append(f"-target={target}")
    if lto and lto != "off":
        args.append(f"-lto={lto}")
    if force:
        args.append("-a")
    if size_json:
        args.extend(["-size", "-size-format=json"])
    args.extend(extra_flags)
    args.extend(["-o", str(out_path), package])
    out = command(args, env, cwd=cwd, stdout_only=size_json)
    return parse_size_report(out) if size_json else out


def native_stdout_pipe_probe(artifact, env):
    if os.name != "posix":
        return
    rfd, wfd = os.pipe()
    with os.fdopen(rfd, "rb") as reader, os.fdopen(wfd, "wb") as writer:
        os.set_blocking(wfd, False)
        filled = 0
        for block in (b"x" * 4096, b"x"):
            try:
                while True:
                    filled += os.write(wfd, block)
            except BlockingIOError:
                pass
        with subprocess.Popen([str(artifact)], env=env, stdout=writer, stderr=subprocess.PIPE) as process:
            writer.close()
            try:
                process.wait(timeout=0.2)
            except subprocess.TimeoutExpired:
                pass
            else:
                raise RuntimeError("literal stdout returned while a nonblocking pipe was full")
            reader.read(filled)
            try:
                _, stderr = process.communicate(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                raise
        if process.returncode or reader.read() != b"literal %\n" or stderr != b"stdout count ok\n":
            raise RuntimeError("literal stdout did not resume after draining the pipe")
    rfd, wfd = os.pipe()
    os.close(rfd)
    with os.fdopen(wfd, "wb") as writer:
        result = subprocess.run([str(artifact)], env=env, stdout=writer, stderr=subprocess.PIPE, timeout=10)
    if result.returncode != -signal.SIGPIPE:
        raise RuntimeError(f"literal stdout did not preserve SIGPIPE: {result}")


def write_codec_module(directory):
    return write_module(directory / "codec-probe", "sizebuild.probe.codec", {
        "main.go": """package main

import (
\t"bytes"
\t"encoding/binary"
\t"encoding/json"
\t"fmt"
)

type Header struct {
\tMagic uint32
\tFlags uint16
\tCount uint16
}

type Payload struct {
\tName   string `json:"name"`
\tValues []int  `json:"values"`
\tActive bool   `json:"active"`
}

func main() {
\tvar buf bytes.Buffer
\th := Header{Magic: 0x11223344, Flags: 0x0506, Count: 7}
\tif err := binary.Write(&buf, binary.LittleEndian, h); err != nil {
\t\tpanic(err)
\t}
\tvar out Header
\tif err := binary.Read(&buf, binary.LittleEndian, &out); err != nil {
\t\tpanic(err)
\t}
\tif out != h {
\t\tpanic("binary roundtrip mismatch")
\t}
\tvar fixed [8]byte
\tif _, err := binary.Encode(fixed[:], binary.BigEndian, h); err != nil {
\t\tpanic(err)
\t}
\tvar decoded Header
\tif _, err := binary.Decode(fixed[:], binary.BigEndian, &decoded); err != nil {
\t\tpanic(err)
\t}
\tif decoded != h {
\t\tpanic("binary encode/decode mismatch")
\t}
\tp := Payload{Name: "sizebuild", Values: []int{3, 5, 8}, Active: true}
\traw, err := json.Marshal(p)
\tif err != nil {
\t\tpanic(err)
\t}
\tvar round Payload
\tif err := json.Unmarshal(raw, &round); err != nil {
\t\tpanic(err)
\t}
\tfmt.Printf("%x %s %s %v %t\\n", out.Magic, string(raw), round.Name, round.Values, round.Active)
}
""",
    })


def write_env_module(directory):
    return write_module(directory / "env-probe", "sizebuild.probe.env", {
        "main.go": """package main

import (
\t"fmt"
\t"os"
)

func main() {
\tv, ok := os.LookupEnv("LLGO_SIZEBUILD_ENV")
\tif !ok || v != "old=value" {
\t\tpanic("initial env mismatch: " + v)
\t}
\tif err := os.Setenv("LLGO_SIZEBUILD_ENV", "updated"); err != nil {
\t\tpanic(err)
\t}
\tif got := os.Getenv("LLGO_SIZEBUILD_ENV"); got != "updated" {
\t\tpanic("updated env mismatch: " + got)
\t}
\tif err := os.Unsetenv("LLGO_SIZEBUILD_ENV"); err != nil {
\t\tpanic(err)
\t}
\tif _, exists := os.LookupEnv("LLGO_SIZEBUILD_ENV"); exists {
\t\tpanic("unset env still present")
\t}
\tfmt.Println("env probe ok")
}
""",
    })


def write_cache_switch_module(directory):
    return write_module(directory / "cache-switch", "sizebuild.probe.cache", {
        "helper/helper.go": """package helper

//go:noinline
func Fail() {
\tpanic("sizebuild cache sentinel")
}

//go:noinline
func PureText() string {
\treturn "zero\\x00 \\u4e16\\u754c"
}
""",
        "pure/main.go": """package main

import "sizebuild.probe.cache/helper"

func main() {
\tvar minInt64 int64 = -1 << 63
\tvar maxUint64 uint64 = ^uint64(0)
\tprintln(helper.PureText(), 42, false, minInt64, maxUint64)
}
""",
        "panicking/main.go": """package main

import "sizebuild.probe.cache/helper"

func main() {
\thelper.Fail()
}
""",
    })


def run_native_suite(llgo, directory, cache_dir, env):
    suffix = ".exe" if os.name == "nt" else ""
    native_dir = directory / "native"
    native_dir.mkdir()

    # 1. Verify benchmark/binary_size matrix under -Oz, -Os, -lto=thin, -lto=full.
    for sample, expected in BINARY_SIZE_CASES:
        out_bin = native_dir / f"{sample}-oz{suffix}"
        report = build_size_artifact(
            llgo, env, cache_dir, out_bin, f"./binary_size/{sample}",
            opt="-Oz", size_json=True,
        )
        actual = command([str(out_bin)], env, timeout=90)
        if actual.strip() != expected:
            raise RuntimeError(f"native {sample} (-Oz): expected {expected!r}, got {actual!r}")
        print(f"native -Oz {sample}: {report['file_size']} B (code={report['total']['code']} B) passed", flush=True)

    # 2. Verify -O0 vs -Oz -lto=full size reduction and ThinLTO/Full LTO parity.
    fmt_o0 = native_dir / f"fmtprintf-o0{suffix}"
    o0_report = build_size_artifact(
        llgo, env, cache_dir, fmt_o0, "./binary_size/fmtprintf",
        opt="-O0", size_json=True,
    )
    for opt, lto in (("-Os", "off"), ("-Oz", "thin"), ("-Oz", "full")):
        out_bin = native_dir / f"fmtprintf-{opt[1:]}-{lto}{suffix}"
        report = build_size_artifact(
            llgo, env, cache_dir, out_bin, "./binary_size/fmtprintf",
            opt=opt, lto=lto, size_json=True,
        )
        actual = command([str(out_bin)], env, timeout=90)
        if actual.strip() != "Hello, world":
            raise RuntimeError(f"native fmtprintf ({opt} -lto={lto}): got {actual!r}")
        if opt == "-Oz" and lto == "full" and report["total"]["code"] > o0_report["total"]["code"]:
            raise RuntimeError(
                f"native fmtprintf -Oz -lto=full code ({report['total']['code']} B) "
                f"exceeded -O0 ({o0_report['total']['code']} B)"
            )
        print(f"native {opt} -lto={lto} fmtprintf: {report['file_size']} B (code={report['total']['code']} B) passed", flush=True)

    # 3. Cold (-a) vs warm (cached) parity on println.
    for cold in (True, False):
        out_bin = native_dir / f"println-{'cold' if cold else 'warm'}{suffix}"
        build_size_artifact(
            llgo, env, cache_dir, out_bin, "./binary_size/println",
            opt="-Oz", lto="thin", force=cold,
        )
        if command([str(out_bin)], env, timeout=90).strip() != "Hello, world":
            raise RuntimeError(f"native println ({'cold' if cold else 'warm'}) mismatch")
    print("native cold/warm cache parity passed", flush=True)

    # 4. text/template with -Oz -lto=full.
    tmpl_bin = native_dir / f"texttemplate{suffix}"
    build_size_artifact(
        llgo, env, cache_dir, tmpl_bin, "./binary_size/texttemplate",
        opt="-Oz", lto="full",
    )
    tmpl_actual = command([str(tmpl_bin)], env, timeout=90).strip()
    if tmpl_actual != "Names: Gamora, Groot, Nebula, Rocket, Star-Lord":
        raise RuntimeError(f"native texttemplate mismatch: {tmpl_actual!r}")
    print("native -Oz -lto=full texttemplate passed", flush=True)

    # 5. Codec parity (encoding/binary + encoding/json) compared against `go run`.
    codec_dir = write_codec_module(native_dir)
    expected_codec = command(["go", "run", "."], env, cwd=codec_dir).strip()
    codec_bin = native_dir / f"codec{suffix}"
    build_size_artifact(
        llgo, env, cache_dir, codec_bin, ".",
        cwd=codec_dir, opt="-Oz", lto="full",
    )
    actual_codec = command([str(codec_bin)], env, timeout=90).strip()
    if actual_codec != expected_codec:
        raise RuntimeError(f"native codec mismatch: expected {expected_codec!r}, got {actual_codec!r}")
    print("native -Oz -lto=full codec parity passed", flush=True)

    # 6. Environment read/write/unset parity.
    env_dir = write_env_module(native_dir)
    env_bin = native_dir / f"env{suffix}"
    build_size_artifact(
        llgo, env, cache_dir, env_bin, ".",
        cwd=env_dir, opt="-Oz", lto="full",
    )
    env_actual = command([str(env_bin)], dict(env, LLGO_SIZEBUILD_ENV="old=value"), timeout=90).strip()
    if env_actual != "env probe ok":
        raise RuntimeError(f"native env probe mismatch: {env_actual!r}")
    print("native -Oz -lto=full environment probe passed", flush=True)

    # 7. Stdout pipe & SIGPIPE parity (POSIX).
    pipe_dir = write_module(native_dir / "pipe-probe", "sizebuild.probe.pipe", {
        "main.go": """package main

import (
\t"fmt"
\t"os"
)

func main() {
\tn, err := fmt.Printf("literal %%\\n")
\tif err != nil || n != 10 {
\t\tpanic("unexpected stdout write")
\t}
\tfmt.Fprintln(os.Stderr, "stdout count ok")
}
""",
    })
    pipe_bin = native_dir / f"pipe{suffix}"
    build_size_artifact(
        llgo, env, cache_dir, pipe_bin, ".",
        cwd=pipe_dir, opt="-Oz", lto="full",
    )
    native_stdout_pipe_probe(pipe_bin, env)
    print("native -Oz -lto=full stdout pipe and SIGPIPE probe passed", flush=True)

    # 8. Shared helper cache switching (pure -> panicking -> pure).
    switch_dir = write_cache_switch_module(native_dir)
    for sub in ("pure", "panicking", "pure"):
        out_bin = native_dir / f"switch-{sub}{suffix}"
        build_size_artifact(
            llgo, env, cache_dir, out_bin, f"./{sub}",
            cwd=switch_dir, opt="-Oz",
        )
        res = subprocess.run([str(out_bin)], cwd=switch_dir, env=env, capture_output=True, timeout=60)
        if sub == "pure":
            want = "zero\x00 \u4e16\u754c 42 false -9223372036854775808 18446744073709551615\n".encode()
            if res.returncode or res.stdout or res.stderr != want:
                raise RuntimeError(f"native cache-switch pure mismatch: {res}")
        else:
            if (res.returncode == 0 or b"sizebuild cache sentinel" not in res.stderr
                    or b"helper.Fail" not in res.stderr):
                raise RuntimeError(f"native cache-switch panic lost location: {res}")
    print("native cache-switching and stderr/panic semantics passed", flush=True)

    # 9. Single-goroutine and multi-goroutine panic tracebacks under -Oz -lto=full.
    native_runtime_guards_probe(llgo, native_dir, cache_dir, env)


def native_runtime_guards_probe(llgo, directory, cache_dir, env):
    suffix = ".exe" if os.name == "nt" else ""
    single_dir = write_module(directory / "single-g", "sizebuild.probe.single", {
        "main.go": """package main

import (
\t"fmt"
\t"runtime"
)

//go:noinline
func inner(n int) {
\tif n > 0 {
\t\tinner(n - 1)
\t\treturn
\t}
\tvar pcs [32]uintptr
\tframes := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs[:])])
\tfound := false
\tfor {
\t\tf, more := frames.Next()
\t\tif f.Function == "main.inner" && f.Line > 0 {
\t\t\tfound = true
\t\t}
\t\tif !more {
\t\t\tbreak
\t\t}
\t}
\tif !found {
\t\tpanic("missing CallersFrames symbol")
\t}
\tfmt.Printf("single-ok\\n")
\tpanic("single-boom")
}

func main() { inner(3) }
""",
    })
    single_bin = directory / f"single-g-bin{suffix}"
    build_size_artifact(
        llgo, env, cache_dir, single_bin, ".",
        cwd=single_dir, opt="-Oz",
    )
    single_res = subprocess.run(
        [str(single_bin)], cwd=single_dir, env=dict(env, GOTRACEBACK="all"),
        capture_output=True, text=True, timeout=60,
    )
    if single_res.returncode == 0 or "single-ok" not in single_res.stdout:
        raise RuntimeError(f"native single-goroutine probe output mismatch: {single_res}")
    if "panic: single-boom" not in single_res.stderr or "main.inner(" not in single_res.stderr:
        raise RuntimeError(f"native single-goroutine panic traceback missing frames:\n{single_res.stderr}")

    multi_dir = write_module(directory / "multi-g", "sizebuild.probe.multi", {
        "main.go": """package main

import "fmt"

func worker(ready, release chan struct{}) {
\tclose(ready)
\t<-release
}

func main() {
\tready := make(chan struct{})
\trelease := make(chan struct{})
\tgo worker(ready, release)
\t<-ready
\tfmt.Printf("multi-ok\\n")
\tpanic("multi-boom")
}
""",
    })
    multi_bin = directory / f"multi-g-bin{suffix}"
    build_size_artifact(
        llgo, env, cache_dir, multi_bin, ".",
        cwd=multi_dir, opt="-Oz",
    )
    multi_res = subprocess.run(
        [str(multi_bin)], cwd=multi_dir, env=dict(env, GOTRACEBACK="all"),
        capture_output=True, text=True, timeout=60,
    )
    if multi_res.returncode == 0 or "multi-ok" not in multi_res.stdout:
        raise RuntimeError(f"native multi-goroutine probe output mismatch: {multi_res}")
    for expected in ("panic: multi-boom", "main.main(", "main.go:"):
        if expected not in multi_res.stderr:
            raise RuntimeError(f"native multi-goroutine traceback missing {expected!r}:\n{multi_res.stderr}")

    # Also verify goroutine + panic/recover execution under -Oz -lto=full.
    lto_recover_dir = write_module(directory / "lto-recover", "sizebuild.probe.ltorecover", {
        "main.go": """package main

import "fmt"

func main() {
\tch := make(chan string, 1)
\tgo func() {
\t\tdefer func() {
\t\t\tif r := recover(); r != nil {
\t\t\t\tch <- fmt.Sprint(r)
\t\t\t}
\t\t}()
\t\tpanic("lto-recovered")
\t}()
\tfmt.Println(<-ch)
}
""",
    })
    lto_recover_bin = directory / f"lto-recover-bin{suffix}"
    build_size_artifact(
        llgo, env, cache_dir, lto_recover_bin, ".",
        cwd=lto_recover_dir, opt="-Oz", lto="full",
    )
    if command([str(lto_recover_bin)], env, timeout=60).strip() != "lto-recovered":
        raise RuntimeError("native -Oz -lto=full goroutine panic/recover mismatch")
    print("native -Oz runtime traceback and -lto=full goroutine recover guards passed", flush=True)


def detect_wasi_runner(env):
    if env.get("WASMTIME"):
        if shutil.which(env["WASMTIME"]):
            return ("wasmtime", [env["WASMTIME"], "run"])
        raise RuntimeError(f"WASMTIME runner not found: {env['WASMTIME']}")
    wasmtime = shutil.which("wasmtime", path=env.get("PATH"))
    if wasmtime:
        return ("wasmtime", [wasmtime, "run"])
    wasmer = env.get("WASMER") or shutil.which("wasmer", path=env.get("PATH"))
    if wasmer and shutil.which(wasmer, path=env.get("PATH")):
        help_res = subprocess.run([wasmer, "run", "--help"], capture_output=True, text=True)
        flags = ["run"]
        if "--enable-exceptions" in help_res.stdout:
            flags.extend(["--enable-exceptions", "--enable-simd", "--stack-size=1048576"])
        return ("wasmer", [wasmer, *flags])
    return (None, None)


def wasi_env_args(engine, key_val):
    if engine == "wasmtime":
        return ["--env", key_val]
    return [f"--env={key_val}"]


def probe_wasi_full_lto(llgo, directory, cache_dir, env):
    probe_wasm = directory / "full-lto-probe.wasm"
    args = [
        str(llgo), "build", f"-cache-dir={cache_dir}", "-target=wasi",
        "-Oz", "-lto=full", "-debug-artifact=none",
        "-o", str(probe_wasm), "./binary_size/println",
    ]
    res = subprocess.run(args, cwd=BENCH_ROOT, env=env, capture_output=True, text=True, timeout=180)
    if res.returncode == 0:
        return True
    combined = res.stdout + res.stderr
    # Homebrew can ship lld@23 (e.g. 23.1.4) linked against a newer libLLVM.23.1.dylib
    # (e.g. 23.1.7), causing wasm-ld SIGBUS inside llvm::lto::LTO::runRegularLTO.
    if (platform.system() == "Darwin"
            and "wasm-ld failed: signal: bus error" in combined
            and "/opt/homebrew/Cellar/lld/" in combined):
        print("WASI notice: skipping -lto=full due to host Homebrew lld/libLLVM ABI mismatch (wasm-ld SIGBUS)",
              flush=True)
        return False
    raise RuntimeError(f"WASI -lto=full probe failed:\n{combined}")


def run_wasi_suite(llgo, directory, cache_dir, env):
    engine, runner = detect_wasi_runner(env)
    if runner is None:
        raise RuntimeError("No WASI runner found (install wasmtime or wasmer, or set WASMTIME/WASMER)")
    env = dict(env, RUST_LOG="off")
    wasi_dir = directory / "wasi"
    wasi_dir.mkdir()

    # 1. Verify benchmark/binary_size matrix under -Oz with Wasm JSON size report.
    for sample, expected in BINARY_SIZE_CASES:
        module = wasi_dir / f"{sample}-oz.wasm"
        report = build_size_artifact(
            llgo, env, cache_dir, module, f"./binary_size/{sample}",
            target="wasi", opt="-Oz", size_json=True,
        )
        if report.get("format") != "wasm" or not report.get("wasm", {}).get("sections"):
            raise RuntimeError(f"wasi {sample}: unexpected wasm size report {report!r}")
        if sample == "println" and report["file_size"] >= 16384:
            raise RuntimeError(f"wasi println -Oz too large: {report['file_size']} B")
        actual = command([*runner, str(module)], env, timeout=90)
        if actual.strip() != expected:
            raise RuntimeError(f"wasi {sample} (-Oz): expected {expected!r}, got {actual!r}")
        print(f"wasi -Oz {sample}: {report['file_size']} B (code={report['total']['code']} B) passed", flush=True)

    # 2. Verify -Os, -Oz -lto=thin, and (when host wasm-ld supports it) -Oz -lto=full.
    lto_modes = [("-Os", "off"), ("-Oz", "thin")]
    if probe_wasi_full_lto(llgo, wasi_dir, cache_dir, env):
        lto_modes.append(("-Oz", "full"))
    for opt, lto in lto_modes:
        for sample in ("println", "fmtprintf"):
            module = wasi_dir / f"{sample}-{opt[1:]}-{lto}.wasm"
            report = build_size_artifact(
                llgo, env, cache_dir, module, f"./binary_size/{sample}",
                target="wasi", opt=opt, lto=lto, size_json=True,
            )
            actual = command([*runner, str(module)], env, timeout=90)
            if actual.strip() != "Hello, world":
                raise RuntimeError(f"wasi {sample} ({opt} -lto={lto}): got {actual!r}")
            print(f"wasi {opt} -lto={lto} {sample}: {report['file_size']} B passed", flush=True)

    # 3. Cold (-a) vs warm (cached) build parity on WASI.
    for cold in (True, False):
        module = wasi_dir / f"println-{'cold' if cold else 'warm'}.wasm"
        build_size_artifact(
            llgo, env, cache_dir, module, "./binary_size/println",
            target="wasi", opt="-Oz", lto="thin", force=cold,
        )
        if command([*runner, str(module)], env, timeout=90).strip() != "Hello, world":
            raise RuntimeError(f"wasi println ({'cold' if cold else 'warm'}) mismatch")
    print("wasi cold/warm cache parity passed", flush=True)

    # 4. WASI codec parity (encoding/binary + encoding/json) vs `go run`.
    codec_dir = write_codec_module(wasi_dir)
    expected_codec = command(["go", "run", "."], env, cwd=codec_dir).strip()
    codec_wasm = wasi_dir / "codec.wasm"
    build_size_artifact(
        llgo, env, cache_dir, codec_wasm, ".",
        cwd=codec_dir, target="wasi", opt="-Oz",
    )
    actual_codec = command([*runner, str(codec_wasm)], env, timeout=90).strip()
    if actual_codec != expected_codec:
        raise RuntimeError(f"wasi codec mismatch: expected {expected_codec!r}, got {actual_codec!r}")
    print("wasi -Oz codec parity passed", flush=True)

    # 5. WASI environment lookup & mutation parity.
    env_dir = write_env_module(wasi_dir)
    env_wasm = wasi_dir / "env.wasm"
    build_size_artifact(
        llgo, env, cache_dir, env_wasm, ".",
        cwd=env_dir, target="wasi", opt="-Oz",
    )
    env_actual = command(
        [*runner, *wasi_env_args(engine, "LLGO_SIZEBUILD_ENV=old=value"), str(env_wasm)],
        env, timeout=90,
    ).strip()
    if env_actual != "env probe ok":
        raise RuntimeError(f"wasi env probe mismatch: {env_actual!r}")
    print("wasi -Oz environment probe passed", flush=True)

    # 6. WASI shared-helper cache switching (pure stderr/Unicode/int limits vs panic).
    switch_dir = write_cache_switch_module(wasi_dir)
    for sub in ("pure", "panicking", "pure"):
        module = wasi_dir / f"switch-{sub}.wasm"
        build_size_artifact(
            llgo, env, cache_dir, module, f"./{sub}",
            cwd=switch_dir, target="wasi", opt="-Oz",
        )
        res = subprocess.run([*runner, str(module)], cwd=switch_dir, env=env, capture_output=True, timeout=90)
        if sub == "pure":
            want = "zero\x00 \u4e16\u754c 42 false -9223372036854775808 18446744073709551615\n".encode()
            if res.returncode or res.stdout or res.stderr != want:
                raise RuntimeError(f"wasi cache-switch pure mismatch: {res}")
        else:
            if res.returncode == 0 or b"sizebuild cache sentinel" not in res.stderr:
                raise RuntimeError(f"wasi cache-switch panic lost sentinel: {res}")
    print("wasi cache-switching and stderr/panic semantics passed", flush=True)

    # 7. WASI reflect-method-value regression fixture.
    reflect_wasm = wasi_dir / "reflect-method-value.wasm"
    build_size_artifact(
        llgo, env, cache_dir, reflect_wasm, "./wasm/reflect-method-value",
        cwd=ROOT / "test", target="wasi", opt="-Oz",
    )
    reflect_actual = command([*runner, str(reflect_wasm)], env, timeout=90).strip()
    if reflect_actual != "wasm reflect method values: 42 42 42 42 42":
        raise RuntimeError(f"wasi reflect-method-value mismatch: {reflect_actual!r}")
    print("wasi reflect-method-value passed", flush=True)


def run_emscripten_suite(llgo, directory, cache_dir, env):
    em_dir = directory / "emscripten"
    em_dir.mkdir()
    for target in ("emscripten", "emscripten-memory64"):
        for sample in ("println", "fmtprintf", "fmtprintf-struct"):
            artifact = em_dir / f"{target}-{sample}.wasm"
            report = build_size_artifact(
                llgo, env, cache_dir, artifact, f"./binary_size/{sample}",
                target=target, opt="-Oz", size_json=True,
            )
            if artifact.read_bytes()[:4] != b"\x00asm":
                raise RuntimeError(f"{target} {sample}: output is not a valid Wasm module")
            if report.get("format") != "wasm":
                raise RuntimeError(f"{target} {sample}: unexpected size report format {report!r}")
            print(f"{target} -Oz {sample}: {report['file_size']} B passed", flush=True)


def run_embedded_suite(llgo, directory, cache_dir, env, target_name, extra_go_roots=()):
    emb_dir = directory / target_name
    emb_dir.mkdir()
    for sample, expected in (
        ("println", "Hello, world\n"),
        ("println-fields", "17 true false lab\n"),
        ("fmtprintf", "Hello, world\n"),
        ("fmtprintf-struct", "{17 [true false] lab}\n"),
    ):
        output = emb_dir / f"{sample}.elf"
        report = build_size_artifact(
            llgo, env, cache_dir, output, f"./binary_size/{sample}",
            target=target_name, opt="-Oz", size_json=True,
        )
        if output.read_bytes()[:4] != b"\x7fELF":
            raise RuntimeError(f"{target_name} {sample}: output is not an ELF image")
        if target_name == "cortex-m-mps2" and shutil.which("qemu-system-arm", path=env.get("PATH")):
            actual = command(
                ["qemu-system-arm", "-machine", "mps2-an385", "-semihosting",
                 "-nographic", "-kernel", str(output)],
                env, timeout=120,
            )
            if actual != expected:
                raise RuntimeError(f"{target_name} {sample}: expected {expected!r}, got {actual!r}")
        print(f"{target_name} -Oz {sample}: {report['file_size']} B passed", flush=True)

    for goroot in extra_go_roots:
        sample_dir = write_module(emb_dir / f"goroot-{goroot.name}", "sizebuild.probe.emb", {
            "main.go": (BENCH_ROOT / "binary_size/fmtprintf/main.go").read_text(encoding="utf-8"),
        })
        go_env = dict(env, GOROOT=str(goroot), GOTOOLCHAIN="local", GOWORK="off",
                      PATH=os.pathsep.join((str(goroot / "bin"), env["PATH"])))
        out = emb_dir / f"fmtprintf-{goroot.name}.elf"
        build_size_artifact(llgo, go_env, cache_dir, out, ".", cwd=sample_dir, target=target_name, opt="-Oz")
        if out.read_bytes()[:4] != b"\x7fELF":
            raise RuntimeError(f"{target_name} ({goroot}): output is not an ELF image")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--target",
        choices=("auto", "native", "wasi", "emscripten", "cortex-m-mps2", "esp32c3", "all"),
        default="auto",
        help="size-build target lane (default: auto = native + wasi when runner is installed)",
    )
    parser.add_argument("--llgo", type=pathlib.Path, help="use an existing LLGo executable")
    parser.add_argument("--cache-dir", type=pathlib.Path, help="persistent LLGo cache directory")
    parser.add_argument("--browser", action="store_true", help="reserved for browser Emscripten verification")
    parser.add_argument("--esp32c3-go-root", type=pathlib.Path, action="append", default=[],
                        help="also build fmtprintf for esp32c3 against this Go standard library")
    args = parser.parse_args()
    env = controlled_environment(os.environ)

    with tempfile.TemporaryDirectory(prefix="llgo-size-build-") as tmp_root:
        directory = pathlib.Path(tmp_root)
        cache_dir = args.cache_dir.resolve() if args.cache_dir else (directory / "cache")
        cache_dir.mkdir(parents=True, exist_ok=True)
        suffix = ".exe" if os.name == "nt" else ""
        llgo = args.llgo
        if llgo is None:
            llgo = directory / f"llgo{suffix}"
            command(["go", "build", "-o", str(llgo), "./cmd/llgo"], env)
        else:
            llgo = llgo.resolve(strict=True)

        if args.target == "auto":
            targets = ["native"]
            if detect_wasi_runner(env)[1] is not None:
                targets.append("wasi")
        elif args.target == "all":
            targets = ["native", "wasi", "emscripten", "cortex-m-mps2", "esp32c3"]
        else:
            targets = [args.target]

        for target in targets:
            if target == "native":
                run_native_suite(llgo, directory, cache_dir, env)
            elif target == "wasi":
                run_wasi_suite(llgo, directory, cache_dir, env)
            elif target == "emscripten":
                run_emscripten_suite(llgo, directory, cache_dir, env)
            elif target == "cortex-m-mps2":
                run_embedded_suite(llgo, directory, cache_dir, env, "cortex-m-mps2")
            elif target == "esp32c3":
                run_embedded_suite(llgo, directory, cache_dir, env, "esp32c3", args.esp32c3_go_root)


if __name__ == "__main__":
    main()
