package directive

import "testing"

func TestExtendedCABIDirectivesAndRemovedDirectives(t *testing.T) {
	t.Run("valid_func_callconv", func(t *testing.T) {
		src := `package p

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

		var gotStd, gotCdecl bool
		for _, d := range fd.All() {
			switch d.Kind {
			case KindLLGoStdcall:
				gotStd = true
			case KindLLGoCdecl:
				gotCdecl = true
			}
		}
		if !gotStd || !gotCdecl {
			t.Fatalf("missing directives: std=%v cdecl=%v", gotStd, gotCdecl)
		}
	})

	negCases := []struct {
		name  string
		scope PackageScope
		src   string
		code  string
	}{
		{"section_removed", ScopeUser, "package p\n//llgo:section .a\nfunc f() {}\n", "LLGO0105"},
		{"align_removed", ScopeUser, "package p\n//llgo:align 64\nvar x int\n", "LLGO0105"},
		{"interrupt_removed", ScopeUser, "package p\n//llgo:interrupt\nfunc f() {}\n", "LLGO0105"},
		{"volatile_removed", ScopeUser, "package p\n//llgo:volatile\nvar x int\n", "LLGO0105"},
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
					if tc.code == "LLGO0105" && d.FixHint == "" {
						t.Fatalf("%s: expected actionable FixHint on %s diagnostic: %v", tc.name, tc.code, d)
					}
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
