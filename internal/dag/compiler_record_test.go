package dag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend"
	"github.com/xgo-dev/llgo/internal/lir"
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
	trace := &ActionTrace{WorkDir: t.TempDir(), Log: &log, Config: cfg}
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
	out := filepath.Join(t.TempDir(), "result")
	loads := 0
	factory := func() (backend.Backend, error) {
		loads++
		return be, nil
	}
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var m manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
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
		if m.Action == "llvm" && m.Package == "main" {
			delete(m.Bodies, "example.com/rec/dep")
			replace(m)
			replay("invalid artifact ID")
		}
		m.Request = "../other"
		replace(m)
		replay("invalid artifact ID")
		m.Version++
		replace(m)
		replay("incompatible compiler")
		current, err := os.ReadFile(out)
		if err != nil || !bytes.Equal(current, got) {
			t.Fatalf("failed replay changed output: %v", err)
		}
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
	for _, msg := range []string{"compile main", "analyze main", "codegen main"} {
		if !strings.Contains(log.String(), msg) || strings.Contains(log.String(), "-replay") {
			t.Fatalf("unexpected action log %q", log.String())
		}
	}
	if loads != 3 {
		t.Fatalf("backend opened %d times, expected only three lowering attempts", loads)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Replay(ctx, nil, factory, "missing", "", out); !errors.Is(err, context.Canceled) {
		t.Fatalf("replay after cancellation: %v", err)
	}
}
