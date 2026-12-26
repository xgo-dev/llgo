package types

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestFileLineBuiltinsCrossPackageAndValidation(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatalf("target.Resolve: %v", err)
	}

	cSrc := `package c

type Char int8
type UChar uint8
type Int int32

//go:linkname SRC_FILE llgo.file
var SRC_FILE *Char

//go:linkname SRC_UFILE llgo.file
var SRC_UFILE *UChar

//go:linkname SRC_BYTE_FILE llgo.file
var SRC_BYTE_FILE *byte

//go:linkname SRC_LINE llgo.line
var SRC_LINE Int

//llgo:link ALT_LINE llgo.line
var ALT_LINE uint64

func SamePkgRead() (*Char, Int) {
	f := SRC_FILE
	l := SRC_LINE
	_ = *f
	return f, l
}
`
	cPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/c", map[string]string{"c.go": cSrc})
	if err != nil {
		t.Fatalf("check example.com/c failed: %v (diags: %v)", err, cPkg.Diagnostics())
	}

	// Verify LinkSpec metadata survives L1 ExportData round-trip.
	sum, err := DecodeExportData(cPkg.ExportData())
	if err != nil {
		t.Fatalf("DecodeExportData: %v", err)
	}
	evFile, ok := sum.LookupVar("SRC_FILE")
	if !ok || evFile.Link == nil || evFile.Link.Origin != directive.LinkOriginLLGo || evFile.Link.Builtin != directive.BuiltinFile {
		t.Fatalf("exported SRC_FILE = %+v ok=%v", evFile, ok)
	}
	evLine, ok := sum.LookupVar("SRC_LINE")
	if !ok || evLine.Link == nil || evLine.Link.Origin != directive.LinkOriginLLGo || evLine.Link.Builtin != directive.BuiltinLine {
		t.Fatalf("exported SRC_LINE = %+v ok=%v", evLine, ok)
	}

	imp := ImporterFromExportData(map[string][]byte{"example.com/c": cPkg.ExportData()}, nil)

	// Valid cross-package reads, copying into locals, taking address of local copy, and shadowing.
	okMain := `package main

import "example.com/c"

var initFile = c.SRC_FILE
var initLine = c.SRC_LINE

func use() (*c.Char, c.Int, int) {
	f := c.SRC_FILE
	l := c.SRC_LINE
	_ = &f
	_ = *c.SRC_FILE
	SRC_LINE := 42
	SRC_LINE++
	return f, l, SRC_LINE
}
`
	mainPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, imp, "main", map[string]string{"main.go": okMain})
	if err != nil {
		t.Fatalf("valid cross-package main failed: %v (diags: %v)", err, mainPkg.Diagnostics())
	}

	// Negative cases: declarations and usage restrictions (both local and cross-package).
	negCases := []struct {
		name     string
		src      string
		wantCode string
	}{
		{
			name:     "unknown_llgo_var_target",
			src:      "package p\n//go:linkname X llgo.bogus\nvar X *byte\n",
			wantCode: "LLGO0106",
		},
		{
			name:     "file_on_func",
			src:      "package p\n//go:linkname F llgo.file\nfunc F() *byte\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "line_on_func",
			src:      "package p\n//go:linkname L llgo.line\nfunc L() int\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "file_wrong_type_int",
			src:      "package p\n//go:linkname F llgo.file\nvar F int\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "file_wrong_type_string",
			src:      "package p\n//go:linkname F llgo.file\nvar F string\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "file_wrong_type_ptr_int32",
			src:      "package p\n//go:linkname F llgo.file\nvar F *int32\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "line_wrong_type_float64",
			src:      "package p\n//go:linkname L llgo.line\nvar L float64\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "line_wrong_type_string",
			src:      "package p\n//go:linkname L llgo.line\nvar L string\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "file_with_initializer",
			src:      "package p\n//go:linkname F llgo.file\nvar F *byte = nil\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "line_with_initializer",
			src:      "package p\n//go:linkname L llgo.line\nvar L int = 1\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "assign_cross_pkg_line",
			src:      "package main\nimport \"example.com/c\"\nfunc f() { c.SRC_LINE = 3 }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "compound_assign_cross_pkg_line",
			src:      "package main\nimport \"example.com/c\"\nfunc f() { c.SRC_LINE += 1 }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "inc_cross_pkg_line",
			src:      "package main\nimport \"example.com/c\"\nfunc f() { c.SRC_LINE++ }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "assign_cross_pkg_file",
			src:      "package main\nimport \"example.com/c\"\nfunc f() { c.SRC_FILE = nil }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "range_assign_cross_pkg_line",
			src:      "package main\nimport \"example.com/c\"\nfunc f(s []c.Int) { for _, c.SRC_LINE = range s {} }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "addr_cross_pkg_file",
			src:      "package main\nimport \"example.com/c\"\nfunc f() { _ = &c.SRC_FILE }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "addr_cross_pkg_line",
			src:      "package main\nimport \"example.com/c\"\nfunc f() { _ = &(c.SRC_LINE) }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "assign_same_pkg_line",
			src:      "package p\n//go:linkname L llgo.line\nvar L int\nfunc f() { L = 5 }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "addr_same_pkg_file",
			src:      "package p\n//go:linkname F llgo.file\nvar F *byte\nfunc f() { _ = &F }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "range_value_assign_line",
			src:      "package main\nimport \"example.com/c\"\nfunc f(xs []c.Int) { for _, c.SRC_LINE = range xs {} }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "wrong_file_non_ptr",
			src:      "package p\n//go:linkname F llgo.file\nvar F string\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "wrong_file_ptr_to_struct",
			src:      "package p\ntype S struct{}\n//go:linkname F llgo.file\nvar F *S\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "wrong_line_struct_type",
			src:      "package p\ntype S struct{}\n//go:linkname L llgo.line\nvar L S\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "ptr_receiver_method_on_line",
			src:      "package p\ntype MyLine int32\nfunc (m *MyLine) Reset() { *m = 0 }\n//go:linkname L llgo.line\nvar L MyLine\nfunc f() { L.Reset() }\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "const_use_rejected",
			src:      "package main\nimport \"example.com/c\"\nconst X = c.SRC_LINE\n",
			wantCode: "LLGO0200",
		},
		{
			name:     "array_len_use_rejected",
			src:      "package main\nimport \"example.com/c\"\nvar a [c.SRC_LINE]int\n",
			wantCode: "LLGO0200",
		},
	}

	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, imp, "example.com/neg_"+tc.name, map[string]string{"neg.go": tc.src})
			if err == nil {
				t.Fatalf("%s: expected error %s, got nil", tc.name, tc.wantCode)
			}
			if !hasDiagCode(pkg.Diagnostics(), tc.wantCode) {
				t.Fatalf("%s: expected diagnostic code %s, got: %v", tc.name, tc.wantCode, pkg.Diagnostics())
			}
		})
	}

	// Runtime-scope negative cases: non-var builtin on var & storage attr conflict on llgo.line.
	rtNegCases := []struct {
		name     string
		src      string
		wantCode string
	}{
		{
			name:     "syscall_on_var",
			src:      "package rt\n//go:linkname S llgointernal.syscall\nvar S uintptr\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "line_with_weak_attr",
			src:      "package rt\n//llgointernal:weak\n//go:linkname L llgo.line\nvar L int32\n",
			wantCode: "LLGO0205",
		},
		{
			name:     "file_and_line_with_tls_weak_attrs",
			src:      "package rt\n//llgointernal:tls\n//go:linkname F llgo.file\nvar F *byte\n//llgointernal:weak\n//go:linkname L llgo.line\nvar L int32\n",
			wantCode: "LLGO0205",
		},
	}
	for _, tc := range rtNegCases {
		t.Run(tc.name, func(t *testing.T) {
			pkg, _, err := checkFilesForTest(t, spec, directive.ScopeRuntime, nil, "runtime", map[string]string{"neg.go": tc.src})
			if err == nil {
				t.Fatalf("%s: expected error %s, got nil", tc.name, tc.wantCode)
			}
			if !hasDiagCode(pkg.Diagnostics(), tc.wantCode) {
				t.Fatalf("%s: expected diagnostic code %s, got: %v", tc.name, tc.wantCode, pkg.Diagnostics())
			}
		})
	}
}
