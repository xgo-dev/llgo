package dag

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/internal/coro"
	"github.com/xgo-dev/llgo/internal/lir"
	"github.com/xgo-dev/llgo/internal/runtime/gc"
	"github.com/xgo-dev/llgo/target"
)

func TestRecordAndReplayActions(t *testing.T) {
	dir := t.TempDir()
	writeUnitFile(t, dir, "go.mod", "module example.com/rec\n\ngo 1.24\n")
	writeUnitFile(t, dir, "dep/lib.go", "package dep\nfunc Twice(x int) int { return x+x }\n")
	writeUnitFile(t, dir, "main.go", "package main\nimport \"example.com/rec/dep\"\nfunc main(){println(dep.Twice(21))}\n")
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := build.Config{Dir: dir, Target: spec, OptLevel: build.OptO2}
	be := &stubUnitBackend{onCompile: func(cgu *lir.CGU, o backend.Options) (*backend.CompileOutput, error) {
		if !o.EmitIR || o.EmitObject || o.EmitBitcode || o.OptLevel != toBackendOptLevel(cfg.OptLevel) {
			return nil, errors.New("unexpected backend options")
		}
		raw, err := lir.EncodeCGU(cgu)
		return &backend.CompileOutput{IR: string(raw)}, err
	}}
	var log bytes.Buffer
	trace := &ActionTrace{WorkDir: t.TempDir(), Log: &log}
	d, err := NewDriver(DriverConfig{Backend: be, CacheDir: filepath.Join(t.TempDir(), "cache"), ActionTrace: trace})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	expected, _, err := d.InspectPackages(t.Context(), cfg, false, ".")
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(trace.WorkDir, "*.json"))
	if err != nil || len(files) != 5 || strings.Count(log.String(), " -replay ") != len(files) {
		t.Fatalf("unexpected captures %v, %v\n%s", files, err, log.String())
	}
	for _, path := range files {
		t.Run(filepath.Base(path), func(t *testing.T) {
			checkReplay(t, path, trace, be, expected)
		})
	}
	// With -x alone the same actions must only be logged, even on a
	// cold cache. No directory is created for replay.
	log.Reset()
	verbose, err := NewDriver(DriverConfig{Backend: be, CacheDir: filepath.Join(t.TempDir(), "cache"), ActionTrace: &ActionTrace{Log: &log}})
	if err != nil {
		t.Fatal(err)
	}
	defer verbose.Close()
	if _, _, err := verbose.InspectPackages(t.Context(), cfg, false, "."); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{"compile main", "analyze main", "codegen main", "emit "} {
		if !strings.Contains(log.String(), msg) || strings.Contains(log.String(), "-replay") {
			t.Fatalf("unexpected action log %q", log.String())
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Replay(ctx, nil, nil, "missing", "", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("replay after cancellation: %v", err)
	}
}

func checkReplay(t *testing.T, path string, trace *ActionTrace, be backend.Backend, expected map[string]*PackageArtifact) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "result")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	factory := func(backend.ActionConfig) (backend.Backend, error) {
		if m.Action != "llvm" {
			t.Fatalf("unexpected backend probe for %s", m.Action)
		}
		return be, nil
	}
	replay := func(wantErr string) {
		t.Helper()
		err := Replay(t.Context(), nil, factory, path, "", out)
		if wantErr == "" && err != nil || wantErr != "" && (err == nil || !strings.Contains(err.Error(), wantErr)) {
			t.Fatalf("replay %s: %v, expected %q", path, err, wantErr)
		}
	}
	replay("")
	got, err := os.ReadFile(out)
	if err != nil || len(got) == 0 {
		t.Fatalf("replay %s: %d bytes, %v", path, len(got), err)
	}
	if m.Action == "llvm" && string(got) != expected[m.Package].IR {
		t.Fatalf("different LIR after replay of %s", m.Package)
	}
	if err := Replay(t.Context(), nil, factory, path, "wrong", out); err == nil || !strings.Contains(err.Error(), "expected -emit=") {
		t.Fatalf("wrong output kind: %v", err)
	}
	replace := func(m manifest) {
		t.Helper()
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Substitution of a different valid blob passes the digest check.
	// Replay must also validate the type and identity of its inputs.
	wrong := m
	wrong.Package = "other"
	replace(wrong)
	replay("replay:")
	if m.Action == "llvm" && m.Package == "main" {
		replace(m)
		if err := Replay(t.Context(), nil, nil, path, "", out); err == nil || !strings.Contains(err.Error(), "missing backend") {
			t.Fatalf("replay without a backend: %v", err)
		}
		noToolchain := errors.New("toolchain unavailable")
		fail := func(backend.ActionConfig) (backend.Backend, error) { return nil, noToolchain }
		if err := Replay(t.Context(), nil, fail, path, "", out); !errors.Is(err, noToolchain) {
			t.Fatalf("lost backend failure: %v", err)
		}
		wrong = m
		wrong.GoIR = m.Facts
		replace(wrong)
		replay("goir")
		wrong = m
		wrong.Facts = ""
		replace(wrong)
		replay("invalid artifact ID")
		wrong.Facts = m.GoIR
		replace(wrong)
		replay("ipa")
		m.Bodies["example.com/rec/dep"] = m.Facts
		replace(m)
		replay("goir")
		m.Bodies["example.com/rec/dep"] = m.GoIR
		replace(m)
		replay("imported package mismatch")
		delete(m.Bodies, "example.com/rec/dep")
		replace(m)
		replay("invalid artifact ID")
	}
	// Differentiate a damaged request from a well-checksummed but
	// incomplete one. Neither may publish a partial result.
	bad, err := (&recordingCompiler{trace: *trace}).save([]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	wrong = m
	wrong.Request = bad
	replace(wrong)
	if err := Replay(t.Context(), nil, factory, path, "", out); err == nil {
		t.Fatal("accepted a truncated request")
	}
	blob := filepath.Join(trace.WorkDir, bad)
	if err := os.WriteFile(blob, []byte{2}, 0600); err != nil {
		t.Fatal(err)
	}
	replay("checksum mismatch")
	if err := os.Remove(blob); err != nil {
		t.Fatal(err)
	}
	m.Action = "unknown"
	replace(m)
	replay("unsupported action")
	m.Request = strings.Repeat("0", 64)
	replace(m)
	replay("read artifact")
	m.Request = "../other"
	replace(m)
	replay("invalid artifact ID")
	wrong = m
	wrong.Compiler = "other-compiler"
	replace(wrong)
	replay("incompatible compiler")
	m.Version++
	replace(m)
	replay("incompatible compiler")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	replay("replay: manifest")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := Replay(t.Context(), nil, nil, path, "", out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lost missing manifest error: %v", err)
	}
	current, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(current, got) {
		t.Fatalf("failed replay changed output: %v", err)
	}
}

func TestReplayLLVMBackendIdentity(t *testing.T) {
	dir := t.TempDir()
	writeUnitFile(t, dir, "go.mod", "module example.com/rec\n\ngo 1.24\n")
	writeUnitFile(t, dir, "main.go", "package main\nfunc main(){println(42)}\n")
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	be, err := llvm.New(llvm.Config{ExtraArgs: []string{"-fno-ident"}, TempDir: t.TempDir(), CacheDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	d, err := NewDriver(DriverConfig{Backend: be, CacheDir: filepath.Join(t.TempDir(), "cache"), ActionTrace: &ActionTrace{WorkDir: work}})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	expected, _, err := d.InspectPackages(t.Context(), build.Config{Dir: dir, Target: spec}, false, ".")
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(work, "*-llvm.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("LLVM capture: %v, %v", files, err)
	}

	// A changed toolchain environment must not affect textual IR or cause
	// replay to execute a recorded path to check its version.
	t.Setenv("LLGO_CLANG", filepath.Join(dir, "missing-clang"))
	dst := filepath.Join(t.TempDir(), "main.ll")
	if err := Replay(t.Context(), nil, llvm.NewForAction, files[0], "llvm", dst); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(dst); err != nil || len(got) == 0 || string(got) != expected["main"].IR {
		t.Fatalf("LLVM replay changed the original IR: %v", err)
	}
	// The reconstructed fingerprint must still reject a different backend.
	changed := func(cfg backend.ActionConfig) (backend.Backend, error) {
		if cfg.Replay == nil || cfg.ClangPath != "" || cfg.CacheDir != "" || cfg.TempDir != "" {
			t.Fatalf("unexpected replay configuration: %+v", cfg)
		}
		cfg.Replay.ExtraArgs = nil
		return llvm.NewForAction(cfg)
	}
	if err := Replay(t.Context(), nil, changed, files[0], "llvm", dst); err == nil || !strings.Contains(err.Error(), "backend mismatch") {
		t.Fatalf("lost backend fingerprint check: %v", err)
	}
}

func TestRecordRuntimeEffectiveOptions(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	d, err := NewDriver(DriverConfig{Backend: &fakeRuntimeUnitBackend{}, CacheDir: filepath.Join(t.TempDir(), "cache"), ActionTrace: &ActionTrace{WorkDir: work}})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	opts := backend.Options{Target: spec, OptLevel: backend.OptO0, EmitObject: true, AsyncUnwind: true, LLVMPGO: "profile.profdata"}
	_, _, err = d.getOrBuildRuntimeUnit(t.Context(), d.diskCache, spec, nil, nil, build.Config{}, gc.ProfilePrecise, coro.ModeStackless, [32]byte{}, opts, 2, newPrioritySem(2))
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(work, "*-llvm.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("runtime capture: %v, %v", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(filepath.Join(work, m.Request))
	if err != nil {
		t.Fatal(err)
	}
	var rec recordedCodegen
	if err := gob.NewDecoder(bytes.NewReader(raw)).Decode(&rec); err != nil {
		t.Fatal(err)
	}
	if rec.LLVM.LLVMPGO != "" {
		t.Fatalf("IR recording retained a profile path: %q", rec.LLVM.LLVMPGO)
	}
	if m.Package != "runtime" || rec.LLVM.OptLevel != backend.OptO2 || !rec.LLVM.EmitObject || !rec.LLVM.AsyncUnwind {
		t.Fatalf("standalone runtime capture lost effective backend options: %+v", rec.LLVM)
	}
}

func TestReplayPathQuoting(t *testing.T) {
	if got := quoteReplayPath("dir/$HOME/`name`/it's here"); got != "'dir/$HOME/`name`/it'\\''s here'" {
		t.Fatalf("unsafe replay argument %q", got)
	}
}
