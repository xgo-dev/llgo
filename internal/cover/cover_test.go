package cover

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func typeCheckInstrumented(t *testing.T, pkgPath string, files map[string][]byte) {
	t.Helper()
	fset := token.NewFileSet()
	astFiles := make([]*ast.File, 0, len(files))
	for name, src := range files {
		af, err := parser.ParseFile(fset, name, src, parser.AllErrors)
		if err != nil {
			t.Fatalf("parse instrumented %s failed: %v\n%s", name, err, src)
		}
		astFiles = append(astFiles, af)
	}
	conf := types.Config{Importer: importer.Default()}
	if _, err := conf.Check(pkgPath, fset, astFiles, nil); err != nil {
		var dump strings.Builder
		for name, src := range files {
			dump.WriteString("=== " + name + " ===\n")
			dump.Write(src)
		}
		t.Fatalf("typecheck instrumented %s failed: %v\n%s", pkgPath, err, dump.String())
	}
}

func TestInstrumentModesAndControlFlow(t *testing.T) {
	src := `package sample

func Classify(x int, ch chan int) int {
	const (
		low  = 0
		high = 10
	)
	if x < low {
		return -1
	} else if x == low {
		return 0
	} else if x > high {
		return 2
	} else {
		x++
	}

	switch x {
	case 1:
		x += 10
	case 2:
		x += 20
		fallthrough
	case 3:
		x += 30
	case 4:
	default:
		x += 1
	}

	var anyVal any = x
	switch v := anyVal.(type) {
	case int:
		x = v
	default:
		x = 0
	}

	switch {
	}

	select {
	case v := <-ch:
		x += v
	default:
		x += 2
	}

	select {}

outer:
	for i := 0; i < 3; i++ {
		if i == 2 {
			break outer
		}
		x += i
	}

	for _, n := range []int{1, 2} {
		x += n
	}

	goto done
done:
	x += 100

	fn := func(a int) int {
		if a > 0 {
			return a
		}
		return -a
	}
	return fn(x)
}

func Empty() { // trailing comment on brace
}

func _() {
	_ = 1
}
`

	for _, tc := range []struct {
		mode        Mode
		wantCounter string
	}{
		{ModeSet, ".Count[0] = 1;"},
		{ModeCount, ".Count[0]++;"},
		{ModeAtomic, "_cover_atomic_.AddUint32(&"},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			res, err := InstrumentFile("example.com/sample", "sample.go", "example.com/sample/sample.go", []byte(src), tc.mode)
			if err != nil {
				t.Fatalf("InstrumentFile(%s): %v", tc.mode, err)
			}
			if !res.Changed {
				t.Fatal("expected Changed == true")
			}
			if !strings.Contains(string(res.Source), tc.wantCounter) {
				t.Fatalf("missing counter %q in instrumented output:\n%s", tc.wantCounter, res.Source)
			}
			if len(res.Blocks) < 15 {
				t.Fatalf("expected >= 15 basic blocks, got %d", len(res.Blocks))
			}

			// Verify every line position is 1-based and ordered.
			var totalStmts int
			for i, b := range res.Blocks {
				if b.StartLine == 0 || b.StartCol == 0 || b.EndLine < b.StartLine {
					t.Errorf("block %d has invalid range: %+v", i, b)
				}
				totalStmts += int(b.NumStmt)
			}
			if totalStmts < 20 {
				t.Fatalf("expected >= 20 total statements, got %d", totalStmts)
			}

			// Verify instrumented source parses AND type-checks cleanly with stdlib go/types.
			typeCheckInstrumented(t, "example.com/sample", map[string][]byte{
				"sample.go": res.Source,
			})
		})
	}
}

func TestInstrumentMultiFileAndStatementCountAccuracy(t *testing.T) {
	fileA := `package multi

func Add(a, b int) int {
	s := a + b
	return s
}
`
	fileB := `package multi

func Abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
`
	fileTypesOnly := `package multi

type Pair struct {
	A, B int
}
`
	resA, err := InstrumentFile("example.com/multi", "a.go", "example.com/multi/a.go", []byte(fileA), ModeCount)
	if err != nil {
		t.Fatal(err)
	}
	resB, err := InstrumentFile("example.com/multi", "b.go", "example.com/multi/b.go", []byte(fileB), ModeCount)
	if err != nil {
		t.Fatal(err)
	}
	resTypes, err := InstrumentFile("example.com/multi", "types.go", "example.com/multi/types.go", []byte(fileTypesOnly), ModeCount)
	if err != nil {
		t.Fatal(err)
	}

	if resA.VarName == resB.VarName {
		t.Fatalf("multi-file VarName collision: %q", resA.VarName)
	}
	if resTypes.Changed || len(resTypes.Blocks) != 0 {
		t.Fatalf("types-only file should not be instrumented: changed=%v blocks=%d", resTypes.Changed, len(resTypes.Blocks))
	}

	// Add has 1 block with 2 statements: `s := a + b` and `return s`.
	if len(resA.Blocks) != 1 || resA.Blocks[0].NumStmt != 2 {
		t.Fatalf("Add blocks = %+v, want 1 block with 2 stmts", resA.Blocks)
	}
	// Abs has 3 blocks: `if x < 0` (1 stmt), `return -x` (1 stmt), `return x` (1 stmt).
	if len(resB.Blocks) != 3 {
		t.Fatalf("Abs blocks = %+v, want 3 blocks", resB.Blocks)
	}
	var absStmts uint16
	for _, b := range resB.Blocks {
		absStmts += b.NumStmt
	}
	if absStmts != 3 {
		t.Fatalf("Abs total statements = %d, want 3 (blocks=%+v)", absStmts, resB.Blocks)
	}

	typeCheckInstrumented(t, "example.com/multi", map[string][]byte{
		"a.go":     resA.Source,
		"b.go":     resB.Source,
		"types.go": resTypes.Source,
	})
}

func TestModeResolutionAndInternalVisibility(t *testing.T) {
	if m, err := ResolveMode("", false); err != nil || m != ModeSet {
		t.Fatalf("ResolveMode(\"\", false) = (%q, %v), want (set, nil)", m, err)
	}
	if m, err := ResolveMode("", true); err != nil || m != ModeAtomic {
		t.Fatalf("ResolveMode(\"\", true) = (%q, %v), want (atomic, nil)", m, err)
	}
	if _, err := ResolveMode("set", true); err == nil {
		t.Fatal("expected error for -covermode=set with -race")
	}
	if _, err := ResolveMode("bogus", false); err == nil {
		t.Fatal("expected error for bogus -covermode")
	}

	if !IsInternalImportAllowed("example.com/a/b", "example.com/a/internal/x") {
		t.Fatal("expected sibling under example.com/a to access example.com/a/internal/x")
	}
	if IsInternalImportAllowed("example.com/other", "example.com/a/internal/x") {
		t.Fatal("example.com/other must NOT access example.com/a/internal/x")
	}
	if IsInternalImportAllowed("example.com/a", "internal/abi") {
		t.Fatal("user package must NOT access stdlib internal/abi")
	}
}

func TestMergeProfilesSetAndCount(t *testing.T) {
	dir := t.TempDir()
	pA := filepath.Join(dir, "a.out")
	pB := filepath.Join(dir, "b.out")

	rawA := "mode: count\nexample.com/m/x.go:3.1,5.2 2 3\nexample.com/m/x.go:7.1,9.2 1 0\n"
	rawB := "mode: count\nexample.com/m/x.go:3.1,5.2 2 4\nexample.com/m/x.go:7.1,9.2 1 2\n"
	if err := os.WriteFile(pA, []byte(rawA), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pB, []byte(rawB), 0o644); err != nil {
		t.Fatal(err)
	}

	outCount := filepath.Join(dir, "merged_count.out")
	if err := MergeProfiles(ModeCount, []string{pA, pB}, outCount); err != nil {
		t.Fatalf("MergeProfiles(count): %v", err)
	}
	mc, err := ParseProfileFile(outCount)
	if err != nil {
		t.Fatal(err)
	}
	if mc.Mode != ModeCount || len(mc.Blocks) != 2 || mc.Blocks[0].Count != 7 || mc.Blocks[1].Count != 2 {
		t.Fatalf("unexpected merged count profile: %+v", mc)
	}
	cov, tot, pct := mc.Summary()
	if cov != 3 || tot != 3 || pct != 100.0 {
		t.Fatalf("Summary() = (%d, %d, %.1f), want (3, 3, 100.0)", cov, tot, pct)
	}

	outSet := filepath.Join(dir, "merged_set.out")
	if err := MergeProfiles(ModeSet, []string{pA, pB}, outSet); err != nil {
		t.Fatalf("MergeProfiles(set): %v", err)
	}
	ms, err := ParseProfileFile(outSet)
	if err != nil {
		t.Fatal(err)
	}
	if ms.Mode != ModeSet || len(ms.Blocks) != 2 || ms.Blocks[0].Count != 1 || ms.Blocks[1].Count != 1 {
		t.Fatalf("unexpected merged set profile: %+v", ms)
	}
}
