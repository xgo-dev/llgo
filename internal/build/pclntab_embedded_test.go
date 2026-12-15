package build

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	buildfuncinfo "github.com/xgo-dev/llgo/internal/build/funcinfo"
	"github.com/xgo-dev/llgo/internal/crosscompile"
	"github.com/xgo-dev/llgo/internal/lto"
	"github.com/xgo-dev/llgo/internal/optlevel"
	"github.com/xgo-dev/llgo/internal/pclnmap"
	"github.com/xgo-dev/llgo/internal/pclnpost"
	llssa "github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llvm"
)

func TestEmbeddedPCLNPruningScope(t *testing.T) {
	t.Setenv("LLGO_PCLNPOST", "1")
	for _, tc := range []struct {
		name                 string
		goos, goarch, target string
		mode                 PCLNMode
		buildMode            BuildMode
		sites, want          bool
	}{
		{"linux", "linux", "amd64", "", PCLNEmbedded, BuildModeExe, true, true},
		{"darwin", "darwin", "arm64", "", PCLNEmbedded, BuildModeExe, true, true},
		{"external", "linux", "amd64", "", PCLNExternal, BuildModeExe, true, false},
		{"none", "linux", "amd64", "", PCLNNone, BuildModeExe, true, false},
		{"shared", "linux", "amd64", "", PCLNEmbedded, BuildModeCShared, true, false},
		{"named target", "linux", "amd64", "custom", PCLNEmbedded, BuildModeExe, true, false},
		{"no sites", "linux", "amd64", "", PCLNEmbedded, BuildModeExe, false, false},
		{"32-bit", "linux", "386", "", PCLNEmbedded, BuildModeExe, true, false},
		{"windows", "windows", "amd64", "", PCLNEmbedded, BuildModeExe, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &context{buildConf: &Config{
				Goos: tc.goos, Goarch: tc.goarch, Target: tc.target,
				PCLNMode: tc.mode, BuildMode: tc.buildMode,
				LinkOptions: LinkOptions{DWARF: DWARFOmit},
			}, linkRuntimeSites: &tc.sites, crossCompile: crosscompile.Export{}}
			if got := canPruneEmbeddedPCLN(ctx); got != tc.want {
				t.Fatalf("eligible = %v, want %v", got, tc.want)
			}
			if tc.want {
				t.Setenv("LLGO_PCLNPOST", "0")
				if canPruneEmbeddedPCLN(ctx) {
					t.Fatal("PCLNPOST escape hatch was ignored")
				}
			}
		})
	}
}

func TestRewriteEmbeddedPCLNIRRemapsAllTables(t *testing.T) {
	ir, data := embeddedPCLNFixture(t)
	// The metadata relink must retain the root-scan exclusion.
	lines := strings.Split(ir, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "@") && strings.Contains(line, " constant [") {
			lines[i] = strings.Replace(line, ", align ", ", section \"llgo_gc_noscan\", align ", 1)
		}
	}
	ir = strings.Join(lines, "\n")
	data.EntrySites = []pclnmap.Site{{PCOffset: 16, ID: funcInfoSymbolID("main.live")}}
	pruned, err := pclnmap.Prune(data)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "entry.ll")
	if err := os.WriteFile(path, []byte(ir), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rewriteEmbeddedPCLNIR(path, pruned); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ir = string(raw)
	if strings.Count(ir, `section "llgo_gc_noscan"`) < 6 {
		t.Fatal("metadata relink lost root-scan exclusions", ir)
	}
	for _, forbidden := range []string{"DeadOnly2420", "/dead", ".unpruned"} {
		if strings.Contains(ir, forbidden) {
			t.Fatalf("rewritten entry retains %q", forbidden)
		}
	}
	for _, expected := range []string{
		"@__llgo_funcinfo_count = global i64 1",
		"@__llgo_pcline_count = global i64 0",
		"@__llgo_funcinfo_symbol_index_count = hidden global i64 1",
		`@"__llgo_funcinfo_table$data" = private unnamed_addr constant [1 x`,
		`@"__llgo_pcline_table$data" = private unnamed_addr constant [0 x`,
	} {
		if !strings.Contains(ir, expected) {
			t.Fatalf("rewritten entry is missing %q:\n%s", expected, ir)
		}
	}
}

func embeddedPCLNFixture(t *testing.T) (string, pclnmap.Data) {
	t.Helper()
	t.Setenv("LLGO_PCLNPOST", "1")
	prog := llssa.NewProgram(nil)
	defer prog.Dispose()
	prog.EnableFuncInfoSites(true)
	pkg := prog.NewPackage("main", "main")
	defer pkg.Module().Dispose()
	ctx := &context{prog: prog, buildConf: &Config{
		Goos: "linux", Goarch: "amd64", BuildMode: BuildModeExe, PCLNMode: PCLNEmbedded,
	}}
	emitFuncInfoTable(ctx, pkg, []funcInfoRecord{
		{symbol: "main.dead", name: "main.DeadOnly2420", file: "/dead/file.go", line: 10},
		{symbol: "main.live", name: "main.Live", file: "/src/main.go", line: 20},
	}, []pcLineRecord{{id: 7, symbol: "main.dead", file: "/dead/site.go", line: 11}})
	return pkg.String(), *ctx.pclnEmbedded
}

func TestEmbeddedPCLNPublication(t *testing.T) {
	ir, original := embeddedPCLNFixture(t)
	initial := pclnpost.ExternalAnalysis{PointerSize: original.PointerSize, TextEnd: 4096,
		EntrySites: []pclnpost.ExternalSite{{PCOffset: 16, ID: funcInfoSymbolID("main.live")}}}
	for _, stage := range []string{"success", "disabled", "unchanged", "initial analysis", "initial join", "mkdir", "IR", "compile", "link", "final analysis", "final join", "liveness", "shared liveness", "shared growth", "publish"} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			output := filepath.Join(dir, "app")
			if err := os.WriteFile(output, []byte("original-valid-image"), 0o700); err != nil {
				t.Fatal(err)
			}
			plan := &mainLinkPlan{embeddedPCLN: &original, entryIR: ir, linkInputs: []string{"old-entry.o", "go-packages.a"}}
			if stage == "shared liveness" || stage == "shared growth" {
				plan.entryIR += `
@__llgo_funcinfo_entry_reserve = private constant [4096 x i8] zeroinitializer, section "__DATA,__llgo_fie,regular,live_support"
`
			}
			if stage == "disabled" {
				plan.embeddedPCLN = nil
			}
			if stage == "IR" {
				plan.entryIR = "invalid IR"
			}
			if stage == "mkdir" {
				output = filepath.Join(dir, "absent", "app")
			}
			linked := false
			fail := errors.New("injected tool failure")
			linker := embeddedPCLNLinker{
				analyze: func(path string) (pclnpost.ExternalAnalysis, error) {
					a := initial
					if path != output && stage == "shared growth" {
						a.TextEnd = 1 << 28
					}
					if (path == output && stage == "initial analysis") || (path != output && stage == "final analysis") {
						return a, fail
					}
					if (path == output && stage == "initial join") || (path != output && stage == "final join") {
						a.EntrySites = nil
					}
					if stage == "unchanged" || (path != output && (stage == "liveness" || stage == "shared liveness")) {
						a.EntrySites = append(slices.Clone(a.EntrySites), pclnpost.ExternalSite{PCOffset: 32, ID: funcInfoSymbolID("main.dead")})
						a.PCLineSites = []pclnpost.ExternalSite{{PCOffset: 33, ID: 7, OwnerSymbol: "main.dead"}}
					}
					return a, nil
				},
				compile: func(path, object string) error {
					if stage == "compile" {
						return fail
					}
					raw, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					if strings.Contains(string(raw), "DeadOnly2420") {
						t.Fatal("compiler received dead metadata")
					}
					return os.WriteFile(object, []byte("compact-entry"), 0o600)
				},
				link: func(candidate string, inputs []string) error {
					linked = true
					if len(inputs) != 2 || inputs[1] != "go-packages.a" || inputs[0] == "old-entry.o" {
						t.Fatalf("link inputs = %v", inputs)
					}
					if stage == "link" {
						return fail
					}
					return os.WriteFile(candidate, []byte("verified-compact-image"), 0o700)
				},
				publish: func(candidate, dest string) error {
					if stage == "publish" {
						return fail
					}
					return replaceFile(candidate, dest)
				},
			}
			err := pruneEmbeddedPCLNWith(plan, output, true, linker)
			wantError := stage != "success" && stage != "disabled" && stage != "unchanged" && stage != "shared liveness" && stage != "shared growth"
			if (err != nil) != wantError {
				t.Fatalf("error = %v, want failure %v", err, wantError)
			}
			if stage == "mkdir" {
				return
			}
			raw, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			want := "original-valid-image"
			if stage == "success" {
				want = "verified-compact-image"
			}
			if string(raw) != want {
				t.Fatalf("published %q, want %q", raw, want)
			}
			if (stage == "disabled" || stage == "unchanged") && linked {
				t.Fatal("unnecessary second link")
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("staged files leaked: %v, %v", entries, err)
			}
		})
	}
}

func TestEmbeddedPCLNRejectsMalformedIR(t *testing.T) {
	ir, data := embeddedPCLNFixture(t)
	for _, name := range []string{funcInfoDataSymbol, pcLineDataSymbol, funcInfoStringsDataSymbol, funcInfoStringOffsetsDataSymbol, funcInfoHashDataSymbol, funcInfoSymbolIndexDataSymbol, funcInfoCountSymbol, pcLineCountSymbol, funcInfoStringCountSymbol, funcInfoSymbolIndexCountSymbol, funcInfoHashMaskSymbol} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "entry.ll")
			raw := strings.ReplaceAll(ir, name, name+"_absent")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := rewriteEmbeddedPCLNIR(path, data); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("error = %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != raw {
				t.Fatalf("failed rewrite changed input: %v", err)
			}
		})
	}
	if err := rewriteEmbeddedPCLNIR(filepath.Join(t.TempDir(), "missing.ll"), data); err == nil {
		t.Fatal("accepted missing IR")
	}
	analysis := pclnpost.ExternalAnalysis{PointerSize: 4}
	if _, err := linkedPCLNData(data, analysis); err == nil {
		t.Fatal("accepted wrong pointer size")
	}
}

func TestCompileEmbeddedEntryLTO(t *testing.T) {
	for _, mode := range []lto.Mode{lto.Off, lto.Full, lto.Thin} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			ir, object := filepath.Join(dir, "entry.ll"), filepath.Join(dir, "entry.o")
			if err := os.WriteFile(ir, []byte("define i32 @main() { ret i32 0 }"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := &context{buildConf: &Config{Goos: runtime.GOOS, Goarch: runtime.GOARCH, LTO: mode}}
			plan := &mainLinkPlan{}
			if err := compileEmbeddedEntry(ctx, plan, ir, object); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(object); err != nil || info.Size() == 0 {
				t.Fatalf("empty object: %v", err)
			}
			if err := compileEmbeddedEntry(ctx, plan, ir+"missing", object); err == nil {
				t.Fatal("accepted missing input")
			}
			if err := os.WriteFile(ir, []byte("invalid IR"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := compileEmbeddedEntry(ctx, plan, ir, object); err == nil {
				t.Fatal("accepted malformed IR")
			}
		})
	}
}

func TestEmbeddedFuncInfoTypes(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	for _, tc := range []struct {
		name    string
		compact bool
		ids     int
		want    uint8
	}{
		{"wide profile", false, 1, 0},
		{"compact at limit", true, 1 << 16, funcInfoShortIDs},
		{"many string IDs", true, 1<<16 + 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := buildfuncinfo.Table{StringOffsets: make([]uint32, tc.ids)}
			record, layout := embeddedFuncInfoTypes(ctx, table, tc.compact)
			if layout != tc.want {
				t.Fatalf("layout = %d, want %d", layout, tc.want)
			}
			fields := record.StructElementTypes()
			if fields[6] != ctx.Int32Type() || (fields[0] == ctx.Int16Type()) != (layout&funcInfoShortIDs != 0) {
				t.Fatalf("wrong field widths for layout %d", layout)
			}
		})
	}
}

func TestEncodePackedFuncInfo(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	record := buildfuncinfo.EncodedRecord{SymbolPkg: 1, SymbolName: 2, NamePkg: 1, NameName: 2, FileRoot: 3, FileName: 4, Line: buildfuncinfo.EncodedLineWrapper | 17}
	table := buildfuncinfo.Table{
		Records:       []buildfuncinfo.EncodedRecord{record, record, record},
		StringOffsets: make([]uint32, 5),
	}
	table.Records[1].NameName = 0 // a display-name override
	packed, layout := encodeEmbeddedFuncInfo(ctx, table, true)
	if layout&funcInfoPackedRecords == 0 {
		t.Fatal("repeated file paths did not use the packed layout")
	}
	for _, want := range []string{
		"[3 x { i16, i16, i8, i8, i16 }]",
		"{ i16 1, i16 2, i8 0, i8 1, i16 -32751 }",
		"{ i16 1, i16 2, i8 2, i8 1, i16 -32751 }",
		"{ i16 3, i16 4 }",
		"{ i16 1, i16 0 }",
	} {
		if !strings.Contains(packed.String(), want) {
			t.Fatalf("packed funcinfo is missing %q: %s", want, packed)
		}
	}
	table.Records[0].Line = 1 << 15
	if _, layout := encodeEmbeddedFuncInfo(ctx, table, true); layout&funcInfoPackedRecords != 0 {
		t.Fatal("packed layout accepted a source line that would truncate")
	}
}

func TestRewriteEmbeddedPCLNIRCompactsFinalWidths(t *testing.T) {
	ir, data := embeddedPCLNFixture(t)
	path := filepath.Join(t.TempDir(), "entry.ll")
	// A large initial catalog can use wider records than the live catalog.
	// The relink must update the arrays and their layout flag together.
	ir += "\n@__llgo_funcinfo_layout = hidden constant i8 0\n"
	if err := os.WriteFile(path, []byte(ir), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rewriteEmbeddedPCLNIR(path, data); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	m := regexp.MustCompile(`@__llgo_funcinfo_layout = hidden constant i8 (\d+)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("pruned pclntab is missing @__llgo_funcinfo_layout:\n%s", out)
	}
	gotFlags, err := strconv.ParseUint(m[1], 10, 8)
	if err != nil {
		t.Fatal(err)
	}
	wantMask := uint64(funcInfoShortIDs | funcInfoShortOffsets | funcInfoFrontCodedStrings)
	if gotFlags&wantMask != wantMask {
		t.Fatalf("layout flags = %#x, want bits %#x set", gotFlags, wantMask)
	}
	strCount := len(data.Table.StringOffsets)
	wantBlocks := (strCount + buildfuncinfo.FrontCodeBlockSize - 1) / buildfuncinfo.FrontCodeBlockSize
	for _, want := range []string{
		"{ i16, i16, i16, i16, i16, i16, i32 }",
		fmt.Sprintf("@__llgo_funcinfo_string_count = global i64 %d", strCount),
		fmt.Sprintf(`@"__llgo_funcinfo_string_offsets$data" = private unnamed_addr constant [%d x i16]`, wantBlocks),
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("pruned pclntab is missing %q:\n%s", want, out)
		}
	}
}

func TestEncodeEmbeddedFuncInfoStringsFrontCoding(t *testing.T) {
	ctx := llvm.NewContext()
	defer ctx.Dispose()
	var records []buildfuncinfo.Record
	for i := 0; i < 32; i++ {
		records = append(records, buildfuncinfo.Record{
			Symbol: fmt.Sprintf("github.com/xgo-dev/llgo/pkg/subpkg.(*Widget).Handle%02d", i),
			Name:   fmt.Sprintf("github.com/xgo-dev/llgo/pkg/subpkg.(*Widget).Handle%02d", i),
			File:   fmt.Sprintf("/repo/pkg/subpkg/widget_%02d.go", i%4),
			Line:   uint32(i + 1),
		})
	}
	table, err := buildfuncinfo.Encode(records)
	if err != nil {
		t.Fatal(err)
	}
	fcBytes, blockOffs, offType, layout := encodeEmbeddedFuncInfoStrings(ctx, table, true)
	if layout&funcInfoFrontCodedStrings == 0 {
		t.Fatalf("expected front-coded strings to be selected, layout=%#x", layout)
	}
	if layout&funcInfoShortOffsets == 0 || offType != ctx.Int16Type() {
		t.Fatalf("expected short offsets for compact front-coded table, layout=%#x", layout)
	}
	if len(blockOffs) != (len(table.StringOffsets)+buildfuncinfo.FrontCodeBlockSize-1)/buildfuncinfo.FrontCodeBlockSize {
		t.Fatalf("unexpected block offset count: %d", len(blockOffs))
	}
	for id := uint32(0); id < uint32(len(table.StringOffsets)); id++ {
		if got, want := buildfuncinfo.DecodeFrontCodedString(fcBytes, blockOffs, uint32(len(table.StringOffsets)), id), table.String(id); got != want {
			t.Fatalf("id %d: got %q, want %q", id, got, want)
		}
	}
	rawBytes, rawOffs, wideOffType, wideLayout := encodeEmbeddedFuncInfoStrings(ctx, table, false)
	if wideLayout != 0 || wideOffType != ctx.Int32Type() || len(rawBytes) != len(table.Strings) || len(rawOffs) != len(table.StringOffsets) {
		t.Fatalf("wide mode unexpectedly altered string table: layout=%#x", wideLayout)
	}
	// Table where front-coding overhead exceeds raw NUL-terminated bytes must fall back to raw.
	tiny := buildfuncinfo.Table{
		Strings:       []byte{0},
		StringOffsets: []uint32{0},
	}
	tinyBytes, tinyOffs, tinyOffType, tinyLayout := encodeEmbeddedFuncInfoStrings(ctx, tiny, true)
	if tinyLayout&funcInfoFrontCodedStrings != 0 || tinyLayout&funcInfoShortOffsets == 0 || tinyOffType != ctx.Int16Type() {
		t.Fatalf("tiny table did not fall back to short-offset raw strings: layout=%#x", tinyLayout)
	}
	if len(tinyBytes) != len(tiny.Strings) || len(tinyOffs) != len(tiny.StringOffsets) {
		t.Fatalf("tiny fallback changed payload/offsets: got %d/%d, want %d/%d", len(tinyBytes), len(tinyOffs), len(tiny.Strings), len(tiny.StringOffsets))
	}
	// Large table (> 64 KiB payload) falls back to 32-bit offsets.
	bigStr := make([]byte, 1<<16+3)
	for i := 1; i < len(bigStr)-1; i++ {
		bigStr[i] = 'a'
	}
	bigTable := buildfuncinfo.Table{
		Strings:       bigStr,
		StringOffsets: []uint32{0, 1},
	}
	_, _, bigOffType, bigLayout := encodeEmbeddedFuncInfoStrings(ctx, bigTable, true)
	if bigLayout&funcInfoShortOffsets != 0 || bigOffType != ctx.Int32Type() {
		t.Fatalf("oversized string table unexpectedly chose short offsets: layout=%#x", bigLayout)
	}
}

func TestCompactEmbeddedPCLNFrontCodedRuntimeSymbolization(t *testing.T) {
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skip("hosted compact PCLN profile applies to native linux/darwin amd64/arm64")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module pclnfrontcode\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const src = `package main

import (
	"fmt"
	"runtime"
	"strings"
)

//go:noinline
func alphaTargetFrame() (string, string, int) {
	pc, file, line, ok := runtime.Caller(0)
	if !ok {
		panic("Caller failed")
	}
	fn := runtime.FuncForPC(pc)
	if fn == nil {
		panic("FuncForPC nil")
	}
	var pcs [8]uintptr
	n := runtime.Callers(1, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	fr, _ := frames.Next()
	if fr.Function != fn.Name() {
		panic("CallersFrames mismatch: " + fr.Function + " != " + fn.Name())
	}
	return fn.Name(), file, line
}

//go:noinline
func betaCallerFrame() (string, string, int) { return alphaTargetFrame() }

func main() {
	name, file, line := betaCallerFrame()
	if name != "main.alphaTargetFrame" {
		panic("unexpected name: " + name)
	}
	if !strings.HasSuffix(file, "main.go") || line <= 0 {
		panic(fmt.Sprintf("unexpected loc: %s:%d", file, line))
	}
	fmt.Println("FRONT_CODE_OK", name)
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(dir, "pclnfrontcode")
	conf := NewDefaultConf(ModeBuild)
	conf.OptLevel = optlevel.Oz
	conf.LTO = lto.Full
	conf.PCLNMode = PCLNEmbedded
	conf.DebugArtifactMode = DebugArtifactNone
	conf.OutFile = outPath
	if !hostedCompactPCLNProfile(conf) {
		t.Fatal("test config did not activate hostedCompactPCLNProfile")
	}
	prevDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(prevDir) }()
	if _, err := Do([]string{"."}, conf); err != nil {
		t.Fatalf("build compact PCLN executable: %v", err)
	}
	if got := strings.TrimSpace(runBinary(t, outPath)); got != "FRONT_CODE_OK main.alphaTargetFrame" {
		t.Fatalf("runtime symbolization output = %q", got)
	}
}
