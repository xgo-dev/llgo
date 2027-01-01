package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/internal/ipa"
	"github.com/xgo-dev/llgo/internal/objpcln"
	"github.com/xgo-dev/llgo/internal/sizereport"
)

func writeSizeIPATestApp(t *testing.T) string {
	t.Helper()
	modDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/diagapp\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const src = `package main

type task interface {
	Run() int
}

type fastTaskA struct{ n int }
type fastTaskB struct{ n int }
type slowTaskC struct{ ch chan int }

//go:noinline
func (a fastTaskA) Run() int { return a.n + 1 }

//go:noinline
func (b fastTaskB) Run() int { return b.n + 2 }

//go:noinline
func (c slowTaskC) Run() int { return <-c.ch }

type Box[T comparable] struct {
	Items []T
}

//go:noinline
func (b *Box[T]) Accum(target T) int {
	hits := 0
	for i := 0; i < len(b.Items); i++ {
		if b.Items[i] == target {
			hits++
		}
	}
	return hits
}

//go:noinline
func waitJob(ch chan int) int {
	v := <-ch
	return v + 10
}

//go:noinline
func handleJob(ch chan int, t task) int {
	return waitJob(ch) + t.Run()
}

//go:noinline
func innerPanic(x int) int {
	if x < 0 {
		panic("negative")
	}
	return x * 2
}

//go:noinline
func outerPanic(x int) int {
	return innerPanic(x) + 1
}

//go:noinline
func fastCalc(a, b int) int {
	return a*7 + b*3
}

func main() {
	ch := make(chan int, 2)
	go func() {
		ch <- 5
		ch <- 6
	}()
	r1 := handleJob(ch, fastTaskA{n: 1})
	r2 := handleJob(ch, fastTaskB{n: 2})
	r3 := handleJob(ch, slowTaskC{ch: ch})

	bi := &Box[int]{Items: []int{1, 2, 1}}
	bs := &Box[string]{Items: []string{"a", "b", "a"}}
	bf := &Box[float64]{Items: []float64{1.5, 2.5}}

	total := r1 + r2 + r3 + bi.Accum(1) + bs.Accum("a") + bf.Accum(1.5) + outerPanic(3) + fastCalc(4, 5)
	if total == 0 {
		println("zero")
	}
}
`
	if err := os.WriteFile(filepath.Join(modDir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return modDir
}

func TestCLISizeWhyTextAndJSON(t *testing.T) {
	t.Setenv("LLGOENV", "off")
	modDir := writeSizeIPATestApp(t)
	cacheDir := sharedCmdCache(t)

	// 1. `llgo size --why` (text) on real compiled binary.
	var out, errBuf bytes.Buffer
	code := runCLI([]string{
		"size", "-C", modDir, "-cache-dir=" + cacheDir, "--why", "--top=20", ".",
	}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo size --why exited %d: %s", code, errBuf.String())
	}
	txt := out.String()
	for _, want := range []string{
		"llgo size:",
		"Sections by Category:",
		"Top Sections:",
		"Top Packages",
		"Top Symbols",
		"Coroutine Split Attribution:",
		"Generic Instantiation Footprint:",
		"Metadata Breakdown:",
		"reach:",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("llgo size --why text missing %q:\n%s", want, txt)
		}
	}

	// 2. `llgo size --why --json` structured output verification.
	out.Reset()
	errBuf.Reset()
	code = runCLI([]string{
		"size", "-C", modDir, "-cache-dir=" + cacheDir, "--why", "--json", "--top=0", "--pkg=main", ".",
	}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo size --why --json exited %d: %s", code, errBuf.String())
	}
	var view sizeDiagView
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal llgo size --why --json: %v\n%s", err, out.String())
	}
	if view.Version != 1 || !view.Why || view.FileSize == 0 || view.Total.Code == 0 {
		t.Fatalf("unexpected size view header: version=%d why=%v file=%d code=%d",
			view.Version, view.Why, view.FileSize, view.Total.Code)
	}
	if len(view.Sections) == 0 || len(view.Categories) == 0 {
		t.Fatalf("expected non-empty sections and categories")
	}
	if len(view.Packages) == 0 || view.Packages[0].Name != "main" {
		t.Fatalf("expected filtered main package, got %+v", view.Packages)
	}
	if view.WhyDetails == nil {
		t.Fatal("expected non-nil why_details")
	}
	// Verify reachability chain from main on a user symbol.
	foundReach := false
	for _, s := range view.Symbols {
		if strings.Contains(s.Name, "handleJob") && len(s.ReachChain) > 0 && strings.Contains(strings.Join(s.ReachChain, " -> "), "main.main") {
			foundReach = true
			break
		}
	}
	if !foundReach {
		t.Errorf("expected handleJob symbol with reach chain from main.main in %+v", view.Symbols)
	}
	// Verify coroutine split attribution links to IPA SuspendChain.
	if view.WhyDetails.Coro.SplitFuncCount == 0 || view.WhyDetails.Coro.TotalSplitBytes == 0 {
		t.Errorf("expected non-zero coroutine split attribution, got %+v", view.WhyDetails.Coro)
	}
	foundCoroChain := false
	for _, cf := range view.WhyDetails.Coro.TopFunctions {
		if strings.Contains(cf.BaseSymbol, "handleJob") || strings.Contains(cf.BaseSymbol, "waitJob") {
			if len(cf.SuspendChain) > 0 {
				foundCoroChain = true
				break
			}
		}
	}
	if !foundCoroChain {
		t.Errorf("expected handleJob/waitJob coroutine split entry with IPA SuspendChain, got %+v", view.WhyDetails.Coro.TopFunctions)
	}
	// Verify generic instantiation grouping spots Box[...].Accum monomorphizations.
	foundGeneric := false
	for _, grp := range view.WhyDetails.Generics.Groups {
		if strings.Contains(grp.Base, "Box[...]") && grp.Count >= 2 {
			foundGeneric = true
			break
		}
	}
	if !foundGeneric {
		t.Errorf("expected Box[...] generic group with >= 2 instances, got %+v", view.WhyDetails.Generics.Groups)
	}
	if view.WhyDetails.Metadata.Caps == nil {
		t.Errorf("expected IPA caps in metadata breakdown")
	}
}

func TestCLIIPAWhyTextAndJSON(t *testing.T) {
	t.Setenv("LLGOENV", "off")
	modDir := writeSizeIPATestApp(t)
	cacheDir := sharedCmdCache(t)

	// 1. `llgo ipa --why` (text) with default entry package + taint hubs + iface devirt.
	var out, errBuf bytes.Buffer
	code := runCLI([]string{
		"ipa", "-C", modDir, "-cache-dir=" + cacheDir, "--why", ".",
	}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo ipa --why exited %d: %s", code, errBuf.String())
	}
	txt := out.String()
	for _, want := range []string{
		"llgo ipa: main",
		"Top MaySuspend Taint Roots:",
		"Interface Call Devirtualization:",
		"main.handleJob",
		"MaySuspend:",
		"main.outerPanic",
		"MayPanic:",
		"main.innerPanic",
		"main.fastCalc",
		"PkgInternal",
		"polymorphic",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("llgo ipa --why text missing %q:\n%s", want, txt)
		}
	}

	// 2. `llgo ipa --why --func handleJob --format=json` structured output.
	out.Reset()
	errBuf.Reset()
	code = runCLI([]string{
		"ipa", "-C", modDir, "-cache-dir=" + cacheDir, "--why", "--func=handleJob", "--format=json", ".",
	}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo ipa --why --format=json exited %d: %s", code, errBuf.String())
	}
	var view ipaDiagView
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("unmarshal llgo ipa --why --format=json: %v\n%s", err, out.String())
	}
	if view.Version != 1 || !view.Why || view.EntryPackage != "main" {
		t.Fatalf("unexpected ipa view header: %+v", view)
	}
	if len(view.TaintRoots) == 0 {
		t.Fatal("expected non-empty MaySuspend taint roots")
	}
	if len(view.Functions) == 0 {
		t.Fatal("expected main.handleJob in matched functions")
	}
	fn := view.Functions[0]
	if fn.Sym != "main.handleJob" || !fn.MaySuspend || len(fn.SuspendChain) == 0 || len(fn.ReachChain) == 0 {
		t.Fatalf("unexpected handleJob diag: %+v", fn)
	}
	if len(fn.IfaceCalls) == 0 || fn.IfaceCalls[0].Dispatch != "polymorphic" || len(fn.IfaceCalls[0].Targets) != 3 {
		t.Fatalf("expected polymorphic iface call with 3 receivers on handleJob, got %+v", fn.IfaceCalls)
	}

	// 3. Attribute filter verification (--attr PkgInternal and --attr MayPanic).
	out.Reset()
	errBuf.Reset()
	code = runCLI([]string{
		"ipa", "-C", modDir, "-cache-dir=" + cacheDir, "--why", "--pkg=main", "--attr=PkgInternal", "--json", ".",
	}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("llgo ipa --attr=PkgInternal exited %d: %s", code, errBuf.String())
	}
	var pkgIntView ipaDiagView
	if err := json.Unmarshal(out.Bytes(), &pkgIntView); err != nil {
		t.Fatalf("unmarshal PkgInternal json: %v", err)
	}
	foundFastCalc := false
	for _, f := range pkgIntView.Functions {
		if !f.PkgInternal {
			t.Errorf("function %s returned by --attr=PkgInternal has PkgInternal=false", f.Sym)
		}
		if f.Sym == "main.fastCalc" {
			foundFastCalc = true
		}
	}
	if !foundFastCalc {
		t.Errorf("expected main.fastCalc in --attr=PkgInternal results: %+v", pkgIntView.Functions)
	}
}

func TestSizeWindowsPEPCLNFallbackAndFlags(t *testing.T) {
	// Simulate an lld-link Windows PE executable: valid PE sections with 0 COFF
	// symbols, paired with an embedded .llgo_pcln table and IPA diagnostics.
	rep := &sizereport.Report{
		Binary:   "app.exe",
		Format:   "pe",
		Level:    sizereport.LevelPackage,
		FileSize: 4096,
		Total:    sizereport.Module{Code: 1000, ROData: 256, Data: 64, BSS: 128},
		Modules: map[string]*sizereport.Module{
			"(unknown .text)":  {Name: "(unknown .text)", Code: 1000},
			"(unknown .rdata)": {Name: "(unknown .rdata)", ROData: 256},
			"(unknown .data)":  {Name: "(unknown .data)", Data: 64},
			"(unknown .bss)":   {Name: "(unknown .bss)", BSS: 128},
		},
		Sections: []sizereport.Section{
			{Name: ".text", Category: sizereport.CatText, Size: 1000, Alloc: true},
			{Name: ".rdata", Category: sizereport.CatROData, Size: 256, Alloc: true},
			{Name: ".llgo_pcln", Category: sizereport.CatPCLN, Size: 192, Alloc: true},
			{Name: ".bss", Category: sizereport.CatBSS, Size: 128, Alloc: true},
			{Name: ".data", Category: sizereport.CatData, Size: 64, Alloc: true},
		},
	}
	pcln := &objpcln.SymbolTable{
		Entries: []objpcln.SymbolEntry{
			{LinkedPC: 0x1000, FnSize: 120, Payload: &objpcln.DecodedPayload{GoName: "main.main"}},
			{LinkedPC: 0x1100, FnSize: 300, Payload: &objpcln.DecodedPayload{GoName: "main.handleJob"}},
			{LinkedPC: 0x1300, FnSize: 96, Flags: objpcln.FlagWrapper, Payload: &objpcln.DecodedPayload{GoName: "main.handleJob"}},
			{LinkedPC: 0x1400, FnSize: 180, Payload: &objpcln.DecodedPayload{GoName: "main.(*Box[int]).Accum"}},
			{LinkedPC: 0x1500, FnSize: 210, Payload: &objpcln.DecodedPayload{GoName: "main.(*Box[string]).Accum"}},
			{LinkedPC: 0x1600, FnSize: 94, Payload: &objpcln.DecodedPayload{GoName: "runtime.gopark"}},
		},
	}
	diag := &ipa.ProgramDiag{
		Pkgs: map[string]*ipa.PkgDiag{
			"main": {PkgPath: "main", Reachable: true, FuncCount: 4, SuspendCount: 2, ReachChain: []string{"main [entry]"}},
		},
		Funcs: map[string]*ipa.FuncDiag{
			"main.handleJob": {
				Sym:          "main.handleJob",
				PkgPath:      "main",
				Reachable:    true,
				MaySuspend:   true,
				ReachChain:   []string{"main.main [entry]", "main.handleJob [calls]"},
				SuspendChain: []string{"fn:main.handleJob [call:runtime.gopark]", "fn:runtime.gopark [local-suspend]"},
			},
			"(*main.Box[int]).Accum": {
				Sym:        "(*main.Box[int]).Accum",
				PkgPath:    "main",
				Reachable:  true,
				ReachChain: []string{"main.main [entry]", "(*main.Box[int]).Accum [calls]"},
			},
		},
	}
	srPkgs := []sizereport.Package{
		{Path: "main", Module: "example.com/winapp"},
		{Path: "runtime", Module: "std"},
	}

	// 1. Package-level filtered view with --why --top=0 (unlimited).
	fl := &sizeCLIFlags{why: true, top: 0, pkgPat: "main"}
	view := buildSizeDiagView(rep, "main", "main", sizereport.LevelPackage, srPkgs, fl, diag, pcln)
	if len(view.Packages) != 1 || view.Packages[0].Name != "main" || view.Packages[0].Code != 906 {
		t.Fatalf("PE PCLN package synthesis = %+v, want single main bucket with 906 code bytes", view.Packages)
	}
	if len(view.Sections) != 5 {
		t.Fatalf("-top=0 expected all 5 sections, got %d", len(view.Sections))
	}
	if view.WhyDetails == nil || view.WhyDetails.Coro.SplitFuncCount != 1 || view.WhyDetails.Coro.SingleBodyBytes != 96 {
		t.Fatalf("PE PCLN coro split attribution = %+v", view.WhyDetails)
	}
	if len(view.WhyDetails.Coro.TopFunctions) != 1 || len(view.WhyDetails.Coro.TopFunctions[0].SuspendChain) == 0 {
		t.Fatalf("PE PCLN coro top func missing SuspendChain: %+v", view.WhyDetails.Coro.TopFunctions)
	}
	if view.WhyDetails.Generics.GroupCount != 1 || view.WhyDetails.Generics.InstanceCount != 2 {
		t.Fatalf("PE PCLN generics = %+v, want GroupCount=1 InstanceCount=2", view.WhyDetails.Generics)
	}
	// Verify PCLN method name main.(*Box[int]).Accum resolves IPA ReachChain via lookupFuncDiag.
	var foundBoxReach bool
	for _, s := range view.Symbols {
		if s.Name == "main.(*Box[int]).Accum" && len(s.ReachChain) > 0 {
			foundBoxReach = true
		}
	}
	if !foundBoxReach {
		t.Fatalf("expected PCLN method main.(*Box[int]).Accum to resolve IPA ReachChain: %+v", view.Symbols)
	}

	// 2. Module-level synthesis + exact -top=2 truncation on sections & buckets.
	flMod := &sizeCLIFlags{why: false, top: 2}
	modView := buildSizeDiagView(rep, "main", "main", sizereport.LevelModule, srPkgs, flMod, nil, pcln)
	if len(modView.Sections) != 2 {
		t.Fatalf("-top=2 expected exactly 2 sections, got %d", len(modView.Sections))
	}
	if len(modView.Packages) != 2 || modView.Packages[0].Name != "example.com/winapp" {
		t.Fatalf("PE PCLN module synthesis = %+v, want example.com/winapp first", modView.Packages)
	}

	// 3. Passing -why with a pre-built binary path must fail with clear exit 2 error.
	t.Setenv("LLGOENV", "off")
	exePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	code := runCLI([]string{"size", "--why", exePath}, nil, &out, &errBuf)
	if code != 2 || !strings.Contains(errBuf.String(), "-why requires Go source packages") {
		t.Fatalf("llgo size --why <binary> = (code=%d, stderr=%q), want exit 2 clear error", code, errBuf.String())
	}
}
