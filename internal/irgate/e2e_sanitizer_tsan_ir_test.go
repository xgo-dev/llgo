package irgate_test

import (
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/xgo-dev/llgo/build"
	"github.com/xgo-dev/llgo/internal/backend/llvm"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/llgo/toolchain"
)

func findLLVMSymbolizer(clangPath string) string {
	if clangPath != "" {
		cand := filepath.Join(filepath.Dir(clangPath), "llvm-symbolizer")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	if p, err := exec.LookPath("llvm-symbolizer"); err == nil {
		return p
	}
	return ""
}

func tsanSymbolizerEnv(clangPath string) []string {
	sym := findLLVMSymbolizer(clangPath)
	if sym == "" {
		return nil
	}
	opt := "external_symbolizer_path=" + sym
	if prev := strings.TrimSpace(os.Getenv("TSAN_OPTIONS")); prev != "" {
		opt = prev + ":" + opt
	}
	return []string{"TSAN_OPTIONS=" + opt}
}

// resolveELFSymbolsForTSanTrace parses unsymbolized TSan frame offsets of the
// form `(<module>+0x<hex>)` matching binPath's basename and resolves them
// against the ELF .symtab so Linux environments lacking llvm-symbolizer still
// verify exact racing Go functions and globals.
func resolveELFSymbolsForTSanTrace(binPath, stderr, wantGlobal string) ([]string, bool, error) {
	ef, err := elf.Open(binPath)
	if err != nil {
		return nil, false, err
	}
	defer ef.Close()

	syms, err := ef.Symbols()
	if err != nil {
		return nil, false, err
	}

	var minLoadVaddr uint64
	hasLoad := false
	for _, p := range ef.Progs {
		if p.Type != elf.PT_LOAD {
			continue
		}
		aligned := p.Vaddr &^ 0xfff
		if !hasLoad || aligned < minLoadVaddr {
			minLoadVaddr = aligned
			hasLoad = true
		}
	}

	hasGlobal := false
	for _, s := range syms {
		if s.Name == wantGlobal {
			hasGlobal = true
			break
		}
	}

	base := filepath.Base(binPath)
	offsets := extractTSanModuleOffsets(stderr, base)
	lookup := func(addr uint64) string {
		for _, s := range syms {
			if s.Name == "" || s.Size == 0 || elf.ST_TYPE(s.Info) != elf.STT_FUNC {
				continue
			}
			if s.Value <= addr && addr < s.Value+s.Size {
				return s.Name
			}
		}
		return ""
	}

	var frames []string
	for _, off := range offsets {
		name := lookup(off)
		if name == "" && minLoadVaddr != 0 {
			name = lookup(minLoadVaddr + off)
		}
		if name != "" && !slices.Contains(frames, name) {
			frames = append(frames, name)
		}
	}
	return frames, hasGlobal, nil
}

func extractTSanModuleOffsets(stderr, moduleBase string) []uint64 {
	var out []uint64
	needle := moduleBase + "+0x"
	rem := stderr
	for {
		idx := strings.Index(rem, needle)
		if idx < 0 {
			break
		}
		if idx > 0 {
			prev := rem[idx-1]
			if prev != '(' && prev != '/' {
				rem = rem[idx+len(needle):]
				continue
			}
		}
		rest := rem[idx+len(needle):]
		end := strings.IndexByte(rest, ')')
		if end <= 0 {
			break
		}
		if off, err := strconv.ParseUint(rest[:end], 16, 64); err == nil {
			out = append(out, off)
		}
		rem = rest[end+1:]
	}
	return out
}

func verifyTSanSharedCounterRace(t *testing.T, binPath, stderr string) {
	t.Helper()
	if !strings.Contains(stderr, "WARNING: ThreadSanitizer: data race") {
		t.Fatalf("expected ThreadSanitizer data race report, got:\n%s", stderr)
	}
	if strings.Contains(stderr, "Atomic write") || strings.Contains(stderr, "Atomic read") {
		t.Fatalf("unexpected false-positive race against atomic operation:\n%s", stderr)
	}
	if strings.Contains(stderr, "sharedCounter") {
		return
	}
	if runtime.GOOS == "linux" && (strings.Contains(stderr, "external symbolizer") || strings.Contains(stderr, "<null> <null>")) {
		frames, hasGlobal, err := resolveELFSymbolsForTSanTrace(binPath, stderr, "main.sharedCounter")
		if err != nil {
			t.Fatalf("failed to resolve ELF symbols for unsymbolized TSan trace: %v\nstderr:\n%s", err, stderr)
		}
		if !hasGlobal || !slices.Contains(frames, "main.writeShared") || !slices.Contains(frames, "main.readInto") {
			t.Fatalf("expected unsymbolized TSan trace to resolve main.writeShared and main.readInto (hasGlobal=%v frames=%v):\n%s",
				hasGlobal, frames, stderr)
		}
		return
	}
	t.Fatalf("expected ThreadSanitizer data race on sharedCounter, got:\n%s", stderr)
}

func hasPlainNonAtomicLoad(ir string) bool {
	for _, line := range strings.Split(ir, "\n") {
		if strings.Contains(line, " = load ") && !strings.Contains(line, " = load atomic ") {
			return true
		}
	}
	return false
}

func extractTSanTestFuncIR(ir, sym string) (string, bool) {
	marker := `@"` + sym + `"(`
	idx := strings.Index(ir, marker)
	if idx < 0 {
		return "", false
	}
	start := strings.LastIndex(ir[:idx], "\ndefine ")
	if start < 0 {
		if strings.HasPrefix(ir[:idx], "define ") {
			start = 0
		} else {
			return "", false
		}
	} else {
		start++
	}
	end := strings.Index(ir[idx:], "\n}\n")
	if end < 0 {
		return ir[start:], true
	}
	return ir[start : idx+end+2], true
}

type clangProbeResult struct {
	supported     bool
	reason        string
	unexpectedErr error
}

var (
	clangCapturesNoneProbeCache sync.Map // map[string]clangProbeResult
	clangX86ELFProbeCache       sync.Map // map[string]clangProbeResult
)

func isKnownClangCapabilityError(msg string) bool {
	lower := strings.ToLower(msg)
	for _, kw := range []string{
		"captures",
		"expected ')'",
		"unknown attribute",
		"invalid attribute",
		"unable to create target",
		"unsupported target",
		"unsupported option",
		"sanitizer",
		"thread",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func runClangCapabilityProbe(cache *sync.Map, clangBin, stdin string, args ...string) clangProbeResult {
	if v, ok := cache.Load(clangBin); ok {
		return v.(clangProbeResult)
	}
	probe := exec.Command(clangBin, args...)
	probe.Stdin = strings.NewReader(stdin)
	out, err := probe.CombinedOutput()
	if err == nil {
		res := clangProbeResult{supported: true}
		cache.Store(clangBin, res)
		return res
	}
	reason := strings.TrimSpace(string(out))
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() > 0 && exitErr.ExitCode() < 128 && isKnownClangCapabilityError(reason) {
		res := clangProbeResult{supported: false, reason: reason}
		cache.Store(clangBin, res)
		return res
	}
	if reason == "" {
		return clangProbeResult{unexpectedErr: err}
	}
	return clangProbeResult{unexpectedErr: fmt.Errorf("%v: %s", err, reason)}
}

func clangSupportsCapturesNone(clangBin string) clangProbeResult {
	return runClangCapabilityProbe(
		&clangCapturesNoneProbeCache,
		clangBin,
		"target triple = \"x86_64-unknown-linux-gnu\"\ndefine void @f(ptr captures(none) readonly %p) { ret void }\n",
		"-x", "ir", "-O1",
		"-target", "x86_64-unknown-linux-gnu",
		"-fsanitize=thread",
		"-Wno-override-module",
		"-S", "-emit-llvm",
		"-o", os.DevNull, "-",
	)
}

func clangSupportsX86ELFCompile(clangBin string) clangProbeResult {
	return runClangCapabilityProbe(
		&clangX86ELFProbeCache,
		clangBin,
		"int f(void){return 0;}\n",
		"-x", "c",
		"-target", "x86_64-unknown-linux-gnu",
		"-c",
		"-o", os.DevNull, "-",
	)
}

func resolveTSanIRClang(t *testing.T, be *llvm.Backend) string {
	t.Helper()
	var tried []string
	var unsupported []string
	tryCandidate := func(cand string) string {
		cand = strings.TrimSpace(cand)
		if cand == "" || slices.Contains(tried, cand) {
			return ""
		}
		tried = append(tried, cand)
		res := clangSupportsCapturesNone(cand)
		if res.unexpectedErr != nil {
			t.Fatalf("probing clang %q for TSan captures(none) failed unexpectedly: %v", cand, res.unexpectedErr)
		}
		if res.supported {
			return cand
		}
		unsupported = append(unsupported, fmt.Sprintf("%s (%s)", cand, res.reason))
		return ""
	}
	if be != nil {
		if ok := tryCandidate(be.ClangPath()); ok != "" {
			return ok
		}
	}
	natTC, natErr := toolchain.ResolveNative(toolchain.NativeOptions{})
	if natErr == nil && natTC != nil {
		if ok := tryCandidate(natTC.Clang); ok != "" {
			return ok
		}
	}
	if len(tried) == 0 {
		if natErr != nil {
			t.Skipf("clang unavailable for TSan IR pass verification: %v", natErr)
		}
		t.Skip("clang unavailable for TSan IR pass verification: empty clang path")
	}
	if natErr != nil {
		t.Skipf("no clang supporting LLVM 21+ captures(none) IR attribute found for x86_64 TSan pass: %s; ResolveNative fallback error: %v",
			strings.Join(unsupported, "; "), natErr)
	}
	t.Skipf("no clang supporting LLVM 21+ captures(none) IR attribute found for x86_64 TSan pass: %s",
		strings.Join(unsupported, "; "))
	return ""
}

func resolveX86ELFTestClang(t *testing.T) string {
	t.Helper()
	var tried []string
	var unsupported []string
	tryCandidate := func(cand string) (string, string) {
		cand = strings.TrimSpace(cand)
		if cand == "" || slices.Contains(tried, cand) {
			return "", ""
		}
		tried = append(tried, cand)
		res := clangSupportsX86ELFCompile(cand)
		if res.unexpectedErr != nil {
			t.Fatalf("probing clang %q for x86_64 ELF compile failed unexpectedly: %v", cand, res.unexpectedErr)
		}
		if res.supported {
			return cand, ""
		}
		unsupported = append(unsupported, fmt.Sprintf("%s (%s)", cand, res.reason))
		return "", res.reason
	}
	if explicit := strings.TrimSpace(os.Getenv("LLGO_CLANG")); explicit != "" {
		resolved, err := exec.LookPath(explicit)
		if err != nil {
			t.Fatalf("LLGO_CLANG=%q is invalid: %v", explicit, err)
		}
		if ok, reason := tryCandidate(resolved); ok != "" {
			return ok
		} else {
			t.Logf("LLGO_CLANG=%q cannot compile x86_64 ELF (%s); trying native toolchain fallback", resolved, reason)
		}
	}
	natTC, natErr := toolchain.ResolveNative(toolchain.NativeOptions{})
	if natErr == nil && natTC != nil {
		if ok, _ := tryCandidate(natTC.Clang); ok != "" {
			return ok
		}
	}
	if pathClang, pathErr := exec.LookPath("clang"); pathErr == nil {
		if ok, _ := tryCandidate(pathClang); ok != "" {
			return ok
		}
	}
	if len(tried) == 0 {
		if natErr != nil {
			t.Skipf("clang unavailable for x86_64 ELF test: %v", natErr)
		}
		t.Skip("clang unavailable for x86_64 ELF test: empty clang path")
	}
	if natErr != nil {
		t.Skipf("no clang supporting x86_64 ELF compile found: %s; ResolveNative fallback error: %v",
			strings.Join(unsupported, "; "), natErr)
	}
	t.Skipf("no clang supporting x86_64 ELF compile found: %s", strings.Join(unsupported, "; "))
	return ""
}

func TestE2E_Sanitizer_LinuxAMD64_RuntimeAtomicTSanIR(t *testing.T) {
	be, err := llvm.New(llvm.Config{})
	if err != nil {
		t.Fatalf("llvm.New: %v", err)
	}
	t.Cleanup(func() { _ = be.Close() })
	drv := newTestDriver(t, be, sharedE2ECache(t))
	t.Cleanup(func() { _ = drv.Close() })
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/linuxamd64tsanatomic\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"sync"
	"sync/atomic"
)

func main() {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var p sync.Pool
	var a32 atomic.Int32
	var a64 atomic.Int64
	var ab atomic.Bool
	var ap atomic.Pointer[int]

	v := 7
	p.Put(&v)
	ap.Store(&v)
	a32.Store(1)
	a64.Store(2)
	ab.Store(true)

	wg.Add(1)
	go func() {
		defer wg.Done()
		mu.Lock()
		_ = p.Get()
		_ = a32.Load()
		_ = a64.Load()
		_ = ab.Load()
		_ = ap.Load()
		mu.Unlock()
	}()
	wg.Wait()
}
`)

	spec := &target.Spec{GOOS: "linux", GOARCH: "amd64", Triple: "x86_64-unknown-linux-gnu"}
	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:       modDir,
		Target:    spec,
		OptLevel:  build.OptO1,
		GCProfile: "precise",
		CoroMode:  "stackless",
		Race:      true,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(linux/amd64 -race): %v", err)
	}
	art, ok := arts["internal/runtime/atomic"]
	if !ok || art == nil {
		t.Fatalf("missing inspected internal/runtime/atomic CGU on linux/amd64")
	}

	checks := []struct {
		sym        string
		wantLoadIR string
		wantTSan   string
	}{
		{"internal/runtime/atomic.Load", "load atomic i32, ptr", "@__tsan_atomic32_load("},
		{"internal/runtime/atomic.Load64", "load atomic i64, ptr", "@__tsan_atomic64_load("},
		{"internal/runtime/atomic.Loadp", "load atomic ptr, ptr", "@__tsan_atomic64_load("},
		{"internal/runtime/atomic.LoadAcquintptr", "load atomic i64, ptr", "@__tsan_atomic64_load("},
	}
	for _, tc := range checks {
		body, found := extractTSanTestFuncIR(art.IR, tc.sym)
		if !found {
			t.Fatalf("missing %s in linux/amd64 internal/runtime/atomic IR", tc.sym)
		}
		if !strings.Contains(body, tc.wantLoadIR) {
			t.Fatalf("%s missing %q in linux/amd64 IR:\n%s", tc.sym, tc.wantLoadIR, body)
		}
		if hasPlainNonAtomicLoad(body) {
			t.Fatalf("%s unexpectedly emitted plain non-atomic load in linux/amd64 IR:\n%s", tc.sym, body)
		}
	}

	// Verify through Clang's actual ThreadSanitizer pass for x86_64-unknown-linux-gnu
	// that every Go-bodied internal/runtime/atomic load lowers to __tsan_atomic*_load
	// with zero non-atomic __tsan_read* instrumentation. Requires Clang 21+ supporting
	// LLVM captures(none) IR attributes, falling back to native LLVM discovery when
	// the backend clang is older and skipping only if no Clang 21+ is available.
	clangPath := resolveTSanIRClang(t, be)
	cmd := exec.Command(clangPath,
		"-x", "ir", "-O1",
		"-target", "x86_64-unknown-linux-gnu",
		"-fsanitize=thread",
		"-Wno-override-module",
		"-S", "-emit-llvm",
		"-o", "-", "-",
	)
	cmd.Stdin = strings.NewReader(art.IR)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("clang -fsanitize=thread on linux/amd64 internal/runtime/atomic IR failed: %v\nstderr:\n%s", err, stderr.String())
	}
	tsanIR := stdout.String()
	for _, tc := range checks {
		body, found := extractTSanTestFuncIR(tsanIR, tc.sym)
		if !found {
			t.Fatalf("missing %s in Clang TSan-instrumented linux/amd64 IR", tc.sym)
		}
		if !strings.Contains(body, tc.wantTSan) {
			t.Fatalf("%s missing %q after Clang TSan pass:\n%s", tc.sym, tc.wantTSan, body)
		}
		if strings.Contains(body, "@__tsan_read") {
			t.Fatalf("%s must not emit non-atomic __tsan_read* after Clang TSan pass:\n%s", tc.sym, body)
		}
	}
}

func TestResolveELFSymbolsForTSanTrace(t *testing.T) {
	clangPath := resolveX86ELFTestClang(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "racebug.c")
	obj := filepath.Join(dir, "racebug")
	code := `long long sharedCounter __asm__("main.sharedCounter") = 0;
__attribute__((noinline)) void writeShared(long long v) __asm__("main.writeShared");
void writeShared(long long v) { sharedCounter = v; }
__attribute__((noinline)) void readInto(long long *dst) __asm__("main.readInto");
void readInto(long long *dst) { *dst += sharedCounter; }
`
	if err := os.WriteFile(src, []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(clangPath, "-O1", "-target", "x86_64-unknown-linux-gnu", "-c", "-o", obj, src).CombinedOutput(); err != nil {
		t.Fatalf("clang cross-compile ELF object: %v\n%s", err, string(out))
	}

	ef, err := elf.Open(obj)
	if err != nil {
		t.Fatal(err)
	}
	syms, err := ef.Symbols()
	_ = ef.Close()
	if err != nil {
		t.Fatal(err)
	}
	var wAddr, rAddr uint64
	for _, s := range syms {
		switch s.Name {
		case "main.writeShared":
			wAddr = s.Value
		case "main.readInto":
			rAddr = s.Value
		}
	}
	fakeTrace := fmt.Sprintf(`==17704==WARNING: invalid path to external symbolizer!
WARNING: ThreadSanitizer: data race (pid=17704)
  Read of size 8 at 0x5634b2e03210 by main thread:
    #0 <null> <null> (racebug+0x%x) (BuildId: deadbeef)
  Previous write of size 8 at 0x5634b2e03210 by thread T1:
    #0 <null> <null> (racebug+0x%x) (BuildId: deadbeef)
`, rAddr+1, wAddr+1)

	frames, hasGlobal, err := resolveELFSymbolsForTSanTrace(obj, fakeTrace, "main.sharedCounter")
	if err != nil {
		t.Fatalf("resolveELFSymbolsForTSanTrace: %v", err)
	}
	if !hasGlobal || !slices.Contains(frames, "main.writeShared") || !slices.Contains(frames, "main.readInto") {
		t.Fatalf("unexpected ELF resolution: hasGlobal=%v frames=%v", hasGlobal, frames)
	}
}
