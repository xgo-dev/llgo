package types

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestExtendedCABIAndLayoutDirectives(t *testing.T) {
	win32Spec, err := target.Resolve("windows", "386", "")
	if err != nil {
		t.Fatalf("resolve windows/386: %v", err)
	}
	win64Spec, err := target.Resolve("windows", "amd64", "")
	if err != nil {
		t.Fatalf("resolve windows/amd64: %v", err)
	}
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("resolve linux/amd64: %v", err)
	}

	t.Run("ExportWithStdcallAndSectionAlign", func(t *testing.T) {
		src := `package winexp

//export WinAdd
//llgo:stdcall
//llgo:section .win_exports
func WinAdd(a, b int32) int32 { return a + b }

//go:linkname WinSub stdcall.WinSub
//llgo:stdcall
func WinSub(a, b int32) int32 { return a - b }

//llgo:section .my_bss
//llgo:align 32
var AlignedBuf [32]byte
`
		for _, spec := range []*target.Spec{win32Spec, win64Spec} {
			pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/winexp", map[string]string{"a.go": src})
			if err != nil {
				t.Fatalf("%s/%s check failed: %v (diags: %v)", spec.GOOS, spec.GOARCH, err, pkg.Diagnostics())
			}
			winAdd := pkg.Lookup("WinAdd")
			if winAdd == nil {
				t.Fatal("missing WinAdd")
			}
			ls, ok := winAdd.LinkSpec()
			if !ok || ls.Origin != directive.LinkOriginStdcall || !ls.IsExport || ls.TargetSym != "WinAdd" {
				t.Fatalf("%s/%s WinAdd LinkSpec = %+v ok=%v", spec.GOOS, spec.GOARCH, ls, ok)
			}
			if winAdd.Section() != ".win_exports" {
				t.Fatalf("WinAdd.Section() = %q, want .win_exports", winAdd.Section())
			}

			winSub := pkg.Lookup("WinSub")
			if winSub == nil {
				t.Fatal("missing WinSub")
			}
			ls2, ok := winSub.LinkSpec()
			if !ok || ls2.Origin != directive.LinkOriginStdcall || !ls2.IsExport || ls2.TargetSym != "WinSub" {
				t.Fatalf("%s/%s WinSub LinkSpec = %+v ok=%v", spec.GOOS, spec.GOARCH, ls2, ok)
			}

			buf := pkg.Lookup("AlignedBuf")
			if buf == nil || buf.Section() != ".my_bss" || buf.Align() != 32 {
				t.Fatalf("AlignedBuf section=%q align=%d, want .my_bss / 32", buf.Section(), buf.Align())
			}
		}
	})

	t.Run("ExportWithCdeclOnLinux", func(t *testing.T) {
		src := `package linexp

//export CAdd
//llgo:cdecl
func CAdd(a, b int32) int32 { return a + b }
`
		pkg, _, err := checkFilesForTest(t, linuxSpec, directive.ScopeUser, nil, "example.com/linexp", map[string]string{"a.go": src})
		if err != nil {
			t.Fatalf("linux cdecl export failed: %v (diags: %v)", err, pkg.Diagnostics())
		}
		ls, ok := pkg.Lookup("CAdd").LinkSpec()
		if !ok || ls.Origin != directive.LinkOriginC || !ls.IsExport || ls.TargetSym != "CAdd" {
			t.Fatalf("CAdd LinkSpec = %+v ok=%v", ls, ok)
		}
	})

	negCases := []struct {
		name     string
		spec     *target.Spec
		src      string
		wantCode string
	}{
		{
			name:     "stdcall_export_on_linux",
			spec:     linuxSpec,
			src:      "package p\n//export WinFn\n//llgo:stdcall\nfunc WinFn(x int32) int32 { return x }\n",
			wantCode: "LLGO0201",
		},
		{
			name:     "stdcall_without_export",
			spec:     win32Spec,
			src:      "package p\n//llgo:stdcall\nfunc Plain(x int32) int32 { return x }\n",
			wantCode: "LLGO0201",
		},
		{
			name:     "cdecl_without_export",
			spec:     linuxSpec,
			src:      "package p\n//llgo:cdecl\nfunc Plain(x int32) int32 { return x }\n",
			wantCode: "LLGO0201",
		},
		{
			name:     "stdcall_conflicts_with_C_linkname",
			spec:     win32Spec,
			src:      "package p\n//go:linkname Fn C.Fn\n//llgo:stdcall\nfunc Fn(x int32) int32 { return x }\n",
			wantCode: "LLGO0201",
		},
		{
			name:     "cdecl_conflicts_with_stdcall_linkname",
			spec:     win32Spec,
			src:      "package p\n//go:linkname Fn stdcall.Fn\n//llgo:cdecl\nfunc Fn(x int32) int32 { return x }\n",
			wantCode: "LLGO0201",
		},
		{
			name:     "stdcall_on_variadic_export",
			spec:     win32Spec,
			src:      "package p\n//export VarFn\n//llgo:stdcall\nfunc VarFn(x ...int32) int32 { return 0 }\n",
			wantCode: "LLGO0201",
		},
		{
			name:     "stdcall_on_generic_export",
			spec:     win32Spec,
			src:      "package p\n//export GenFn\n//llgo:stdcall\nfunc GenFn[T any](x T) T { return x }\n",
			wantCode: "LLGO0201",
		},
		{
			name:     "duplicate_section_on_func",
			spec:     linuxSpec,
			src:      "package p\n//llgo:section .a\n//llgo:section .b\nfunc F() {}\n",
			wantCode: "LLGO0204",
		},
		{
			name:     "duplicate_align_on_var",
			spec:     linuxSpec,
			src:      "package p\n//llgo:align 16\n//llgo:align 32\nvar X int32\n",
			wantCode: "LLGO0204",
		},
	}

	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			pkg, _, err := checkFilesForTest(t, tc.spec, directive.ScopeUser, nil, "example.com/"+tc.name, map[string]string{"neg.go": tc.src})
			if err == nil {
				t.Fatalf("%s: expected error %s, got nil", tc.name, tc.wantCode)
			}
			if !hasDiagCode(pkg.Diagnostics(), tc.wantCode) {
				t.Fatalf("%s: expected diag code %s, got %v", tc.name, tc.wantCode, pkg.Diagnostics())
			}
		})
	}
}
