package types

import (
	"bytes"
	"go/constant"
	gotypes "go/types"
	"slices"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestExportDataDeterminismAndHashStability(t *testing.T) {
	linuxSpec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	linux386Spec, err := target.Resolve("linux", "386", "")
	if err != nil {
		t.Fatal(err)
	}

	makeSrc := func(exportedBody, privHelper, sigParam, fieldDecl, linkSym, extraAttr string) string {
		return `package demo

import "structs"

const (
	Flag     = true
	Neg      = -42
	Big      = 1 << 80
	Ratio    = 1.0 / 3.0
	HugeFlt  = 1e5000
	NegHuge  = -1e5000
	TinyFlt  = 1e-5000
	Imag     = 1 + 2i
	HugeImag = 1e5000 + 2e5000i
	Label    = "hello\x00llgo"
)

//llgo:cdecl
type Callback func(int32) int32

type Packet struct {
	_ structs.HostLayout
	Kind byte
	` + fieldDecl + `
}

type Node struct {
	Val  int32
	Next *Node
}

func (n *Node) Self() *Node { return n }

type Box[T any] struct {
	_ structs.HostLayout
	V T
}

func NewIntBox() Box[int64] { return Box[int64]{V: 9} }

//llgo:link puts ` + linkSym + `
func puts(s *byte) int32 { return 0 }

//llgo:link ctlz32 llvm.ctlz.i32
func ctlz32(x uint32, z bool) uint32 { return 0 }

` + extraAttr + `
func Compute(` + sigParam + `) int32 {
	` + exportedBody + `
}

` + privHelper + `
`
	}

	check := func(spec *target.Spec, src string) *Package {
		imp := buildStdStubImporter(t, spec)
		pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, imp, "example.com/demo", map[string]string{"demo.go": src})
		if err != nil {
			t.Fatalf("Check failed: %v (diags: %v)", err, pkg.Diagnostics())
		}
		return pkg
	}

	baseSrc := makeSrc(
		"return a + helper(1)",
		"func helper(x int32) int32 { return x * 2 }",
		"a int32",
		"Payload int64",
		"C.puts",
		"//llgo:nonblocking",
	)
	pkgBase := check(linuxSpec, baseSrc)
	baseHash := pkgBase.ExportHash()
	baseData := pkgBase.ExportData()
	if len(baseData) == 0 || baseHash == ([32]byte{}) {
		t.Fatal("expected non-empty ExportData and non-zero ExportHash")
	}

	// 1. Editing exported function body (adding lines & shifting positions) MUST preserve ExportData/ExportHash identically.
	editedExportedBody := makeSrc(
		"\n\n\n\tx := a + 10\n\ty := x * 3\n\tfor i := int32(0); i < 5; i++ {\n\t\ty += helper(i)\n\t}\n\treturn y",
		"func helper(x int32) int32 { return x * 2 }",
		"a int32",
		"Payload int64",
		"C.puts",
		"//llgo:nonblocking",
	)
	pkgEditedBody := check(linuxSpec, editedExportedBody)
	if pkgEditedBody.ExportHash() != baseHash || !bytes.Equal(pkgEditedBody.ExportData(), baseData) {
		t.Fatal("editing an exported function body changed ExportData/ExportHash")
	}

	// 2. Editing private helper function body & adding another private helper MUST preserve ExportHash identically.
	editedPriv := makeSrc(
		"return a + helper(1)",
		"func helper(x int32) int32 {\n\treturn extra(x + 99)\n}\nfunc extra(z int32) int32 { return z - 1 }",
		"a int32",
		"Payload int64",
		"C.puts",
		"//llgo:nonblocking",
	)
	pkgEditedPriv := check(linuxSpec, editedPriv)
	if pkgEditedPriv.ExportHash() != baseHash || !bytes.Equal(pkgEditedPriv.ExportData(), baseData) {
		t.Fatal("editing/adding private helper function bodies changed ExportData/ExportHash")
	}

	// 3. Modifying exported signature, struct field, //llgo:link, call flags, or target MUST change ExportHash.
	mutants := []struct {
		name string
		pkg  *Package
	}{
		{"sig_change", check(linuxSpec, makeSrc("return int32(a)", "func helper(x int32) int32 { return x }", "a int64", "Payload int64", "C.puts", "//llgo:nonblocking"))},
		{"field_change", check(linuxSpec, makeSrc("return a + helper(1)", "func helper(x int32) int32 { return x * 2 }", "a int32", "Payload uint64", "C.puts", "//llgo:nonblocking"))},
		{"unexported_field_added", check(linuxSpec, makeSrc("return a + helper(1)", "func helper(x int32) int32 { return x * 2 }", "a int32", "Payload int64; pad uint32", "C.puts", "//llgo:nonblocking"))},
		{"link_change", check(linuxSpec, makeSrc("return a + helper(1)", "func helper(x int32) int32 { return x * 2 }", "a int32", "Payload int64", "C.other_puts", "//llgo:nonblocking"))},
		{"flag_change", check(linuxSpec, makeSrc("return a + helper(1)", "func helper(x int32) int32 { return x * 2 }", "a int32", "Payload int64", "C.puts", ""))},
		{"target_386", check(linux386Spec, baseSrc)},
	}
	for _, m := range mutants {
		if m.pkg.ExportHash() == baseHash {
			t.Errorf("mutant %q unexpectedly produced identical ExportHash", m.name)
		}
	}

	// 4. Round-trip DecodeExportData verification.
	summary, err := DecodeExportData(baseData)
	if err != nil {
		t.Fatalf("DecodeExportData failed: %v", err)
	}
	if summary.PkgPath != "example.com/demo" || summary.PkgName != "demo" || summary.Hash != baseHash {
		t.Fatalf("unexpected ExportSummary header: %+v", summary)
	}
	if summary.TargetGOOS != "linux" || summary.TargetGOARCH != "amd64" || summary.PtrSize != 8 || summary.WordSize != 8 {
		t.Fatalf("unexpected target ABI in ExportSummary: %+v", summary)
	}
	if c, ok := summary.LookupConst("Big"); !ok || c.ValueKind != constant.Int {
		t.Fatalf("missing Big const: %+v ok=%v", c, ok)
	}
	if c, ok := summary.LookupConst("Ratio"); !ok || c.ValueKind != constant.Float {
		t.Fatalf("missing Ratio const: %+v ok=%v", c, ok)
	}
	if c, ok := summary.LookupConst("HugeFlt"); !ok || c.ValueKind != constant.Float {
		t.Fatalf("missing HugeFlt const: %+v ok=%v", c, ok)
	}
	if c, ok := summary.LookupConst("NegHuge"); !ok || c.ValueKind != constant.Float {
		t.Fatalf("missing NegHuge const: %+v ok=%v", c, ok)
	}
	if c, ok := summary.LookupConst("HugeImag"); !ok || c.ValueKind != constant.Complex {
		t.Fatalf("missing HugeImag const: %+v ok=%v", c, ok)
	}
	if fn, ok := summary.LookupFunc("Compute"); !ok || !fn.Exported || !fn.NonBlocking {
		t.Fatalf("Compute summary mismatch: %+v ok=%v", fn, ok)
	}
	if fn, ok := summary.LookupFunc("puts"); !ok || fn.Exported || fn.Link == nil || fn.Link.TargetSym != "puts" || !fn.Link.IsPullOnly {
		t.Fatalf("puts summary mismatch: %+v ok=%v", fn, ok)
	}
	if fn, ok := summary.LookupFunc("ctlz32"); !ok || fn.Link == nil || fn.Link.LLVMIntrinsic == nil || !slices.Equal(fn.Link.LLVMIntrinsic.ImmArgIdx, []int{1}) {
		t.Fatalf("ctlz32 summary mismatch: %+v ok=%v", fn, ok)
	}
	if cb, ok := summary.LookupType("Callback"); !ok || cb.CallConv != directive.CallConvCdecl {
		t.Fatalf("Callback summary mismatch: %+v ok=%v", cb, ok)
	}
	if pkt, ok := summary.LookupType("Packet"); !ok || !pkt.HostLayout || pkt.Layout.Size != 16 || !slices.Equal(pkt.Layout.FieldOffsets, []int64{0, 0, 8}) {
		t.Fatalf("Packet summary mismatch: %+v ok=%v", pkt, ok)
	}
	if node, ok := summary.LookupType("Node"); !ok || len(node.Methods) != 1 || node.Methods[0].Name != "Self" {
		t.Fatalf("Node summary mismatch: %+v ok=%v", node, ok)
	}

	// Corrupt / truncated / trailing data must return an error cleanly.
	if _, err := DecodeExportData([]byte("BAD")); err == nil {
		t.Fatal("expected error for invalid magic")
	}
	if _, err := DecodeExportData(baseData[:len(baseData)/2]); err == nil {
		t.Fatal("expected error for truncated export data")
	}
	if _, err := DecodeExportData(append(slices.Clone(baseData), 0xFF)); err == nil {
		t.Fatal("expected error for trailing bytes in export data")
	}
}

func TestCrossPackageExportDataImportAndCallConvPropagation(t *testing.T) {
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	stubImp := buildStdStubImporter(t, wasmSpec)

	upstreamSrc := `package lib

import "structs"

const (
	Ratio = 1.0 / 3.0
	Big   = 1 << 90
)

//llgo:cdecl
type Callback func(int32) int32

type HostPacket struct {
	_ structs.HostLayout
	A byte
	B int64
}

type Node struct {
	Val  int32
	Next *Node
}

type Box[T any] struct {
	_ structs.HostLayout
	V T
}

func (b Box[T]) Get() T  { return b.V }
func (b *Box[T]) Set(v T) { b.V = v }

type Number interface {
	~int | ~int64 | float64
}

func Sum1[T Number](xs []T) T {
	var total T
	for _, x := range xs {
		total += x
	}
	return total
}

func Sum2[T Number](a, b T) T { return a + b }

func NewIntBox() Box[int64] { return Box[int64]{V: 123} }

func Register(cb Callback) {}
`
	libPkg, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, stubImp, "example.com/lib", map[string]string{
		"lib.go": upstreamSrc,
	})
	if err != nil {
		t.Fatalf("check upstream lib failed: %v (diags: %v)", err, libPkg.Diagnostics())
	}

	// Build a mid-tier package example.com/mid that imports example.com/lib via L1 ExportData.
	midImp := ImporterFromExportData(map[string][]byte{
		"example.com/lib": libPkg.ExportData(),
	}, stubImp)
	midSrc := `package mid

import "example.com/lib"

func Wrap(h lib.HostPacket, cb lib.Callback) (lib.HostPacket, lib.Callback) {
	return h, cb
}
`
	midPkg, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, midImp, "example.com/mid", map[string]string{
		"mid.go": midSrc,
	})
	if err != nil {
		t.Fatalf("check mid package via ExportData failed: %v (diags: %v)", err, midPkg.Diagnostics())
	}

	// Downstream imports BOTH example.com/lib and example.com/mid strictly via L1 ExportData.
	expImp := ImporterFromExportData(map[string][]byte{
		"example.com/lib": libPkg.ExportData(),
		"example.com/mid": midPkg.ExportData(),
	}, stubImp)

	downstreamOK := `package app

import (
	"example.com/lib"
	"example.com/mid"
	"unsafe"
)

const (
	SzImportedCB   = unsafe.Sizeof(lib.Callback(nil))
	SzGoFunc       = unsafe.Sizeof((func(int32) int32)(nil))
	SzImportedHost = unsafe.Sizeof(lib.HostPacket{})
	BigPlusOne     = lib.Big + 1
)

func myHandler(x int32) int32 { return x * 2 }

func Use() (lib.Box[int64], *lib.Node, int64) {
	lib.Register(myHandler)
	lib.Register(func(x int32) int32 { return x + 1 })
	h, cb := mid.Wrap(lib.HostPacket{A: 1, B: 2}, myHandler)
	lib.Register(cb)
	_ = h
	var b lib.Box[int64] = lib.NewIntBox()
	b.Set(lib.Sum2(b.Get(), lib.Sum1([]int64{1, 2, 3})))
	n := &lib.Node{Val: 1}
	n.Next = n
	return b, n, b.Get()
}
`
	appPkg, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, expImp, "example.com/app", map[string]string{
		"app.go": downstreamOK,
	})
	if err != nil {
		t.Fatalf("downstream Check via ExportData failed: %v (diags: %v)", err, appPkg.Diagnostics())
	}
	// On wasip1/wasm: imported //llgo:cdecl Callback = 4 bytes (PtrSize), Go func = 8 bytes (WordSize)!
	if got := constInt64(t, appPkg, "SzImportedCB"); got != 4 {
		t.Fatalf("wasm32 unsafe.Sizeof(lib.Callback(nil)) = %d, want 4", got)
	}
	if got := constInt64(t, appPkg, "SzGoFunc"); got != 8 {
		t.Fatalf("wasm32 unsafe.Sizeof(func(int32) int32) = %d, want 8", got)
	}
	if got := constInt64(t, appPkg, "SzImportedHost"); got != 16 {
		t.Fatalf("wasm32 unsafe.Sizeof(lib.HostPacket{}) = %d, want 16", got)
	}

	// Verify imported HostPacket retains HasHostLayout() == true when queried via appPkg.Type(...).
	useSig := appPkg.Lookup("Use").Type().GoType().(*gotypes.Signature)
	boxRes := appPkg.Type(useSig.Results().At(0).Type())
	if !boxRes.HasHostLayout() {
		t.Fatalf("imported lib.Box[int64] lost HasHostLayout(): %+v", boxRes.Layout())
	}

	// Downstream MUST reject Go func variable / capturing closure passed to imported lib.Callback!
	downstreamBad := `package appbad

import "example.com/lib"

func Bad(g func(int32) int32) {
	lib.Register(g)
	k := int32(5)
	lib.Register(func(x int32) int32 { return x + k })
}
`
	badPkg, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, expImp, "example.com/appbad", map[string]string{
		"bad.go": downstreamBad,
	})
	if err == nil {
		t.Fatal("expected downstream LLGO0202 error for Go func / capturing closure passed to imported cdecl Callback")
	}
	ccErrs := 0
	for _, d := range badPkg.Diagnostics() {
		if d.Code == "LLGO0202" {
			ccErrs++
		}
	}
	if ccErrs != 2 {
		t.Fatalf("expected 2 LLGO0202 diagnostics, got %d: %v", ccErrs, badPkg.Diagnostics())
	}
}

func TestExportDataDefensiveDecodingAndIdentity(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Package path mismatch & empty package path rejection.
	pkgA, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/a", map[string]string{
		"a.go": "package a\nconst X = 1\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	mismatchImp := ImporterFromExportData(map[string][]byte{
		"example.com/wrong": pkgA.ExportData(),
	}, nil)
	if _, err := mismatchImp.Import("example.com/wrong"); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("expected package path mismatch error, got %v", err)
	}

	// Build a minimal helper for crafting adversarial export blobs.
	buildBlob := func(pkgPath, pkgName string, typeDefs [][]byte, decls func(consts, vars, funcs, typesBuf *bytes.Buffer)) []byte {
		var out bytes.Buffer
		out.WriteString(exportMagic)
		writeUvarint(&out, exportVersion)
		writeString(&out, "linux")
		writeString(&out, "amd64")
		writeUvarint(&out, 8)
		writeUvarint(&out, 8)
		writeUvarint(&out, 8)
		writeString(&out, pkgPath)
		writeString(&out, pkgName)
		writeString(&out, "go1.27")
		out.WriteByte(byte(directive.ScopeUser))
		writeUvarint(&out, uint64(len(typeDefs)))
		for _, td := range typeDefs {
			writeUvarint(&out, uint64(len(td)))
			out.Write(td)
		}
		var cb, vb, fb, tb bytes.Buffer
		if decls != nil {
			decls(&cb, &vb, &fb, &tb)
		} else {
			writeUvarint(&cb, 0)
			writeUvarint(&vb, 0)
			writeUvarint(&fb, 0)
			writeUvarint(&tb, 0)
		}
		out.Write(cb.Bytes())
		out.Write(vb.Bytes())
		out.Write(fb.Bytes())
		out.Write(tb.Bytes())
		writeUvarint(&out, 0)
		writeUvarint(&out, 0)
		return out.Bytes()
	}

	// Empty PkgPath blob must return an error, never nil-deref.
	emptyPathBlob := buildBlob("", "empty", nil, nil)
	if _, err := ImporterFromExportData(map[string][]byte{"example.com/e": emptyPathBlob}, nil).Import("example.com/e"); err == nil {
		t.Fatal("expected error for empty PkgPath blob")
	}

	// 2. Malformed blobs must return errors cleanly with zero panics or OOMs.
	malformedCases := []struct {
		name  string
		blobs map[string][]byte
		path  string
	}{
		{
			name: "huge_struct_nFields_oom_guard",
			path: "example.com/bad",
			blobs: map[string][]byte{
				"example.com/bad": buildBlob("example.com/bad", "bad", [][]byte{
					func() []byte {
						var b bytes.Buffer
						b.WriteByte(encTypeStruct)
						writeBool(&b, false)
						writeLayoutInfo(&b, LayoutInfo{})
						writeUvarint(&b, 1<<40) // huge nFields!
						return b.Bytes()
					}(),
				}, func(cb, vb, fb, tb *bytes.Buffer) {
					writeUvarint(cb, 0)
					writeUvarint(vb, 1)
					writeString(vb, "V")
					writeBool(vb, true)
					writeUvarint(vb, 1)
					vb.WriteByte(byte(StorageDefault))
					writeOptLinkSpec(vb, false, LinkSpec{})
					writeUvarint(fb, 0)
					writeUvarint(tb, 0)
				}),
			},
		},
		{
			name: "self_referential_pointer_cycle",
			path: "example.com/bad",
			blobs: map[string][]byte{
				"example.com/bad": buildBlob("example.com/bad", "bad", [][]byte{
					func() []byte {
						var b bytes.Buffer
						b.WriteByte(encTypePointer)
						writeUvarint(&b, 1) // points to itself!
						return b.Bytes()
					}(),
				}, func(cb, vb, fb, tb *bytes.Buffer) {
					writeUvarint(cb, 0)
					writeUvarint(vb, 1)
					writeString(vb, "P")
					writeBool(vb, true)
					writeUvarint(vb, 1)
					vb.WriteByte(byte(StorageDefault))
					writeOptLinkSpec(vb, false, LinkSpec{})
					writeUvarint(fb, 0)
					writeUvarint(tb, 0)
				}),
			},
		},
		{
			name: "float_zero_denominator",
			path: "example.com/bad",
			blobs: map[string][]byte{
				"example.com/bad": buildBlob("example.com/bad", "bad", [][]byte{
					{encTypeBasic, byte(gotypes.UntypedFloat)},
				}, func(cb, vb, fb, tb *bytes.Buffer) {
					writeUvarint(cb, 1)
					writeString(cb, "Inf")
					writeUvarint(cb, 1)
					cb.WriteByte(byte(constant.Float))
					cb.WriteByte(0) // rational mode
					writeString(cb, "1")
					writeString(cb, "0") // zero denominator!
					writeUvarint(vb, 0)
					writeUvarint(fb, 0)
					writeUvarint(tb, 0)
				}),
			},
		},
		{
			name: "negative_array_len",
			path: "example.com/bad",
			blobs: map[string][]byte{
				"example.com/bad": buildBlob("example.com/bad", "bad", [][]byte{
					{encTypeBasic, byte(gotypes.Int)},
					func() []byte {
						var b bytes.Buffer
						b.WriteByte(encTypeArray)
						writeVarint(&b, -5)
						writeUvarint(&b, 1)
						return b.Bytes()
					}(),
				}, func(cb, vb, fb, tb *bytes.Buffer) {
					writeUvarint(cb, 0)
					writeUvarint(vb, 1)
					writeString(vb, "A")
					writeBool(vb, true)
					writeUvarint(vb, 2)
					vb.WriteByte(byte(StorageDefault))
					writeOptLinkSpec(vb, false, LinkSpec{})
					writeUvarint(fb, 0)
					writeUvarint(tb, 0)
				}),
			},
		},
		{
			name: "empty_union",
			path: "example.com/bad",
			blobs: map[string][]byte{
				"example.com/bad": buildBlob("example.com/bad", "bad", [][]byte{
					func() []byte {
						var b bytes.Buffer
						b.WriteByte(encTypeUnion)
						writeUvarint(&b, 0)
						return b.Bytes()
					}(),
				}, func(cb, vb, fb, tb *bytes.Buffer) {
					writeUvarint(cb, 0)
					writeUvarint(vb, 1)
					writeString(vb, "U")
					writeBool(vb, true)
					writeUvarint(vb, 1)
					vb.WriteByte(byte(StorageDefault))
					writeOptLinkSpec(vb, false, LinkSpec{})
					writeUvarint(fb, 0)
					writeUvarint(tb, 0)
				}),
			},
		},
		{
			name: "invalid_variadic_signature",
			path: "example.com/bad",
			blobs: map[string][]byte{
				"example.com/bad": buildBlob("example.com/bad", "bad", [][]byte{
					{encTypeBasic, byte(gotypes.Int)},
					func() []byte {
						var b bytes.Buffer
						b.WriteByte(encTypeSignature)
						writeBool(&b, true)  // variadic
						writeBool(&b, false) // no recv
						writeUvarint(&b, 0)  // recvTParams
						writeUvarint(&b, 0)  // tparams
						writeUvarint(&b, 1)  // 1 param of type int (not slice!)
						writeString(&b, "x")
						writeString(&b, "example.com/bad")
						writeUvarint(&b, 1)
						writeUvarint(&b, 0) // results
						return b.Bytes()
					}(),
				}, func(cb, vb, fb, tb *bytes.Buffer) {
					writeUvarint(cb, 0)
					writeUvarint(vb, 0)
					writeUvarint(fb, 1)
					writeString(fb, "F")
					writeBool(fb, true)
					writeUvarint(fb, 2)
					writeFuncMeta(fb, nil)
					writeUvarint(tb, 0)
				}),
			},
		},
		{
			name: "cyclic_package_import_A_B_A",
			path: "example.com/cycA",
			blobs: func() map[string][]byte {
				makeRef := func(selfPath, selfName, targetPath, targetName, targetType string) []byte {
					return buildBlob(selfPath, selfName, [][]byte{
						{encTypeBasic, byte(gotypes.Int)},
						func() []byte {
							var b bytes.Buffer
							b.WriteByte(encTypeNamed)
							writeString(&b, targetPath)
							writeString(&b, targetName)
							writeString(&b, targetType)
							b.WriteByte(byte(directive.CallConvGo))
							writeBool(&b, false)
							writeLayoutInfo(&b, LayoutInfo{})
							writeUvarint(&b, 0) // originIdx
							writeUvarint(&b, 0) // tparams
							writeUvarint(&b, 0) // targs
							writeUvarint(&b, 1) // underlying int
							writeUvarint(&b, 0) // methods
							return b.Bytes()
						}(),
					}, func(cb, vb, fb, tb *bytes.Buffer) {
						writeUvarint(cb, 0)
						writeUvarint(vb, 1)
						writeString(vb, "Ref")
						writeBool(vb, true)
						writeUvarint(vb, 2)
						vb.WriteByte(byte(StorageDefault))
						writeOptLinkSpec(vb, false, LinkSpec{})
						writeUvarint(fb, 0)
						writeUvarint(tb, 0)
					})
				}
				return map[string][]byte{
					"example.com/cycA": makeRef("example.com/cycA", "cycA", "example.com/cycB", "cycB", "TB"),
					"example.com/cycB": makeRef("example.com/cycB", "cycB", "example.com/cycA", "cycA", "TA"),
				}
			}(),
		},
	}

	for _, tc := range malformedCases {
		t.Run(tc.name, func(t *testing.T) {
			imp := ImporterFromExportData(tc.blobs, nil)
			if _, err := imp.Import(tc.path); err == nil {
				t.Fatalf("expected error for malformed export blob %s, got nil", tc.name)
			}
		})
	}

	// 3. Fallback-only external package identity (Named + Alias) and versioned package name (foo/v2 -> package foo).
	extPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/ext", map[string]string{
		"ext.go": "package ext\ntype Token struct{ ID int }\ntype TokenAlias = Token\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	fallbackImp := mapImporter{"example.com/ext": extPkg.GoPackage()}

	v2Pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, fallbackImp, "example.com/foo/v2", map[string]string{
		"foo.go": "package foo\nimport \"example.com/ext\"\ntype Item struct{ T ext.Token; A ext.TokenAlias }\nfunc Make() ext.Token { return ext.Token{ID: 7} }\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	userBlobPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, mapImporter{
		"example.com/ext":    extPkg.GoPackage(),
		"example.com/foo/v2": v2Pkg.GoPackage(),
	}, "example.com/consumer", map[string]string{
		"c.go": "package consumer\nimport (\n\t\"example.com/ext\"\n\t\"example.com/foo/v2\"\n)\nfunc GetItem() foo.Item { return foo.Item{T: foo.Make()} }\nfunc GetAlias() ext.TokenAlias { return foo.Make() }\n",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Import consumer FIRST (before foo/v2) on a fresh importer, with ext served ONLY via fallback!
	expImp := ImporterFromExportData(map[string][]byte{
		"example.com/foo/v2":   v2Pkg.ExportData(),
		"example.com/consumer": userBlobPkg.ExportData(),
	}, fallbackImp)

	if _, err := expImp.Import("example.com/consumer"); err != nil {
		t.Fatalf("import consumer first failed: %v", err)
	}
	// Verify versioned package keeps true PkgName "foo" (not "v2") even when referenced indirectly first.
	importedFoo, err := expImp.Import("example.com/foo/v2")
	if err != nil {
		t.Fatalf("import foo/v2 failed: %v", err)
	}
	if importedFoo.Name() != "foo" {
		t.Fatalf("imported foo/v2 Name() = %q, want %q", importedFoo.Name(), "foo")
	}

	// Verify huge non-rational float constants (1e5000, -1e5000) round-trip cleanly via ImporterFromExportData.
	hugePkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/huge", map[string]string{
		"huge.go": "package huge\nconst Huge = 1e5000\nconst NegHuge = -1e5000\nconst HugeImag = 1e5000 + 2e5000i\n",
	})
	if err != nil {
		t.Fatalf("check huge consts failed: %v", err)
	}
	hugeImp := ImporterFromExportData(map[string][]byte{"example.com/huge": hugePkg.ExportData()}, nil)
	if importedHuge, err := hugeImp.Import("example.com/huge"); err != nil {
		t.Fatalf("import huge consts failed: %v", err)
	} else {
		hc := importedHuge.Scope().Lookup("Huge").(*gotypes.Const)
		if hc.Val().Kind() != constant.Float || constant.Sign(hc.Val()) <= 0 {
			t.Fatalf("unexpected decoded Huge const: %v (kind=%v)", hc.Val(), hc.Val().Kind())
		}
		nhc := importedHuge.Scope().Lookup("NegHuge").(*gotypes.Const)
		if nhc.Val().Kind() != constant.Float || constant.Sign(nhc.Val()) >= 0 {
			t.Fatalf("unexpected decoded NegHuge const: %v (kind=%v)", nhc.Val(), nhc.Val().Kind())
		}
	}

	// Downstream imports ext (via fallback), foo/v2 (via blob), and consumer (via blob) together
	// and assigns across all three: canonical type identity must match seamlessly!
	appSrc := `package app

import (
	"example.com/consumer"
	"example.com/ext"
	"example.com/foo/v2"
)

func Check() (ext.Token, ext.TokenAlias, foo.Item) {
	var t ext.Token = foo.Make()
	var a ext.TokenAlias = consumer.GetAlias()
	var it foo.Item = consumer.GetItem()
	t = it.T
	a = it.A
	return t, a, it
}
`
	if appPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, expImp, "example.com/app", map[string]string{"app.go": appSrc}); err != nil {
		t.Fatalf("fallback + blob identity check failed: %v (diags: %v)", err, appPkg.Diagnostics())
	}
}

func TestLazyVendoredExportOrder(t *testing.T) {
	// Resolving an unqualified import must use the complete list, even
	// after loading a longer vendor path explicitly.
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{"other/vendor/x", "vendor/x"}
	blobs := make(map[string][]byte)
	for _, path := range paths {
		pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, path, map[string]string{"x.go": "package x; const X = 1"})
		if err != nil {
			t.Fatal(err)
		}
		blobs[path] = pkg.ExportData()
	}
	imp := ImporterFromExportDataLazy(paths, func(path string) ([]byte, bool) {
		data, ok := blobs[path]
		return data, ok
	}, nil)
	if _, err := imp.Import("other/vendor/x"); err != nil {
		t.Fatal(err)
	}
	if pkg, err := imp.Import("x"); err != nil || pkg.Path() != "vendor/x" {
		t.Fatalf("import x: got %v, %v, want vendor/x", pkg, err)
	}
}
