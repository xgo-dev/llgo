package targetlower_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"testing"

	"github.com/xgo-dev/llgo/internal/rtcontract"
)

func extractSwitchSymCases(t *testing.T, filePath string, funcNames map[string]bool) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", filePath, err)
	}
	found := make(map[string]bool)
	seenFuncs := make(map[string]bool)
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !funcNames[fn.Name.Name] {
			continue
		}
		seenFuncs[fn.Name.Name] = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			sw, ok := n.(*ast.SwitchStmt)
			if !ok {
				return true
			}
			tag, ok := sw.Tag.(*ast.Ident)
			if !ok || tag.Name != "sym" {
				return true
			}
			for _, stmt := range sw.Body.List {
				cc, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				for _, expr := range cc.List {
					lit, ok := expr.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						continue
					}
					sym, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatalf("unquote %s: %v", lit.Value, err)
					}
					found[sym] = true
				}
			}
			return true
		})
	}
	for name := range funcNames {
		if !seenFuncs[name] {
			t.Fatalf("%s missing expected function %s", filePath, name)
		}
	}
	return found
}

func extractLowerCallsMemIntrinsics(t *testing.T, filePath string) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", filePath, err)
	}
	want := map[string]bool{
		"runtime.memclrNoHeapPointers": false,
		"runtime.memmove":              false,
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || fn.Name.Name != "lowerCall" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if s, err := strconv.Unquote(lit.Value); err == nil {
				if _, tracked := want[s]; tracked {
					want[s] = true
				}
			}
			return true
		})
	}
	for sym, ok := range want {
		if !ok {
			t.Fatalf("%s lowerCall missing expected direct lowering for %q", filePath, sym)
		}
	}
	return want
}

// TestHardwareIntrinsicParityWithRTContract mechanically verifies 1:1 parity
// between every symbol lowered by TryLowerStdIntrinsic /
// tryLowerRuntimeAtomicIntrinsic (plus memclrNoHeapPointers / memmove in
// lower_calls.go) and rtcontract.HardwareIntrinsicSyms(), preventing future
// drift between lowering and contract tables.
func TestHardwareIntrinsicParityWithRTContract(t *testing.T) {
	lowered := extractSwitchSymCases(t, "intrinsics.go", map[string]bool{
		"TryLowerStdIntrinsic":           true,
		"tryLowerRuntimeAtomicIntrinsic": true,
	})
	for sym := range extractLowerCallsMemIntrinsics(t, "../lower_calls.go") {
		lowered[sym] = true
	}

	registered := make(map[string]bool)
	for _, sym := range rtcontract.HardwareIntrinsicSyms() {
		registered[sym] = true
	}

	var missingFromContract []string
	for sym := range lowered {
		if !registered[sym] {
			missingFromContract = append(missingFromContract, sym)
		}
		if !rtcontract.HasAttr(sym, rtcontract.AttrLowerIntrinsic) {
			t.Errorf("lowered intrinsic %q missing AttrLowerIntrinsic in rtcontract", sym)
		}
	}
	var extraInContract []string
	for sym := range registered {
		if !lowered[sym] {
			extraInContract = append(extraInContract, sym)
		}
	}
	slices.Sort(missingFromContract)
	slices.Sort(extraInContract)
	if len(missingFromContract) > 0 {
		t.Errorf("intrinsics lowered in internal/lower/target/intrinsics.go but missing from rtcontract (%d): %v",
			len(missingFromContract), missingFromContract)
	}
	if len(extraInContract) > 0 {
		t.Errorf("intrinsics registered in rtcontract but not lowered in intrinsics.go/lower_calls.go (%d): %v",
			len(extraInContract), extraInContract)
	}
	if len(lowered) < 130 {
		t.Fatalf("unexpectedly small lowered intrinsic count: %d", len(lowered))
	}
}
