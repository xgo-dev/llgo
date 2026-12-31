package directive_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

type directiveGap struct {
	id     string
	reason string
}

type directiveCheck struct {
	id     string
	passed bool
	detail string
}

func evaluateDirectiveRatchet(checks []directiveCheck, gaps []directiveGap) (passed, tracked int, violations []string) {
	gapReason := make(map[string]string, len(gaps))
	for _, g := range gaps {
		if strings.TrimSpace(g.id) == "" || strings.TrimSpace(g.reason) == "" {
			violations = append(violations, fmt.Sprintf("invalid-gap: %+v", g))
			continue
		}
		if _, dup := gapReason[g.id]; dup {
			violations = append(violations, fmt.Sprintf("duplicate-gap: %s", g.id))
			continue
		}
		gapReason[g.id] = g.reason
	}
	seen := make(map[string]bool, len(checks))
	for _, c := range checks {
		if seen[c.id] {
			violations = append(violations, fmt.Sprintf("duplicate-check: %s", c.id))
			continue
		}
		seen[c.id] = true
		reason, isGap := gapReason[c.id]
		if c.passed {
			if isGap {
				violations = append(violations, fmt.Sprintf("unexpected-pass: %s (remove from gap manifest; old reason: %s)", c.id, reason))
			} else {
				passed++
			}
		} else {
			if isGap {
				tracked++
			} else {
				violations = append(violations, fmt.Sprintf("unexpected-fail: %s (%s)", c.id, c.detail))
			}
		}
	}
	for _, g := range gaps {
		if g.id != "" && !seen[g.id] {
			violations = append(violations, fmt.Sprintf("stale-gap: %s (never evaluated; reason: %s)", g.id, g.reason))
		}
	}
	return passed, tracked, violations
}

func discoverDirectiveSurface(t *testing.T) (kinds []string, builtins []string, retired []string) {
	t.Helper()
	fset := token.NewFileSet()
	dirFile, err := parser.ParseFile(fset, "directive.go", nil, 0)
	if err != nil {
		t.Fatalf("parse directive.go: %v", err)
	}
	for _, decl := range dirFile.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, id := range vs.Names {
				name := id.Name
				switch {
				case strings.HasPrefix(name, "Kind") && name != "KindInvalid" && name != "KindDeprecated":
					kinds = append(kinds, name)
				case strings.HasPrefix(name, "Builtin") && name != "BuiltinNone" && name != "BuiltinInternalKeepAlive":
					builtins = append(builtins, name)
				}
			}
		}
	}

	parseFile, err := parser.ParseFile(fset, "parse_llgo.go", nil, 0)
	if err != nil {
		t.Fatalf("parse parse_llgo.go: %v", err)
	}
	ast.Inspect(parseFile, func(n ast.Node) bool {
		cc, ok := n.(*ast.CaseClause)
		if !ok {
			return true
		}
		hasDeprecated := false
		for _, stmt := range cc.Body {
			ast.Inspect(stmt, func(sn ast.Node) bool {
				call, ok := sn.(*ast.CallExpr)
				if !ok {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "emitDeprecated" {
					hasDeprecated = true
				}
				return true
			})
		}
		if hasDeprecated {
			for _, expr := range cc.List {
				if bl, ok := expr.(*ast.BasicLit); ok && bl.Kind == token.STRING {
					retired = append(retired, strings.Trim(bl.Value, `"`))
				}
			}
		}
		return true
	})

	slices.Sort(kinds)
	slices.Sort(builtins)
	slices.Sort(retired)
	return kinds, builtins, retired
}

func parseDirectiveFixture(src, goos, goarch string, scope directive.PackageScope) (*directive.FileDirectives, []string) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", src, parser.ParseComments)
	if err != nil {
		return nil, []string{fmt.Sprintf("parse error: %v", err)}
	}
	fd := directive.ParseFile(fset, file, goos, goarch, scope)
	var codes []string
	for _, d := range fd.Diagnostics() {
		codes = append(codes, d.Code)
	}
	return fd, codes
}

// verifyFuncPragmaAttachment checks positive attachment, detached-comment
// tolerance, and LLGO0102 rejection on non-func declarations and inside func
// bodies for a function-scoped //go:<name> directive.
func verifyFuncPragmaAttachment(name string, posFD *directive.FileDirectives, wantKind directive.Kind) bool {
	all := posFD.All()
	if len(all) != 1 || all[0].Kind != wantKind || all[0].Target == nil || all[0].LocalName != "f" {
		return false
	}
	detFD, detCodes := parseDirectiveFixture(
		fmt.Sprintf("package p\n//go:%s\n\nfunc detached() {}\n", name),
		"linux", "amd64", directive.ScopeUser,
	)
	detAll := detFD.All()
	if len(detCodes) != 0 || len(detAll) != 1 || detAll[0].Kind != wantKind || detAll[0].Target == nil || detAll[0].LocalName != "detached" {
		return false
	}
	for _, badSrc := range []string{
		fmt.Sprintf("package p\n//go:%s\nvar x int\n", name),
		fmt.Sprintf("package p\n//go:%s\ntype T struct{}\n", name),
		fmt.Sprintf("package p\nfunc f() {\n//go:%s\n}\n", name),
	} {
		_, codes := parseDirectiveFixture(badSrc, "linux", "amd64", directive.ScopeUser)
		if len(codes) != 1 || codes[0] != "LLGO0102" {
			return false
		}
	}
	return true
}

// directiveGapManifest tracks any directive currently missing full coverage.
var directiveGapManifest = []directiveGap{}

func TestDirectiveCoverageRatchet(t *testing.T) {
	kinds, builtins, retired := discoverDirectiveSurface(t)
	if len(kinds) == 0 || len(builtins) == 0 || len(retired) == 0 {
		t.Fatalf("unexpected empty directive discovery: kinds=%d builtins=%d retired=%d", len(kinds), len(builtins), len(retired))
	}

	checksByID := make(map[string]directiveCheck)
	record := func(id string, passed bool, detail string) {
		checksByID[id] = directiveCheck{id: id, passed: passed, detail: detail}
	}

	// 1. Active public //llgo:* and standard //go:* directives.
	type fixtureCase struct {
		id       string
		goos     string
		goarch   string
		scope    directive.PackageScope
		src      string
		wantKind directive.Kind
		verify   func(*directive.FileDirectives) bool
	}

	cases := []fixtureCase{
		{
			id:       "kind:KindLLGoCdecl",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//llgo:cdecl\ntype CB func(int32) int32\n",
			wantKind: directive.KindLLGoCdecl,
		},
		{
			id:       "kind:KindLLGoStdcall",
			goos:     "windows",
			goarch:   "386",
			scope:    directive.ScopeUser,
			src:      "package p\n//llgo:stdcall\ntype WndProc func(int32) int32\n",
			wantKind: directive.KindLLGoStdcall,
		},
		{
			id:       "kind:KindLLGoLink",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//llgo:link cAbs C.abs\nfunc cAbs(x int32) int32 { return 0 }\n",
			wantKind: directive.KindLLGoLink,
			verify: func(fd *directive.FileDirectives) bool {
				all := fd.All()
				return len(all) == 1 && all[0].LinkOrigin == directive.LinkOriginC && all[0].LinkTarget == "abs"
			},
		},
		{
			id:       "kind:KindLLGoNonBlocking",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//llgo:nonblocking\nfunc fastC() {}\n",
			wantKind: directive.KindLLGoNonBlocking,
		},
		{
			id:       "kind:KindGoLinkname",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:linkname cStrlen C.strlen\nfunc cStrlen(s *byte) uintptr\n",
			wantKind: directive.KindGoLinkname,
			verify: func(fd *directive.FileDirectives) bool {
				all := fd.All()
				return len(all) == 1 && all[0].LinkOrigin == directive.LinkOriginC && all[0].LinkTarget == "strlen"
			},
		},
		{
			id:       "kind:KindGoExport",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//export GoEntry\nfunc GoEntry(x int32) int32 { return x }\n",
			wantKind: directive.KindGoExport,
		},
		{
			id:       "kind:KindGoWasmExport",
			goos:     "wasip1",
			goarch:   "wasm",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:wasmexport run_fn\nfunc runFn(x int32) int32 { return x }\n",
			wantKind: directive.KindGoWasmExport,
			verify: func(fd *directive.FileDirectives) bool {
				all := fd.All()
				return len(all) == 1 && all[0].WasmName == "run_fn"
			},
		},
		{
			id:       "kind:KindGoWasmImport",
			goos:     "wasip1",
			goarch:   "wasm",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:wasmimport env host_log\nfunc hostLog(x int32)\n",
			wantKind: directive.KindGoWasmImport,
			verify: func(fd *directive.FileDirectives) bool {
				all := fd.All()
				return len(all) == 1 && all[0].WasmModule == "env" && all[0].WasmName == "host_log"
			},
		},
		{
			id:       "kind:KindGoEmbed",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\nimport _ \"embed\"\n//go:embed data.txt\nvar data string\n",
			wantKind: directive.KindGoEmbed,
			verify: func(fd *directive.FileDirectives) bool {
				all := fd.All()
				return len(all) == 1 && slices.Equal(all[0].Patterns, []string{"data.txt"})
			},
		},
		{
			id:       "kind:KindGoNoInline",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:noinline\nfunc f() {}\n",
			wantKind: directive.KindGoNoInline,
		},
		{
			id:       "kind:KindGoNoEscape",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:noescape\nfunc f(p *byte)\n",
			wantKind: directive.KindGoNoEscape,
		},
		{
			id:       "kind:KindGoNoSplit",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:nosplit\nfunc f() {}\n",
			wantKind: directive.KindGoNoSplit,
		},
		{
			id:       "kind:KindGoNoRace",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:norace // trailing comment\nfunc f() {}\n",
			wantKind: directive.KindGoNoRace,
			verify: func(fd *directive.FileDirectives) bool {
				return verifyFuncPragmaAttachment("norace", fd, directive.KindGoNoRace)
			},
		},
		{
			id:       "kind:KindGoNoInterface",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\ntype T struct{}\n//go:nointerface\nfunc (T) m() {}\n",
			wantKind: directive.KindGoNoInterface,
		},
		{
			id:       "kind:KindGoNoWriteBarrier",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:nowritebarrier // trailing comment\nfunc f() {}\n",
			wantKind: directive.KindGoNoWriteBarrier,
			verify: func(fd *directive.FileDirectives) bool {
				return verifyFuncPragmaAttachment("nowritebarrier", fd, directive.KindGoNoWriteBarrier)
			},
		},
		{
			id:       "kind:KindGoNoWriteBarrierRec",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:nowritebarrierrec // trailing comment\nfunc f() {}\n",
			wantKind: directive.KindGoNoWriteBarrierRec,
			verify: func(fd *directive.FileDirectives) bool {
				return verifyFuncPragmaAttachment("nowritebarrierrec", fd, directive.KindGoNoWriteBarrierRec)
			},
		},
		{
			id:       "kind:KindGoYesWriteBarrierRec",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:yeswritebarrierrec // trailing comment\nfunc f() {}\n",
			wantKind: directive.KindGoYesWriteBarrierRec,
			verify: func(fd *directive.FileDirectives) bool {
				return verifyFuncPragmaAttachment("yeswritebarrierrec", fd, directive.KindGoYesWriteBarrierRec)
			},
		},
		{
			id:       "kind:KindGoSystemStack",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:systemstack // trailing comment\nfunc f() {}\n",
			wantKind: directive.KindGoSystemStack,
			verify: func(fd *directive.FileDirectives) bool {
				return verifyFuncPragmaAttachment("systemstack", fd, directive.KindGoSystemStack)
			},
		},
		{
			id:       "kind:KindGoUintptrEscapes",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:uintptrescapes\nfunc f(p uintptr) {}\n",
			wantKind: directive.KindGoUintptrEscapes,
		},
		{
			id:       "kind:KindGoUintptrKeepAlive",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeUser,
			src:      "package p\n//go:uintptrkeepalive\nfunc f(p uintptr) {}\n",
			wantKind: directive.KindGoUintptrKeepAlive,
		},
		{
			id:       "kind:KindGoCgoImportDyn",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeRuntime,
			src:      "package rt\n//go:cgo_import_dynamic libc_write write \"libc.so.6\"\n",
			wantKind: directive.KindGoCgoImportDyn,
		},
		{
			id:       "kind:KindGoCgoImportStatic",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeRuntime,
			src:      "package rt\n//go:cgo_import_static static_sym\n",
			wantKind: directive.KindGoCgoImportStatic,
		},
		{
			id:       "kind:KindGoCgoLDFlag",
			goos:     "linux",
			goarch:   "amd64",
			scope:    directive.ScopeRuntime,
			src:      "package rt\n//go:cgo_ldflag \"-lm\"\n",
			wantKind: directive.KindGoCgoLDFlag,
		},
	}

	for _, tc := range cases {
		fd, codes := parseDirectiveFixture(tc.src, tc.goos, tc.goarch, tc.scope)
		all := fd.All()
		ok := len(codes) == 0 && len(all) == 1 && all[0].Kind == tc.wantKind
		if ok && tc.verify != nil {
			ok = tc.verify(fd)
		}
		record(tc.id, ok, fmt.Sprintf("codes=%v dirs=%d", codes, len(all)))
	}

	// 2. Restricted //llgointernal:* directives (rejected in ScopeUser, accepted in ScopeRuntime).
	internalCases := []struct {
		id   string
		kind directive.Kind
		src  string
	}{
		{"kind:KindLLGoInternalTLS", directive.KindLLGoInternalTLS, "package rt\n//llgointernal:tls\nvar tlsSlot int\n"},
		{"kind:KindLLGoInternalGLS", directive.KindLLGoInternalGLS, "package rt\n//llgointernal:gls\nvar glsSlot int\n"},
		{"kind:KindLLGoInternalWeak", directive.KindLLGoInternalWeak, "package rt\n//llgointernal:weak\nfunc weakHook() {}\n"},
	}
	for _, tc := range internalCases {
		_, userCodes := parseDirectiveFixture(tc.src, "linux", "amd64", directive.ScopeUser)
		rtFD, rtCodes := parseDirectiveFixture(tc.src, "linux", "amd64", directive.ScopeRuntime)
		rtAll := rtFD.All()
		ok := slices.Contains(userCodes, "LLGO0103") && len(rtCodes) == 0 && len(rtAll) == 1 && rtAll[0].Kind == tc.kind
		record(tc.id, ok, fmt.Sprintf("userCodes=%v rtCodes=%v", userCodes, rtCodes))
	}

	// 3. Builtin link targets (llgo.file, llgo.line, llgointernal.syscall).
	fileFD, fileCodes := parseDirectiveFixture("package p\n//go:linkname srcFile llgo.file\nvar srcFile *byte\n", "linux", "amd64", directive.ScopeUser)
	fileAll := fileFD.All()
	record("builtin:BuiltinFile", len(fileCodes) == 0 && len(fileAll) == 1 && fileAll[0].Builtin == directive.BuiltinFile, fmt.Sprintf("codes=%v", fileCodes))

	lineFD, lineCodes := parseDirectiveFixture("package p\n//go:linkname srcLine llgo.line\nvar srcLine int32\n", "linux", "amd64", directive.ScopeUser)
	lineAll := lineFD.All()
	record("builtin:BuiltinLine", len(lineCodes) == 0 && len(lineAll) == 1 && lineAll[0].Builtin == directive.BuiltinLine, fmt.Sprintf("codes=%v", lineCodes))

	sysSrc := "package rt\n//go:linkname doSys llgointernal.syscall\nfunc doSys(num uintptr) uintptr\n"
	_, sysUserCodes := parseDirectiveFixture(sysSrc, "linux", "amd64", directive.ScopeUser)
	sysRtFD, sysRtCodes := parseDirectiveFixture(sysSrc, "linux", "amd64", directive.ScopeRuntime)
	sysRtAll := sysRtFD.All()
	record("builtin:BuiltinSyscall",
		slices.Contains(sysUserCodes, "LLGO0103") && len(sysRtCodes) == 0 && len(sysRtAll) == 1 && sysRtAll[0].Builtin == directive.BuiltinSyscall,
		fmt.Sprintf("userCodes=%v rtCodes=%v", sysUserCodes, sysRtCodes))

	// 4. Every retired legacy //llgo:* directive must emit LLGO0105.
	for _, name := range retired {
		src := fmt.Sprintf("package p\n//llgo:%s arg\nfunc f() {}\n", name)
		_, codes := parseDirectiveFixture(src, "linux", "amd64", directive.ScopeUser)
		record("retired://llgo:"+name, slices.Contains(codes, "LLGO0105"), fmt.Sprintf("codes=%v", codes))
	}

	// 5. #cgo flag parsing coverage (CFLAGS/CPPFLAGS/CXXFLAGS/LDFLAGS/noescape/nocallback).
	cgoSrc := "package p\n/*\n#cgo CFLAGS: -DA=1\n#cgo CPPFLAGS: -DB=2\n#cgo CXXFLAGS: -std=c++17\n#cgo LDFLAGS: -lm\n#cgo noescape fast\n#cgo nocallback fast\n*/\nimport \"C\"\n"
	cgoFD, cgoCodes := parseDirectiveFixture(cgoSrc, "linux", "amd64", directive.ScopeUser)
	cf := cgoFD.CgoFlags()
	cgoOK := len(cgoCodes) == 0 && cf != nil &&
		slices.Contains(cf.CFLAGS, "-DA=1") &&
		slices.Contains(cf.CPPFLAGS, "-DB=2") &&
		slices.Contains(cf.CXXFLAGS, "-std=c++17") &&
		slices.Contains(cf.LDFLAGS, "-lm") &&
		cf.IsNoEscape("fast") && cf.IsNoCallback("fast")
	record("cgo:#cgo_directives", cgoOK, fmt.Sprintf("codes=%v", cgoCodes))

	// Assemble ordered checks guaranteeing 100% coverage of all discovered enums.
	var checks []directiveCheck
	for _, k := range kinds {
		id := "kind:" + k
		c, ok := checksByID[id]
		if !ok {
			c = directiveCheck{id: id, passed: false, detail: "untested directive.Kind"}
		}
		checks = append(checks, c)
	}
	for _, b := range builtins {
		id := "builtin:" + b
		c, ok := checksByID[id]
		if !ok {
			c = directiveCheck{id: id, passed: false, detail: "untested directive.BuiltinOp"}
		}
		checks = append(checks, c)
	}
	for _, ret := range retired {
		id := "retired://llgo:" + ret
		c, ok := checksByID[id]
		if !ok {
			c = directiveCheck{id: id, passed: false, detail: "untested retired //llgo:* directive"}
		}
		checks = append(checks, c)
	}
	checks = append(checks, checksByID["cgo:#cgo_directives"])

	passed, tracked, violations := evaluateDirectiveRatchet(checks, directiveGapManifest)
	t.Logf("[directive coverage] %d / %d passed, %d tracked gaps (kinds=%d builtins=%d retired=%d)",
		passed, len(checks), tracked, len(kinds), len(builtins), len(retired))
	for _, v := range violations {
		t.Error(v)
	}
}

func TestDirectiveRatchetSelfCheck(t *testing.T) {
	_, _, vFail := evaluateDirectiveRatchet([]directiveCheck{{id: "a", passed: false, detail: "boom"}}, nil)
	if len(vFail) != 1 || !strings.HasPrefix(vFail[0], "unexpected-fail:") {
		t.Fatalf("expected unexpected-fail, got %v", vFail)
	}
	_, _, vPass := evaluateDirectiveRatchet([]directiveCheck{{id: "a", passed: true}}, []directiveGap{{id: "a", reason: "old"}})
	if len(vPass) != 1 || !strings.HasPrefix(vPass[0], "unexpected-pass:") {
		t.Fatalf("expected unexpected-pass, got %v", vPass)
	}
	_, _, vStale := evaluateDirectiveRatchet([]directiveCheck{{id: "a", passed: true}}, []directiveGap{{id: "b", reason: "stale"}})
	if len(vStale) != 1 || !strings.HasPrefix(vStale[0], "stale-gap:") {
		t.Fatalf("expected stale-gap, got %v", vStale)
	}
}
