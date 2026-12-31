package irgate_test

import (
	"context"
	"debug/elf"
	"debug/macho"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

const ipaCoroPrecisionGateSrc = `package main

import (
	"io"
	"maps"
	"reflect"
	"slices"
	"strings"
)

type customStringer interface {
	String() string
}

type pureVal struct{ k int }

//go:noinline
func (p pureVal) String() string {
	if p.k > 0 {
		return "pos"
	}
	return "zero"
}

type suspVal struct{ ch chan string }

//go:noinline
func (s suspVal) String() string {
	return <-s.ch
}

type scratchFmt struct {
	arg any
	out string
}

//go:noinline
func (f *scratchFmt) handle() {
	if s, ok := f.arg.(customStringer); ok {
		f.out += s.String()
		return
	}
	if s, ok := f.arg.(string); ok {
		f.out += s
	}
}

//go:noinline
func formatVariadic(args ...any) string {
	var f scratchFmt
	for i := 0; i < len(args); i++ {
		f.arg = args[i]
		f.handle()
	}
	return f.out
}

//go:noinline
func waitStep(ch chan int) int {
	return <-ch
}

//go:noinline
func PureVariadicCaller(n int, s string) string {
	return formatVariadic(n, s, pureVal{k: n})
}

//go:noinline
func SuspVariadicCaller(ch chan string) string {
	return formatVariadic("prefix:", suspVal{ch: ch})
}

//go:noinline
func MixedSingleSuspendWithPureVariadic(ch chan int, n int) string {
	a := formatVariadic(n, "a")
	k := waitStep(ch)
	b := formatVariadic(k, pureVal{k: k})
	c := formatVariadic(a, b)
	return c
}

type unmethodedPayload struct{ A, B int }

type exportedHost struct{ V int }

//go:noinline
func (h exportedHost) Ping() bool { return h.V > 0 }

var reflectHost reflect.Type

//go:noinline
func keepRTypeMethodReachable(h exportedHost) string {
	t := reflect.TypeOf(h)
	reflectHost = t
	return t.Method(0).Name
}

//go:noinline
func invokePayloadPred(fn func(unmethodedPayload) bool, p unmethodedPayload) bool {
	return fn(p)
}

//go:noinline
func RealStdlibCanaryPure(m map[string]int, s string, fn func(unmethodedPayload) bool, p unmethodedPayload) (int, bool) {
	keys := slices.Sorted(maps.Keys(m))
	var sb strings.Builder
	for _, k := range keys {
		_, _ = io.WriteString(&sb, k)
	}
	_, _ = io.WriteString(&sb, s)
	return sb.Len(), invokePayloadPred(fn, p)
}

//go:noinline
func WideMultiSiteSaveBufHub(ch chan int, base int) int {
	a0 := base + 1
	a1 := base + 2
	a2 := base + 3
	a3 := base + 4
	a4 := base + 5
	a5 := base + 6
	a6 := base + 7
	a7 := base + 8
	s0 := "s0"
	s1 := "s1"
	s2 := "s2"
	s3 := "s3"
	r0 := waitStep(ch)
	a0 += r0
	r1 := waitStep(ch)
	a1 += r1
	r2 := waitStep(ch)
	a2 += r2
	r3 := waitStep(ch)
	a3 += r3
	r4 := waitStep(ch)
	a4 += r4
	r5 := waitStep(ch)
	a5 += r5
	r6 := waitStep(ch)
	a6 += r6
	r7 := waitStep(ch)
	a7 += r7
	return a0 + a1 + a2 + a3 + a4 + a5 + a6 + a7 + len(s0) + len(s1) + len(s2) + len(s3)
}

var sinkInt int
var sinkStr string

func main() {
	ch := make(chan int, 8)
	sch := make(chan string, 2)
	go func() {
		for i := 0; i < 9; i++ {
			ch <- i
		}
		sch <- "ok"
	}()
	_ = keepRTypeMethodReachable(exportedHost{V: 1})
	pred := func(p unmethodedPayload) bool { return p.A < p.B }
	n, ok := RealStdlibCanaryPure(map[string]int{"b": 2, "a": 1}, "z", pred, unmethodedPayload{A: 1, B: 2})
	if ok {
		sinkInt += n
	}
	sinkStr = PureVariadicCaller(3, "ok")
	sinkStr += SuspVariadicCaller(sch)
	sinkStr += MixedSingleSuspendWithPureVariadic(ch, 5)
	sinkInt += WideMultiSiteSaveBufHub(ch, 10)
}
`

// TestIPAPrecisionAndCoroSizeHubIRGate is the Layer-2 deterministic linux/amd64
// -O2 golden IR snapshot gate locking:
//   - Parametric ...any formatter pure caller (0 ensureFrame, 0 $resume) vs
//     suspending Stringer caller (coro split),
//   - Mixed caller ValueMaySuspend parity (1 suspend site, not 4),
//   - Real-stdlib canary (slices.Sorted(maps.Keys), io.WriteString(&sb), and
//     unmethoded struct closure with reflect.Type.Method reachable -> 0 $resume),
//   - Wide >=6-site suspending function lowering to single-body ($sb$resume)
//     with <= 1 __llgo.coro.ensureFrame call (O(S+V) shared cold hub).
func TestIPAPrecisionAndCoroSizeHubIRGate(t *testing.T) {
	t.Parallel()
	env := newShowcaseEnv(t)

	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/ipacorogate\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", ipaCoroPrecisionGateSrc)

	arts := env.inspectO2(t, dir)
	if err := verifyArtifactsParallel(env.clangPath, arts); err != nil {
		t.Fatalf("LLVM opt -passes=verify failed: %v", err)
	}
	mod := parseIRModule(arts["main"].IR)
	if errs := checkPoisonAndNonCoroUndef(map[string]*parsedIRModule{"main": mod}); len(errs) > 0 {
		t.Fatalf("poison/non-coro undef: %s", strings.Join(errs, "; "))
	}

	for _, pureSym := range []string{"main.PureVariadicCaller", "main.RealStdlibCanaryPure"} {
		fn := mod.funcs[pureSym]
		if fn == nil {
			t.Fatalf("missing function %s in IR", pureSym)
		}
		if !hasNoResume(mod, pureSym) {
			t.Fatalf("%s must stay non-coroutine (0 $resume/$sb$resume)", pureSym)
		}
		if strings.Contains(fn.raw, "ensureFrame") || strings.Contains(fn.raw, "coroAllocFrame") {
			t.Fatalf("%s must emit 0 ensureFrame/coroAllocFrame calls", pureSym)
		}
	}

	if hasNoResume(mod, "main.SuspVariadicCaller") {
		t.Fatal("main.SuspVariadicCaller must remain suspending when passing blocking Stringer")
	}

	// MixedSingleSuspendWithPureVariadic must have ONLY 1 suspend site (waitStep):
	// the 3 pure formatVariadic calls must emit zero suspend checks or state IDs.
	mixedFn := mod.funcs["main.MixedSingleSuspendWithPureVariadic"]
	if mixedFn == nil || hasNoResume(mod, "main.MixedSingleSuspendWithPureVariadic") {
		t.Fatal("main.MixedSingleSuspendWithPureVariadic must exist and lower as coroutine")
	}
	if got := strings.Count(mixedFn.raw, "coroAllocFrame") + strings.Count(mixedFn.raw, "ensureFrame"); got > 1 {
		t.Fatalf("main.MixedSingleSuspendWithPureVariadic frame alloc/ensure count = %d, want <= 1", got)
	}
	if strings.Contains(mixedFn.raw, "switch i32") {
		t.Fatal("main.MixedSingleSuspendWithPureVariadic must not emit multi-site dispatch switch (only 1 suspend site)")
	}
	if mixedRes := mod.funcs["main.MixedSingleSuspendWithPureVariadic$resume"]; mixedRes != nil && strings.Contains(mixedRes.raw, "switch i32") {
		t.Fatal("main.MixedSingleSuspendWithPureVariadic$resume must not emit multi-site dispatch switch (only 1 suspend site)")
	}

	// WideMultiSiteSaveBufHub: 8 suspend sites + 12 live values -> single-body
	// ($sb$resume, no dual-body $resume) with <= 1 __llgo.coro.ensureFrame call.
	hubFn := mod.funcs["main.WideMultiSiteSaveBufHub"]
	if hubFn == nil {
		t.Fatal("missing main.WideMultiSiteSaveBufHub")
	}
	if mod.funcs["main.WideMultiSiteSaveBufHub$sb$resume"] == nil || mod.funcs["main.WideMultiSiteSaveBufHub$resume"] != nil {
		t.Fatal("main.WideMultiSiteSaveBufHub must lower to single-body ($sb$resume) without dual-body $resume")
	}
	if got := strings.Count(hubFn.raw, "__llgo.coro.ensureFrame"); got != 1 {
		t.Fatalf("main.WideMultiSiteSaveBufHub __llgo.coro.ensureFrame calls = %d, want 1", got)
	}

	snap := buildFullIRSnapshot(mod, []string{
		"main.PureVariadicCaller",
		"main.RealStdlibCanaryPure",
		"main.SuspVariadicCaller",
		"main.MixedSingleSuspendWithPureVariadic",
		"main.WideMultiSiteSaveBufHub",
		"main.WideMultiSiteSaveBufHub$sb$resume",
	})
	assertOrUpdateIRSnapshot(t, filepath.Join("testdata", "ir_snapshots", "ipa_coro_precision_and_hub.ir.snap"), snap)
}

func dualResumeShareOfText(t *testing.T, binPath string) (dualBytes, textBytes uint64, dualFuncs int) {
	t.Helper()
	type symEntry struct {
		addr uint64
		name string
	}
	collect := func(entries []symEntry, textEnd uint64) (uint64, int) {
		slices.SortFunc(entries, func(a, b symEntry) int {
			if a.addr < b.addr {
				return -1
			}
			if a.addr > b.addr {
				return 1
			}
			return strings.Compare(a.name, b.name)
		})
		var total uint64
		var count int
		for i, e := range entries {
			if !strings.HasSuffix(e.name, "$resume") || strings.HasSuffix(e.name, "$sb$resume") {
				continue
			}
			var next uint64
			if i+1 < len(entries) {
				next = entries[i+1].addr
			} else if textEnd > e.addr {
				next = textEnd
			}
			if next > e.addr {
				total += next - e.addr
			}
			count++
		}
		return total, count
	}

	if f, err := macho.Open(binPath); err == nil {
		defer f.Close()
		sec := f.Section("__text")
		if sec == nil || f.Symtab == nil {
			t.Fatalf("macho %s missing __text or symtab", binPath)
		}
		textStart, textEnd := sec.Addr, sec.Addr+sec.Size
		var entries []symEntry
		for _, s := range f.Symtab.Syms {
			if s.Value >= textStart && s.Value < textEnd {
				entries = append(entries, symEntry{addr: s.Value, name: s.Name})
			}
		}
		db, dc := collect(entries, textEnd)
		return db, sec.Size, dc
	}
	if f, err := elf.Open(binPath); err == nil {
		defer f.Close()
		sec := f.Section(".text")
		if sec == nil {
			t.Fatalf("elf %s missing .text", binPath)
		}
		syms, err := f.Symbols()
		if err != nil {
			t.Fatalf("elf symbols: %v", err)
		}
		textStart, textEnd := sec.Addr, sec.Addr+sec.Size
		var entries []symEntry
		for _, s := range syms {
			if s.Value >= textStart && s.Value < textEnd {
				entries = append(entries, symEntry{addr: s.Value, name: s.Name})
			}
		}
		db, dc := collect(entries, textEnd)
		return db, sec.Size, dc
	}
	t.Skipf("unsupported binary format for __text size inspection: %s", binPath)
	return 0, 0, 0
}

// TestE2E_CoroStructuralSizeBudgetGate is the Layer-3 real-binary structural
// size gate compiling a multi-package stdlib program (net/http + encoding/json
// + reflect + maps + slices) at -O2 and enforcing hard regressions ceilings:
//  1. Dual-body $resume share of __text <= 8.0% (preventing full-body $resume bloat).
//  2. Max __llgo.coro.ensureFrame calls in any single emitted LLVM IR function <= 2
//     (preventing regression back to O(S*V) per-site ensureFrame duplication).
func TestE2E_CoroStructuralSizeBudgetGate(t *testing.T) {
	t.Parallel()
	spec, _ := requireNativeToolchain(t)
	drv := sharedTestDriver(t)

	const src = `package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
)

type cfg struct {
	Host string ` + "`json:\"host\"`" + `
	Port int    ` + "`json:\"port\"`" + `
}

func main() {
	var c cfg
	_ = json.Unmarshal([]byte(` + "`{\"host\":\"localhost\",\"port\":80}`" + `), &c)
	_ = reflect.TypeOf(c).NumField()
	keys := slices.Sorted(maps.Keys(map[string]int{"b": 2, "a": 1}))
	req, _ := http.NewRequest("GET", "http://example.com", nil)
	if req != nil && len(keys) > 0 && c.Port < 0 {
		resp, err := http.DefaultClient.Do(req)
		if err == nil && resp != nil {
			_ = resp.Body.Close()
		}
		fmt.Println(keys[0], c.Host)
	}
}
`
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", "module example.com/sizebudget\n\ngo 1.24\n")
	writeTestFile(t, dir, "main.go", src)
	outBin := filepath.Join(t.TempDir(), "sizebudget-app")

	// 1. Check structural O(S+V) ensureFrame ceiling across all compiled IR modules.
	arts, _, err := drv.InspectPackages(context.Background(), build.Config{
		Dir:      dir,
		Target:   spec,
		OptLevel: build.OptO2,
	}, false, ".")
	if err != nil {
		t.Fatalf("InspectPackages(-O2): %v", err)
	}
	maxEF := 0
	maxEFSym := ""
	for _, art := range arts {
		if art == nil || art.IR == "" {
			continue
		}
		mod := parseIRModule(art.IR)
		for _, name := range mod.order {
			n := strings.Count(mod.funcs[name].raw, "__llgo.coro.ensureFrame")
			if n > maxEF {
				maxEF = n
				maxEFSym = name
			}
		}
	}
	if maxEF > 1 {
		t.Fatalf("max __llgo.coro.ensureFrame calls in a single IR function = %d (%s), want <= 1 (O(S+V) hub violated)", maxEF, maxEFSym)
	}

	// 2. Link native -O2 binary and verify dual-body $resume share of __text <= 8.0%.
	if _, err := drv.Build(context.Background(), build.Config{
		Dir:        dir,
		OutputPath: outBin,
		Target:     spec,
		Mode:       build.ModeExe,
		OptLevel:   build.OptO2,
	}, "."); err != nil {
		t.Fatalf("Build(-O2): %v", err)
	}
	dualBytes, textBytes, dualFuncs := dualResumeShareOfText(t, outBin)
	if textBytes == 0 {
		t.Fatal("linked binary reported empty __text section")
	}
	sharePct := 100.0 * float64(dualBytes) / float64(textBytes)
	t.Logf("structural size gate: __text=%d B, dual $resume=%d B (%d funcs, %.2f%%), maxEnsureFrame=%d (%s)",
		textBytes, dualBytes, dualFuncs, sharePct, maxEF, maxEFSym)
	if sharePct > 8.0 {
		t.Fatalf("dual-body $resume share of __text = %.2f%% (%d/%d B), want <= 8.0%%", sharePct, dualBytes, textBytes)
	}
}
