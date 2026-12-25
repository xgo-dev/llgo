package directive

import (
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

func TestCgoPreambleCommentsAndDirectiveEdges(t *testing.T) {
	// C block comments across multiple // lines stay flag-only without closing Go comments.
	src := `package p

// /* block comment start
//    still inside block comment
//    #cgo CFLAGS: -DIGNORED_IN_COMMENT
//    end of block comment */
//    /* inline comment */   // line comment
// #cgo CPPFLAGS: -DFOO=1 ${SRCDIR}
// #cgo CFLAGS: ${SRCDIR}/inc "-DMSG=\"hi\"" 'single' esc\ val
// #cgo llgo LDFLAGS: ${llvm-config --link-static --libs core}
import "C"
`
	_, fd := parseTestSource(t, src, "linux", "amd64", ScopeUser)
	if ds := fd.Diagnostics(); len(ds) != 0 {
		t.Fatalf("unexpected diagnostics: %v", ds)
	}
	cgo := fd.CgoFlags()
	if cgo == nil || !cgo.IsFlagOnly() {
		t.Fatalf("expected flag-only CGo flags, got %+v", cgo)
	}
	if !slices.Equal(cgo.CPPFLAGS, []string{"-DFOO=1", "${SRCDIR}"}) {
		t.Fatalf("CPPFLAGS = %v", cgo.CPPFLAGS)
	}
	if !slices.Equal(cgo.CFLAGS, []string{"${SRCDIR}/inc", `-DMSG="hi"`, "single", "esc val"}) {
		t.Fatalf("CFLAGS = %v", cgo.CFLAGS)
	}
	if len(cgo.LLVMConfigCalls) != 1 || cgo.LLVMConfigCalls[0].LinkMode != "--link-static" {
		t.Fatalf("LLVMConfigCalls = %+v", cgo.LLVMConfigCalls)
	}

	// Nil comment group is a no-op.
	var emptyFlags CgoFlags
	parseCgoPreamble(nil, nil, "linux", "amd64", &emptyFlags, nil)

	// Negative directive edge cases.
	errCases := []struct {
		name string
		src  string
	}{
		{"empty_cgo", "package p\n// #cgo\nimport \"C\"\n"},
		{"missing_verb", "package p\n// #cgo : -O2\nimport \"C\"\n"},
		{"nested_expansion_in_llvm_config", "package p\n// #cgo llgo llvm-config: ${SRCDIR}\nimport \"C\"\n"},
		{"empty_expansion", "package p\n// #cgo llgo CFLAGS: ${   }\nimport \"C\"\n"},
		{"conflicting_link_modes_in_expansion", "package p\n// #cgo llgo LDFLAGS: ${llvm-config --link-static --link-shared core}\nimport \"C\"\n"},
		{"unclosed_quote_in_args", "package p\n// #cgo CFLAGS: \"unclosed\nimport \"C\"\n"},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			_, fd := parseTestSource(t, tc.src, "linux", "amd64", ScopeUser)
			if len(fd.Diagnostics()) == 0 || fd.Diagnostics()[0].Code != "LLGO0110" {
				t.Fatalf("%s: expected LLGO0110, got %+v", tc.name, fd.Diagnostics())
			}
		})
	}
}

func TestCgoTokenizeAndSplitEdges(t *testing.T) {
	// Trailing whitespace, nested braces, quoted strings with escapes inside ${...}, and ${SRCDIR}/sub.
	toks, err := tokenizeCgoArgs(`  -I${SRCDIR}/a "${SRCDIR}/b" ${pkg-config --cflags "foo \"bar\"" 'baz' {x}}  `)
	if err != nil {
		t.Fatalf("tokenizeCgoArgs failed: %v", err)
	}
	if len(toks) != 3 || toks[0].text != "-I${SRCDIR}/a" || toks[1].text != "${SRCDIR}/b" || !toks[2].isExpansion {
		t.Fatalf("unexpected tokens: %+v", toks)
	}

	// Trailing text after ${...} that triggers a scanLiteralToken error.
	if _, err := tokenizeCgoArgs(`${SRCDIR}/"unclosed`); err == nil {
		t.Fatal("expected unclosed quote error after ${SRCDIR}/")
	}
	if _, err := tokenizeCgoArgs(`-D"unfinished\`); err == nil {
		t.Fatal("expected unfinished escape in double-quoted literal")
	}
	if _, err := tokenizeCgoArgs(`-Dfoo\`); err == nil {
		t.Fatal("expected unfinished escape at end of literal")
	}
	if _, err := tokenizeCgoArgs(`-I${SRCDIR`); err == nil {
		t.Fatal("expected unclosed brace error inside literal")
	}
	if err := validateEmbeddedExpansions(`-I${SRCDIR`); err == nil {
		t.Fatal("expected validateEmbeddedExpansions error on unclosed brace")
	}
	if err := validateEmbeddedExpansions(`-I${SRCDIR}/ok`); err != nil {
		t.Fatalf("unexpected error on valid ${SRCDIR}: %v", err)
	}

	// splitCgoQuoted exercises double quotes, escapes, single quotes, trailing whitespace, and errors.
	got, err := splitCgoQuoted(`  llvm-config "--flag=\"v\"" 'single' esc\ arg  `)
	if err != nil {
		t.Fatalf("splitCgoQuoted failed: %v", err)
	}
	if !slices.Equal(got, []string{"llvm-config", `--flag="v"`, "single", "esc arg"}) {
		t.Fatalf("splitCgoQuoted = %q", got)
	}
	for _, bad := range []string{`"unclosed`, `'unclosed`, `"bad\`, `bad\`} {
		if _, err := splitCgoQuoted(bad); err == nil {
			t.Fatalf("splitCgoQuoted(%q) expected error", bad)
		}
	}
}

func TestCgoConstraintsAndDarwinFrameworks(t *testing.T) {
	if !matchCgoConstraints([]string{"unix,!windows,arm64,"}, "darwin", "arm64") {
		t.Fatal("expected unix,!windows,arm64 to match darwin/arm64")
	}
	if matchCgoConstraints([]string{"unix"}, "windows", "amd64") {
		t.Fatal("expected unix not to match windows")
	}
	if !matchCgoClause("!windows,cgo", "linux", "amd64") {
		t.Fatal("expected !windows,cgo to match linux/amd64")
	}
	if matchCgoClause("!linux", "linux", "amd64") {
		t.Fatal("expected !linux not to match linux")
	}
	if matchTag("go1.", "linux", "amd64") || matchTag("go1.abc", "linux", "amd64") || matchTag("go1.0", "linux", "amd64") {
		t.Fatal("invalid go1.* tags must not match")
	}
	if !matchTag("go1.20", "linux", "amd64") {
		t.Fatal("expected go1.20 to match current Go toolchain")
	}
	if !isUnixGOOS("freebsd") || isUnixGOOS("plan9") {
		t.Fatal("unexpected isUnixGOOS classification")
	}
	if hostGoLangVersion() == "" {
		t.Fatal("expected non-empty hostGoLangVersion")
	}

	if fw, ok := extractDarwinFramework("/System/Library/Frameworks/CoreFoundation.framework/Versions/A/CoreFoundation"); !ok || fw != "CoreFoundation" {
		t.Fatalf("extractDarwinFramework valid = (%q, %v)", fw, ok)
	}
	for _, bad := range []string{
		"/usr/lib/libSystem.B.dylib",
		"/System/Library/Frameworks/.framework",
		"/System/Library/Frameworks/Sub/Dir.framework/Dir",
	} {
		if _, ok := extractDarwinFramework(bad); ok {
			t.Fatalf("extractDarwinFramework(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestHasUnshadowedCReferenceScopes(t *testing.T) {
	parseOnly := func(t *testing.T, src string) bool {
		t.Helper()
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "refs.go", src, 0)
		if err != nil {
			t.Fatalf("parse failed: %v", err)
		}
		return hasUnshadowedCReference(f, "C")
	}

	if hasUnshadowedCReference(nil, "C") || hasUnshadowedCReference(nil, "_") {
		t.Fatal("nil file must return false")
	}

	// Top-level shadowing by func, type, or var suppresses all C references.
	for _, src := range []string{
		"package p\nfunc C() {}\nfunc f() { _ = C.x }\n",
		"package p\ntype C struct{ x int }\nfunc f() { _ = C.x }\n",
		"package p\nvar C struct{ x int }\nfunc f() { _ = C.x }\n",
	} {
		if parseOnly(t, src) {
			t.Fatalf("expected top-level shadow to suppress C ref:\n%s", src)
		}
	}

	// Comprehensive statement/expression walk where C is always shadowed locally.
	shadowedAll := `package p

import "C"

type S[T any] struct {
	a [4]int
	b map[string]chan int
	c interface{ M(int) }
	d func(int, ...int) int
}

var global = []int{0: 1}

func (s *S[int]) Walk(x int, ch chan int) int {
	{
		var C struct{ x int }
		_ = (C.x) + *&x
		_ = global[0]
		_ = global[0:1:1]
		var anyV any = x
		_ = anyV.(int)
		var g S[int]
		_ = g
		ch <- 1
		x++
		x = x + 1
		defer func(C struct{ x int }) { _ = C.x }(C)
		go func() {
			type C struct{ x int }
			_ = C{x: 1}
		}()
	}
	if C := struct{ x int }{1}; C.x > 0 {
		_ = C.x
	} else {
		_ = C.x
	}
	switch C := struct{ x int }{1}; C.x {
	case 1:
		_ = C.x
	}
	var iface any = 1
	switch C := iface.(type) {
	case int:
		_ = C
	}
	select {
	case C := <-ch:
		_ = C
	}
	for C := struct{ x int }{0}; C.x < 1; C.x++ {
		_ = C.x
	}
L:
	for C, v := range global {
		_, _ = C, v
		break L
	}
	for i := 0; i < 1; i++ {
		var k int
		for k = range global {
			_ = k
		}
	}
	return 0
}
`
	if parseOnly(t, shadowedAll) {
		t.Fatal("expected fully shadowed AST walk to return false")
	}

	// Unshadowed C references in various syntactic positions must be detected.
	detectCases := []struct {
		name string
		src  string
	}{
		{"type_spec", "package p\ntype MyInt C.int\n"},
		{"value_spec", "package p\nvar v = C.int(1)\n"},
		{"func_param", "package p\nfunc f(x C.int) {}\n"},
		{"func_lit_result", "package p\nvar fn = func() C.int { return 0 }\n"},
		{"index_list", "package p\nfunc f[A, B any]() {}\nfunc g() { _ = f[C.int, int] }\n"},
		{"assign_non_ident_lhs", "package p\nfunc f(a []int) { a[C.int(0)] = 1 }\n"},
		{"assign_define_mixed", "package p\nfunc f(a []int) { a[C.int(0)], b := 1, 2; _ = b }\n"},
		{"if_cond", "package p\nfunc f() { if C.flag != 0 {} }\n"},
		{"case_expr", "package p\nfunc f(x int) { switch x { case int(C.k): } }\n"},
		{"range_non_define", "package p\nfunc f(a []int) { for a[C.i] = range a {} }\n"},
	}
	for _, tc := range detectCases {
		t.Run(tc.name, func(t *testing.T) {
			if !parseOnly(t, tc.src) {
				t.Fatalf("%s: expected unshadowed C reference in:\n%s", tc.name, tc.src)
			}
		})
	}

	// Ensure blank identifier and empty ident return false even on valid AST.
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", "package p\nvar _ = C.x\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	if hasUnshadowedCReference(f, "") || hasUnshadowedCReference(f, "_") {
		t.Fatal("empty or blank cIdent must return false")
	}
	if !strings.Contains(f.Name.Name, "p") {
		t.Fatal("unexpected package name")
	}
}
