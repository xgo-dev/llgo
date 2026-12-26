package directive

import (
	"go/parser"
	"go/token"
	"testing"
)

func TestInternalWeakAndRemovedEmbeddedDirectives(t *testing.T) {
	src := `package runtime

//llgointernal:weak
var heapStart byte

//llgointernal:weak
func DefaultHandler() {}

//go:linkname rawSys llgointernal.syscall
func rawSys(uintptr) uintptr
`
	for _, scope := range []PackageScope{ScopeRuntime, ScopeStdPatch} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "rt.go", src, parser.ParseComments)
		if err != nil {
			t.Fatalf("ParseFile: %v", err)
		}
		fd := ParseFile(fset, file, "none", "arm", scope)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("scope %v: unexpected diagnostics: %v", scope, ds)
		}
		var sawWeakVar, sawWeakFunc, sawSyscall bool
		for _, d := range fd.All() {
			switch d.Kind {
			case KindLLGoInternalWeak:
				if d.LocalName == "heapStart" {
					sawWeakVar = true
				}
				if d.LocalName == "DefaultHandler" {
					sawWeakFunc = true
				}
			case KindGoLinkname:
				if d.Builtin == BuiltinSyscall {
					sawSyscall = true
				}
			}
		}
		if !sawWeakVar || !sawWeakFunc || !sawSyscall {
			t.Fatalf("scope %v: missing internal bindings: weakVar=%v weakFunc=%v syscall=%v",
				scope, sawWeakVar, sawWeakFunc, sawSyscall)
		}
	}

	negCases := []struct {
		name  string
		scope PackageScope
		src   string
		code  string
	}{
		{"weak_user_scope", ScopeUser, "package p\n//llgointernal:weak\nfunc f() {}\n", "LLGO0103"},
		{"llgo_weak_user_scope", ScopeUser, "package p\n//llgo:weak\nfunc f() {}\n", "LLGO0103"},
		{"llgo_weak_runtime_disjoint", ScopeRuntime, "package p\n//llgo:weak\nfunc f() {}\n", "LLGO0104"},
		{"weak_with_arg", ScopeRuntime, "package p\n//llgointernal:weak extra\nfunc f() {}\n", "LLGO0101"},
		{"weak_on_multi_var", ScopeRuntime, "package p\n//llgointernal:weak\nvar a, b int\n", "LLGO0102"},
		{"weak_on_type", ScopeRuntime, "package p\n//llgointernal:weak\ntype T int\n", "LLGO0102"},
		{"removed_asm", ScopeRuntime, "package p\n//go:linkname a llgo.asm\nfunc a(string)\n", "LLGO0106"},
		{"removed_volatile_load", ScopeRuntime, "package p\n//go:linkname ld llgo.volatileLoadUint32\nfunc ld(*uint32) uint32\n", "LLGO0106"},
		{"removed_volatile_store", ScopeRuntime, "package p\n//go:linkname st llgo.volatileStoreUint32\nfunc st(*uint32, uint32)\n", "LLGO0106"},
		{"removed_section", ScopeRuntime, "package p\n//llgo:section .foo\nfunc f() {}\n", "LLGO0105"},
		{"removed_align", ScopeRuntime, "package p\n//llgo:align 64\nvar x uint32\n", "LLGO0105"},
		{"removed_interrupt", ScopeRuntime, "package p\n//llgo:interrupt machine\nfunc f() {}\n", "LLGO0105"},
		{"removed_volatile", ScopeRuntime, "package p\n//llgo:volatile\nvar x uint32\n", "LLGO0105"},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "bad.go", tc.src, parser.ParseComments)
			if err != nil {
				t.Fatalf("ParseFile: %v", err)
			}
			fd := ParseFile(fset, file, "none", "arm", tc.scope)
			found := false
			for _, d := range fd.Diagnostics() {
				if d.Code == tc.code {
					if tc.code == "LLGO0105" && d.FixHint == "" {
						t.Fatalf("%s: expected actionable FixHint on %s diagnostic: %v", tc.name, tc.code, d)
					}
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: expected diagnostic %s, got %v", tc.name, tc.code, fd.Diagnostics())
			}
		})
	}
}
