package directive

import (
	"testing"
)

func TestExtendedCABIAndLayoutDirectives(t *testing.T) {
	t.Run("valid_section_align_and_func_callconv", func(t *testing.T) {
		src := `package p

//llgo:section .hot_text
func hot() {}

//llgo:section .my_data
//llgo:align 64
var alignedBuf [64]byte

//export WinCb
//llgo:stdcall
func WinCb(x int32) int32 { return x }

//export CFn
//llgo:cdecl
func CFn(x int32) int32 { return x }
`
		_, fd := parseTestSource(t, src, "windows", "386", ScopeUser)
		if ds := fd.Diagnostics(); len(ds) != 0 {
			t.Fatalf("unexpected diagnostics: %v", ds)
		}

		var gotHotSec, gotDataSec, gotAlign, gotStd, gotCdecl bool
		for _, d := range fd.All() {
			switch d.Kind {
			case KindLLGoSection:
				if d.Section == ".hot_text" {
					gotHotSec = true
				}
				if d.Section == ".my_data" {
					gotDataSec = true
				}
			case KindLLGoAlign:
				if d.Align == 64 {
					gotAlign = true
				}
			case KindLLGoStdcall:
				gotStd = true
			case KindLLGoCdecl:
				gotCdecl = true
			}
		}
		if !gotHotSec || !gotDataSec || !gotAlign || !gotStd || !gotCdecl {
			t.Fatalf("missing directives: hotSec=%v dataSec=%v align=%v std=%v cdecl=%v",
				gotHotSec, gotDataSec, gotAlign, gotStd, gotCdecl)
		}
	})

	negCases := []struct {
		name  string
		scope PackageScope
		src   string
		code  string
	}{
		{"section_missing_arg", ScopeUser, "package p\n//llgo:section\nfunc f() {}\n", "LLGO0101"},
		{"section_extra_arg", ScopeUser, "package p\n//llgo:section .a .b\nfunc f() {}\n", "LLGO0101"},
		{"section_on_type", ScopeUser, "package p\n//llgo:section .a\ntype T int\n", "LLGO0102"},
		{"section_in_llgointernal", ScopeRuntime, "package p\n//llgointernal:section .a\nfunc f() {}\n", "LLGO0104"},
		{"align_missing_arg", ScopeUser, "package p\n//llgo:align\nvar x int\n", "LLGO0101"},
		{"align_zero", ScopeUser, "package p\n//llgo:align 0\nvar x int\n", "LLGO0101"},
		{"align_not_pow2", ScopeUser, "package p\n//llgo:align 12\nvar x int\n", "LLGO0101"},
		{"align_non_int", ScopeUser, "package p\n//llgo:align abc\nvar x int\n", "LLGO0101"},
		{"align_on_func", ScopeUser, "package p\n//llgo:align 16\nfunc f() {}\n", "LLGO0102"},
		{"align_in_llgointernal", ScopeRuntime, "package p\n//llgointernal:align 16\nvar x int\n", "LLGO0104"},
		{"stdcall_on_method", ScopeUser, "package p\ntype T struct{}\n//llgo:stdcall\nfunc (T) M() {}\n", "LLGO0102"},
		{"cdecl_on_method", ScopeUser, "package p\ntype T struct{}\n//llgo:cdecl\nfunc (T) M() {}\n", "LLGO0102"},
	}

	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			_, fd := parseTestSource(t, tc.src, "windows", "386", tc.scope)
			ds := fd.Diagnostics()
			if len(ds) == 0 {
				t.Fatalf("%s: expected diagnostic %s, got none", tc.name, tc.code)
			}
			found := false
			for _, d := range ds {
				if d.Code == tc.code {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: expected diagnostic %s, got %v", tc.name, tc.code, ds)
			}
		})
	}
}
