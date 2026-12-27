package goroot

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckExpectedErrorsScopesPackageClauseAliasesAndRecovery(t *testing.T) {
	guardTestTimeout(t)
	tests := []struct {
		name   string
		src    string
		output func(string) string
		wantOK bool
	}{
		{
			name: "missing package with clause regex and expectSemi recovery",
			src:  "// comment\ntype MyInt int32 // ERROR \"package statement must be first|package clause\"\n",
			output: func(f string) string {
				return f + ":2: expected 'package', found 'type'\n" + f + ":2: expected ';', found int32\n"
			},
			wantOK: true,
		},
		{
			name: "missing package matching raw package word",
			src:  "func main() { // ERROR \"package\"\n}\n",
			output: func(f string) string {
				return f + ":1: expected 'package', found 'func'\n" + f + ":1: expected ';', found '('\n"
			},
			wantOK: true,
		},
		{
			name: "malformed package name literal percent",
			src:  "// comment\npackage% // ERROR \"unexpected %|package name must be an identifier\"\n",
			output: func(f string) string {
				return f + ":2: expected 'IDENT', found '%'\n" + f + ":2: expected ';', found 'EOF'\n"
			},
			wantOK: true,
		},
		{
			name: "malformed package name rejects printf verb corruption",
			src:  "package% // ERROR \"unexpected %\"\n",
			output: func(f string) string {
				return f + ":1: expected 'IDENT', found '%!(MISSING)'\n"
			},
			wantOK: false,
		},
		{
			name: "non-package line does not match package name alias",
			src:  "package p\nvar _ = 0 // ERROR \"unexpected %\"\n",
			output: func(f string) string {
				return f + ":2: expected 'IDENT', found '%'\n"
			},
			wantOK: false,
		},
		{
			name: "existing package header rejects missing-package alias on later line",
			src:  "package p\ntype MyInt int32 // ERROR \"package clause\"\n",
			output: func(f string) string {
				return f + ":2: expected 'package', found 'type'\n"
			},
			wantOK: false,
		},
		{
			name: "package clause recovery rejects second expectSemi on same line",
			src:  "func main() { // ERROR \"package\"\n}\n",
			output: func(f string) string {
				return f + ":1: expected 'package', found 'func'\n" + f + ":1: expected ';', found '('\n" + f + ":1: expected ';', found ')'\n"
			},
			wantOK: false,
		},
		{
			name: "package clause recovery rejects unrelated error on same line",
			src:  "type MyInt int32 // ERROR \"package clause\"\n",
			output: func(f string) string {
				return f + ":1: expected 'package', found 'type'\n" + f + ":1: undefined: extra\n"
			},
			wantOK: false,
		},
		{
			name: "package clause recovery rejects expectSemi on different line",
			src:  "type MyInt int32 // ERROR \"package clause\"\nvar x int\n",
			output: func(f string) string {
				return f + ":1: expected 'package', found 'type'\n" + f + ":2: expected ';', found 'EOF'\n"
			},
			wantOK: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "case.go")
			if err := os.WriteFile(file, []byte(tt.src), 0o644); err != nil {
				t.Fatal(err)
			}
			err := checkExpectedErrors(tt.output(file), file, "case.go")
			if tt.wantOK && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tt.wantOK && err == nil {
				t.Fatal("expected checkExpectedErrors to fail")
			}
		})
	}
}
