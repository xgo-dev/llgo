package testrun

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

type fakeTraceSession struct {
	mu           sync.Mutex
	maxWorkers   int
	tracedBuilds []string
	tracedExecs  []string
	writtenPath  string
}

type fakeTraceHost struct {
	*fakeParallelHost
	mu      sync.Mutex
	session *fakeTraceSession
}

func (h *fakeTraceHost) StartTestTrace(maxWorkers int) TestTraceSession {
	s := &fakeTraceSession{maxWorkers: maxWorkers}
	h.mu.Lock()
	h.session = s
	h.mu.Unlock()
	return s
}

func (s *fakeTraceSession) WithTrace(ctx context.Context, pkgPath string) context.Context {
	s.mu.Lock()
	s.tracedBuilds = append(s.tracedBuilds, pkgPath)
	s.mu.Unlock()
	return ctx
}

func (s *fakeTraceSession) StartTestExec(pkgPath string) func(passed bool, err error) {
	return func(bool, error) {
		s.mu.Lock()
		s.tracedExecs = append(s.tracedExecs, pkgPath)
		s.mu.Unlock()
	}
}

func (s *fakeTraceSession) WriteFile(path string) error {
	s.mu.Lock()
	s.writtenPath = path
	payload := map[string]any{
		"maxWorkers": s.maxWorkers,
		"builds":     append([]string(nil), s.tracedBuilds...),
		"execs":      append([]string(nil), s.tracedExecs...),
	}
	s.mu.Unlock()
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}

func TestRunParallelWithDebugTraceDoesNotForceSerial(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test script requires unix")
	}
	goTC, err := toolchain.ResolveGo(toolchain.GoOptions{})
	if err != nil {
		t.Fatalf("ResolveGo: %v", err)
	}
	spec, err := target.Resolve(runtime.GOOS, runtime.GOARCH, "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}
	t.Setenv("GOWORK", "off")

	dir := t.TempDir()
	writeUnitFile(t, dir, "go.mod", "module example.com/partrace\n\ngo 1.24\n")
	for _, pkg := range []string{"a_one", "b_two", "c_three", "d_four"} {
		writeUnitFile(t, dir, pkg+"/"+pkg+".go", "package "+pkg+"\nfunc V() int { return 1 }\n")
		writeUnitFile(t, dir, pkg+"/"+pkg+"_test.go", "package "+pkg+"\nimport \"testing\"\nfunc TestOK(t *testing.T) {}\n")
	}

	tracePath := filepath.Join(t.TempDir(), "test_trace.json")
	baseHost := &fakeParallelHost{spec: spec, goTC: goTC, delay: 40 * time.Millisecond}
	host := &fakeTraceHost{fakeParallelHost: baseHost}
	var stdout bytes.Buffer
	results, err := Run(context.Background(), host, build.Config{
		Dir:        dir,
		Target:     spec,
		Jobs:       4,
		DebugTrace: tracePath,
		Test:       build.TestOptions{Stdout: &stdout},
	}, "./...")
	if err != nil {
		t.Fatalf("Run with DebugTrace failed: %v\nstdout:\n%s", err, stdout.String())
	}
	if len(results) != 4 {
		t.Fatalf("got %d results, want 4", len(results))
	}
	if baseHost.maxActive.Load() < 2 {
		t.Fatalf("expected parallel execution with -debug-trace, got maxActive=%d", baseHost.maxActive.Load())
	}
	if host.session == nil {
		t.Fatal("expected StartTestTrace to be invoked")
	}
	if host.session.writtenPath != tracePath {
		t.Fatalf("writtenPath = %q, want %q", host.session.writtenPath, tracePath)
	}
	if len(host.session.tracedBuilds) != 4 || len(host.session.tracedExecs) != 4 {
		t.Fatalf("traced builds=%d execs=%d, want 4 each", len(host.session.tracedBuilds), len(host.session.tracedExecs))
	}
	if _, err := os.Stat(tracePath); err != nil {
		t.Fatalf("expected unified trace file at %s: %v", tracePath, err)
	}
}
