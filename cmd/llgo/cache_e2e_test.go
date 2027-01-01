package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type cliTestCASServer struct {
	mu      sync.Mutex
	actions map[string][]byte
	blobs   map[string][]byte
	token   string
	puts    atomic.Int64
	gets    atomic.Int64
}

func startCLITestCASServer(token string) (*cliTestCASServer, *httptest.Server) {
	s := &cliTestCASServer{
		actions: make(map[string][]byte),
		blobs:   make(map[string][]byte),
		token:   token,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token != "" && r.Header.Get("Authorization") != "Bearer "+s.token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) != 3 || (parts[0] != "ac" && parts[0] != "cas") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		kind, key := parts[0], parts[2]
		switch r.Method {
		case http.MethodGet:
			s.gets.Add(1)
			s.mu.Lock()
			var data []byte
			var ok bool
			if kind == "ac" {
				data, ok = s.actions[key]
			} else {
				data, ok = s.blobs[key]
			}
			s.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodPut:
			s.puts.Add(1)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			s.mu.Lock()
			if kind == "ac" {
				s.actions[key] = body
			} else {
				s.blobs[key] = body
			}
			s.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	return s, srv
}

func makeDirTreeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o755)
		} else {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
}

func cleanCacheEnv(base []string, overrides ...string) []string {
	drop := map[string]bool{
		"LLGOENV":                    true,
		"LLGO_CACHE":                 true,
		"LLGO_SYSROOT_CACHE":         true,
		"LLGO_REMOTE_CACHE":          true,
		"LLGO_REMOTE_CACHE_TOKEN":    true,
		"LLGO_REMOTE_CACHE_READONLY": true,
	}
	out := make([]string, 0, len(base)+len(overrides)+1)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "LLGOENV=off")
	out = append(out, overrides...)
	return out
}

func TestSysrootAndRemoteCASCacheSpeedup(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("native CLI E2E test requires unix host, got %s", runtime.GOOS)
	}
	if _, err := exec.LookPath("clang"); err != nil {
		t.Skip("clang not available on PATH")
	}

	llgoBin := sharedLLGOBinary(t)

	// Real Go program using fmt + encoding/json.
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/sysroote2e\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	appSrc := `package main

import (
	"encoding/json"
	"fmt"
	"os"
)

type item struct {
	Name  string ` + "`json:\"name\"`" + `
	Count int    ` + "`json:\"count\"`" + `
}

func main() {
	count := 41 + len(os.Args)
	raw, err := json.Marshal(item{Name: "llgo-cache", Count: count})
	if err != nil {
		panic(err)
	}
	var decoded item
	if err := json.Unmarshal(raw, &decoded); err != nil {
		panic(err)
	}
	fmt.Printf("%s:%d\n", decoded.Name, decoded.Count)
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(appSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runLLGO := func(dir string, extraEnv []string, args ...string) (string, string, time.Duration) {
		t.Helper()
		cmd := exec.Command(llgoBin, args...)
		cmd.Dir = dir
		cmd.Env = cleanCacheEnv(os.Environ(), extraEnv...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		start := time.Now()
		if err := cmd.Run(); err != nil {
			t.Fatalf("llgo %v failed: %v\nstdout:\n%s\nstderr:\n%s", args, err, stdout.String(), stderr.String())
		}
		return stdout.String(), stderr.String(), time.Since(start)
	}

	// 1. Export a read-only precompiled sysroot cache covering fmt + encoding/json (-O0 shares stdlib CGUs too).
	sysrootDir := filepath.Join(t.TempDir(), "sysroot-cache")
	t.Cleanup(func() { makeDirTreeWritable(sysrootDir) })
	expOut, _, _ := runLLGO(modDir, []string{"LLGO_SYSROOT_CACHE=off"},
		"cache", "export-sysroot", "-O0", "-readonly", "-json", "-o", sysrootDir, "fmt", "encoding/json")
	var expRes exportSysrootResult
	if err := json.Unmarshal([]byte(expOut), &expRes); err != nil {
		t.Fatalf("parse export-sysroot json: %v\n%s", err, expOut)
	}
	if expRes.Stats.ActionsExported < 50 || expRes.Stats.BlobsExported < 50 {
		t.Fatalf("expected substantial exported stdlib sysroot, got %+v", expRes.Stats)
	}

	// 2. Cold build baseline (empty LLGO_CACHE, LLGO_SYSROOT_CACHE=off).
	coldCache := filepath.Join(t.TempDir(), "cold-cache")
	coldBin := filepath.Join(t.TempDir(), "app-cold")
	_, coldErr, coldDur := runLLGO(modDir, []string{
		"LLGO_CACHE=" + coldCache,
		"LLGO_SYSROOT_CACHE=off",
	}, "build", "-O0", "-v", "-o", coldBin, ".")
	if strings.Contains(coldErr, "sysroot_hits=") || strings.Contains(coldErr, "remote_hits=") {
		t.Fatalf("baseline metrics must omit sysroot_hits/remote_hits when unused:\n%s", coldErr)
	}

	// 3. Brand-new empty LLGO_CACHE paired with read-only LLGO_SYSROOT_CACHE.
	sysrootLocalCache := filepath.Join(t.TempDir(), "empty-local-for-sysroot")
	sysrootBin := filepath.Join(t.TempDir(), "app-sysroot")
	_, sysErr, sysDur := runLLGO(modDir, []string{
		"LLGO_CACHE=" + sysrootLocalCache,
		"LLGO_SYSROOT_CACHE=" + sysrootDir,
	}, "build", "-O0", "-v", "-o", sysrootBin, ".")
	if !strings.Contains(sysErr, "sysroot_hits=") {
		t.Fatalf("expected sysroot_hits= in -v telemetry, got:\n%s", sysErr)
	}
	// Only package main should recompile Stage 2 (pkgs_stage2=1); main itself
	// may split into main#s0 + main#spec when entry specialization isolates
	// heavy .__llgo_spec_* helpers, while all stdlib CGUs hit the sysroot cache.
	if !strings.Contains(sysErr, "pkgs_stage2=1 ") ||
		(!strings.Contains(sysErr, "cgus_rebuilt=1 ") && !strings.Contains(sysErr, "cgus_rebuilt=2 ")) ||
		strings.Contains(sysErr, "cgus_cache_hit=0 ") {
		t.Fatalf("expected only main package rebuilt with precompiled sysroot cache, got:\n%s", sysErr)
	}
	gotOut, err := exec.Command(sysrootBin).CombinedOutput()
	if err != nil {
		t.Fatalf("exec sysroot-built binary failed: %v\n%s", err, gotOut)
	}
	if got := strings.TrimSpace(string(gotOut)); got != "llgo-cache:42" {
		t.Fatalf("sysroot binary output = %q, want %q", got, "llgo-cache:42")
	}

	// Verify `llgo cache stats -json` reports both local cache and read-only sysroot layer.
	statsOut, _, _ := runLLGO(modDir, []string{
		"LLGO_CACHE=" + sysrootLocalCache,
		"LLGO_SYSROOT_CACHE=" + sysrootDir,
	}, "cache", "stats", "-json")
	var statsRep cacheStatsReport
	if err := json.Unmarshal([]byte(statsOut), &statsRep); err != nil {
		t.Fatalf("parse cache stats json: %v\n%s", err, statsOut)
	}
	if !statsRep.Local.ValidMarker || len(statsRep.ReadOnlyLayers) != 1 || !statsRep.ReadOnlyLayers[0].ValidMarker {
		t.Fatalf("unexpected cache stats report: %+v", statsRep)
	}

	// 4. Remote HTTP CAS E2E: Machine A populates remote CAS -> empty Machine B builds with remote hits.
	casSrvState, casSrv := startCLITestCASServer("ci-token")
	defer casSrv.Close()

	machineACache := filepath.Join(t.TempDir(), "remote-a")
	machineABin := filepath.Join(t.TempDir(), "app-remote-a")
	_, remAErr, remADur := runLLGO(modDir, []string{
		"LLGO_CACHE=" + machineACache,
		"LLGO_SYSROOT_CACHE=off",
		"LLGO_REMOTE_CACHE=" + casSrv.URL,
		"LLGO_REMOTE_CACHE_TOKEN=ci-token",
	}, "build", "-O0", "-v", "-o", machineABin, ".")
	if !strings.Contains(remAErr, "remote_puts=") || casSrvState.puts.Load() == 0 {
		t.Fatalf("expected Machine A to populate remote CAS, puts=%d stderr:\n%s", casSrvState.puts.Load(), remAErr)
	}

	machineBCache := filepath.Join(t.TempDir(), "remote-b")
	machineBBin := filepath.Join(t.TempDir(), "app-remote-b")
	_, remBErr, remBDur := runLLGO(modDir, []string{
		"LLGO_CACHE=" + machineBCache,
		"LLGO_SYSROOT_CACHE=off",
		"LLGO_REMOTE_CACHE=" + casSrv.URL,
		"LLGO_REMOTE_CACHE_TOKEN=ci-token",
		"LLGO_REMOTE_CACHE_READONLY=1",
	}, "build", "-O0", "-v", "-o", machineBBin, ".")
	if !strings.Contains(remBErr, "remote_hits=") {
		t.Fatalf("expected remote_hits= on Machine B, got:\n%s", remBErr)
	}
	if !strings.Contains(remBErr, "plan_cache_hit=true") || !strings.Contains(remBErr, "cgus_rebuilt=0 ") || strings.Contains(remBErr, "cgus_cache_hit=0 ") {
		t.Fatalf("expected full compile+IPA remote CAS hit on Machine B, got:\n%s", remBErr)
	}
	gotRemOut, err := exec.Command(machineBBin).CombinedOutput()
	if err != nil {
		t.Fatalf("exec remote-built binary failed: %v\n%s", err, gotRemOut)
	}
	if got := strings.TrimSpace(string(gotRemOut)); got != "llgo-cache:42" {
		t.Fatalf("remote binary output = %q, want %q", got, "llgo-cache:42")
	}

	sysSpeedup := float64(coldDur) / float64(max(sysDur, time.Millisecond))
	remSpeedup := float64(coldDur) / float64(max(remBDur, time.Millisecond))
	t.Logf("MEASURED COLD BUILD:      %s | %s", coldDur, strings.TrimSpace(coldErr))
	t.Logf("MEASURED SYSROOT BUILD:   %s (%.2fx speedup) | %s", sysDur, sysSpeedup, strings.TrimSpace(sysErr))
	t.Logf("MEASURED REMOTE-A BUILD:  %s | %s", remADur, strings.TrimSpace(remAErr))
	t.Logf("MEASURED REMOTE-B BUILD:  %s (%.2fx speedup) | %s", remBDur, remSpeedup, strings.TrimSpace(remBErr))
}

func TestCacheStatsAndEnvRedactCredentials(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "llgo-env")
	t.Setenv("LLGOENV", envFile)
	t.Setenv("LLGO_CACHE", filepath.Join(t.TempDir(), "cache"))
	t.Setenv("LLGO_SYSROOT_CACHE", "off")
	t.Setenv("LLGO_REMOTE_CACHE", "https://ciuser:supersecret@cas.example.com/cache")
	t.Setenv("LLGO_REMOTE_CACHE_TOKEN", "")
	t.Setenv("LLGO_REMOTE_CACHE_READONLY", "1")
	if err := os.WriteFile(envFile, []byte("LLGO_REMOTE_CACHE_TOKEN=file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	if code := runCLI([]string{"cache", "stats", "-json"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("llgo cache stats -json exited %d: %s", code, errBuf.String())
	}
	if strings.Contains(out.String(), "supersecret") || strings.Contains(out.String(), "file-secret") {
		t.Fatalf("llgo cache stats leaked credential:\n%s", out.String())
	}
	var rep cacheStatsReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal cache stats: %v\n%s", err, out.String())
	}
	if rep.RemoteTokenSet {
		t.Fatal("expected RemoteTokenSet=false when token is only in LLGOENV file")
	}
	if !strings.Contains(rep.RemoteURL, "cas.example.com/cache") {
		t.Fatalf("unexpected redacted RemoteURL: %q", rep.RemoteURL)
	}

	out.Reset()
	errBuf.Reset()
	if code := runCLI([]string{"env", "LLGO_REMOTE_CACHE"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("llgo env LLGO_REMOTE_CACHE exited %d: %s", code, errBuf.String())
	}
	if strings.Contains(out.String(), "supersecret") || !strings.Contains(out.String(), "cas.example.com/cache") {
		t.Fatalf("llgo env LLGO_REMOTE_CACHE leaked or mangled URL: %q", out.String())
	}
}
