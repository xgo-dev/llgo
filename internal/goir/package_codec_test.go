package goir_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/target"
)

func TestPackageSnapshotRoundTrip(t *testing.T) {
	spec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}
	const src = `package lib

//go:wasmimport host get
func get(x int32) int32

//go:wasmexport entry
func Entry(n int32) int32 { return get(n) }

type Node struct { Next *Node; N int }
var Root = &Node{N: 123}

//go:embed data.bin
var Data []byte

func init() { Root.N += len(Data) }

//go:noinline
func private(n *Node) (total int) {
    defer func(){ total++ }()
    for n != nil { total += n.N; n = n.Next }
    return
}
`
	files := map[string][]byte{"data.bin": {0, 255, 1}}
	p := buildFromSource(t, "example.com/lib", src, spec, directive.ScopeRuntime, nil, files)
	data, err := goir.EncodePackage(p)
	if err != nil {
		t.Fatal(err)
	}
	copyOfData := bytes.Clone(data)
	q, err := goir.DecodePackage(data)
	if err != nil {
		t.Fatal(err)
	}
	clear(data) // Dropping the transport buffer must leave a self-contained package.
	if !q.IsFrozen() || q.Print() != p.Print() || q.NumTypes() != p.NumTypes() || q.NumSymbols() != p.NumSymbols() || q.NumGlobals() != p.NumGlobals() {
		t.Fatal("decoded package differs from the original")
	}
	for i := range p.NumSymbols() {
		if q.Symbol(goir.SymID(i)) != p.Symbol(goir.SymID(i)) {
			t.Fatalf("symbol %d was remapped", i)
		}
	}
	for i := range p.NumFuncs() {
		orig, decoded := p.FuncAt(i), q.FuncAt(i)
		if orig.SigID() != decoded.SigID() || orig.NumValues() != decoded.NumValues() || orig.Loc() != decoded.Loc() || goir.FuncBodyHash(orig) != goir.FuncBodyHash(decoded) {
			t.Fatalf("signature, location or body changed for %s", orig.Sym())
		}
	}
	private := q.Func("example.com/lib.private")
	if !private.IsDefined() || private.NumResultSlots() != 1 || private.ResultSlot(0) == 0 || private.ResultSlot(0) != p.Func(private.Sym()).ResultSlot(0) {
		t.Fatal("lost non-inline function or its named result slot")
	}
	if imp := q.Func("host.get"); !imp.IsDecl() || imp.WasmImportMod() != "host" || imp.WasmImportName() != "get" || q.Func("entry").WasmExportName() != "entry" {
		t.Fatal("lost WebAssembly import or export")
	}
	root, ok := findGoIRGlobal(q, "example.com/lib.Root")
	if !ok || root.RelocsLen() != 1 || root.Reloc(0).Sym == "" || q.NumInitSyms() != 1 || q.Symbol(q.InitSym(0)) != "example.com/lib.init" {
		t.Fatal("lost static initializer or package init")
	}
	if q.NumEmbeds() != 1 || !bytes.Equal(q.Embed(0).DataCopy(), files["data.bin"]) || q.Embed(0).SHA256() != p.Embed(0).SHA256() {
		t.Fatal("lost embed payload")
	}
	if q.Summary().Hash != p.Summary().Hash {
		t.Fatal("summary hash changed")
	}
	rebuilt, err := goir.EncodePackage(q)
	if err != nil || !bytes.Equal(rebuilt, copyOfData) {
		t.Fatalf("non-deterministic snapshot: %v", err)
	}
	selected := map[string]bool{private.Sym(): true}
	want, err := goir.EncodeExportedBodies(p, selected)
	if err != nil {
		t.Fatal(err)
	}
	got, err := goir.EncodeExportedBodies(q, selected)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("cross-package export changed: %v", err)
	}
}

func TestPackageSnapshotLargeStruct(t *testing.T) {
	const n = 1<<16 + 1
	p := goir.NewPackage("lib", 8, 8)
	b := p.AddBasicType(goir.TypeUint8)
	fields := make([]goir.FieldDesc, n)
	for i := range fields {
		fields[i] = goir.FieldDesc{Name: "_", TypeID: b}
	}
	fields[n-1].Name = "Last"
	id := p.AddStructType("lib.Large", fields)
	p.Freeze()
	raw, err := goir.EncodePackage(p)
	if err != nil {
		t.Fatal(err)
	}
	q, err := goir.DecodePackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := q.Type(id); got.NumFields() != n || got.Field(n-1) != p.Type(id).Field(n-1) {
		t.Fatal("large struct lost fields during snapshot round trip")
	}

	// Leave the count intact but truncate the fields and refresh the checksum.
	body := raw[:len(raw)/2]
	sum := sha256.Sum256(body)
	if _, err := goir.DecodePackage(append(body, sum[:]...)); err == nil || !strings.Contains(err.Error(), "exceeds remaining input") {
		t.Fatalf("truncated field table: %v", err)
	}
}

func TestPackageSnapshotDerivedCall(t *testing.T) {
	p := goir.NewPackage("lib", 8, 4)
	p.SetPkgName("example.com/dep/v2", "dep")
	p.SetPkgName("example.com/other", "alias")
	i := p.AddBasicType(goir.TypeInt32)
	sig := p.AddFuncType(nil, []goir.TypeID{i}, directive.CallConvGo, false)
	global := goir.Global{Sym: "lib.x", TypeID: i, Align: 16, Weak: true, Internal: true}
	global.SetData([]byte{0, 255, 1, 2})
	p.AddGlobal(global)
	id := p.AddSymbol("lib.call") // SymID zero is a valid, non-empty symbol.
	p.AddSymbol("lib.call")
	p.NewFunc("lib.call", sig)
	addCaller := func(p *goir.Package, sym string) {
		fb := p.NewFuncBuilder(sym, sig)
		b := fb.NewBlock()
		results, _ := fb.AddCall(b.BlockID(), fb.InitMem(), id, []goir.TypeID{i})
		b.Set(goir.Ret(results[0]))
		p.AddFunc(fb)
	}
	addCaller(p, "lib.first")
	p.SetSummary(&goir.RawSummary{PkgPath: "lib", Funcs: []goir.FuncSummary{
		{Sym: "lib.first", InlineCandidate: true}, {Sym: "lib.call"},
	}})
	p.Freeze()
	raw, err := goir.EncodePackage(p)
	if err != nil {
		t.Fatal(err)
	}
	q, err := goir.DecodePackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := q.Global(0); got.Align != global.Align || !got.Weak || !got.Internal || !bytes.Equal(got.DataCopy(), global.DataCopy()) {
		t.Fatal("global metadata or contents changed")
	}
	if q.PkgShortName("example.com/dep/v2") != "dep" || q.PkgShortName("example.com/other") != "alias" {
		t.Fatal("declared package names for cross-package RTTI changed")
	}
	if !q.IsSummaryInlineCandidate("lib.first") || q.IsSummaryInlineCandidate("lib.call") {
		t.Fatal("inline candidate index changed across snapshot")
	}
	work := q.Derive()
	addCaller(work, "lib.second")
	if work.InternSymbol("lib.call") != id || work.NumTypes() != p.NumTypes() || q.NumFuncs() != 2 || work.AddrSize() != 4 || work.WordSize() != 8 {
		t.Fatal("derivation changed symbol IDs, call tuple IDs, source package or layout")
	}
	if err := work.VerifyAndFreeze(); err != nil {
		t.Fatal(err)
	}
	if _, err := goir.EncodePackage(work); err == nil {
		t.Fatal("accepted a derived package")
	}
}

func TestPackageSnapshotRejectsInvalidInput(t *testing.T) {
	p := goir.NewPackage("p", 8, 8)
	if _, err := goir.EncodePackage(p); err == nil {
		t.Fatal("accepted mutable input")
	}
	p.Freeze()
	compact, err := goir.EncodeExportedBodies(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := goir.DecodeExportedBodies(compact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := goir.EncodePackage(partial); err == nil {
		t.Fatal("accepted partial cross-package view")
	}
	raw, err := goir.EncodePackage(p)
	if err != nil {
		t.Fatal(err)
	}
	badChecksum := bytes.Clone(raw)
	badChecksum[len(badChecksum)-1] ^= 1
	// Exercise structural checks even for payloads with a valid checksum.
	checksum := func(body []byte) []byte {
		h := sha256.Sum256(body)
		return append(bytes.Clone(body), h[:]...)
	}
	body := raw[:len(raw)-sha256.Size]
	wrongVersion := bytes.Clone(body)
	wrongVersion[7]++
	for name, data := range map[string][]byte{
		"compact":   compact,
		"version":   checksum(wrongVersion),
		"empty":     nil,
		"checksum":  badChecksum,
		"truncated": checksum(body[:len(body)-1]),
		"trailing":  checksum(append(bytes.Clone(body), 1)),
	} {
		if _, err := goir.DecodePackage(data); err == nil {
			t.Errorf("accepted %s snapshot", name)
		}
	}
}

func TestPackageSnapshotRejectsInvalidMetadata(t *testing.T) {
	const path = "snapshot"
	p := goir.NewPackage(path, 8, 8)
	i := p.AddBasicType(goir.TypeInt32)
	void := p.AddBasicType(goir.TypeVoid)
	sig := p.AddFuncType(nil, []goir.TypeID{i}, directive.CallConvGo, false)
	fb := p.NewFuncBuilder("caller", sig)
	fb.SetWasmExport("wasmName")
	b := fb.NewBlock()
	results, _ := fb.AddCall(b.BlockID(), fb.InitMem(), p.AddSymbol("callee"), []goir.TypeID{i})
	b.Set(goir.Ret(results[0]))
	p.AddFunc(fb)
	tuple := goir.TypeID(p.NumTypes() - 1)
	p.AddGlobal(goir.Global{Sym: "global", TypeID: i})
	p.SetSummary(&goir.RawSummary{PkgPath: path})
	p.Freeze()
	raw, err := goir.EncodePackage(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := goir.DecodePackage(raw); err != nil {
		t.Fatal(err)
	}

	// Locate the single-byte fields in this small fixture by their preceding
	// strings. Change one at a time and recompute the transport checksum.
	body := raw[:len(raw)-sha256.Size]
	after := func(s string) int {
		t.Helper()
		at := bytes.Index(body, []byte(s))
		if at < 0 {
			t.Fatalf("missing fixture marker %q", s)
		}
		return at + len(s)
	}
	reject := func(off int, replacement []byte, want string) {
		t.Helper()
		data := append(bytes.Clone(body[:off]), replacement...)
		data = append(data, body[off+1:]...)
		sum := sha256.Sum256(data)
		if _, err := goir.DecodePackage(append(data, sum[:]...)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("replacing byte %d with %x: got %v, want %q", off, replacement, err, want)
		}
	}
	reject(after(path)-1, []byte{'x'}, "summary package path mismatch")
	reject(after(path)+3, []byte{255}, "invalid type kind") // word size, address size, type count
	reject(after("caller"), []byte{byte(i)}, "invalid function table")
	reject(after("wasmName"), []byte{1}, "invalid empty value arena")
	// The last tuple element precedes the symbol count and callee name length.
	reject(after("callee")-len("callee")-3, []byte{byte(i)}, "invalid call tuple")
	g := after("global")
	for _, id := range []goir.TypeID{p.MemType(), void, tuple, 100} {
		reject(g, []byte{byte(id)}, "invalid global type")
	}
	reject(g+3, []byte{128}, "invalid global flags")
	reject(g+4, binary.AppendVarint(nil, 1<<31), "invalid alignment")

	bad := goir.NewPackage(path, 8, 8)
	bad.SetSummary(&goir.RawSummary{PkgPath: "other"})
	bad.Freeze()
	if _, err := goir.EncodePackage(bad); err == nil || !strings.Contains(err.Error(), "summary package path mismatch") {
		t.Fatalf("mismatched summary: %v", err)
	}
	bad = goir.NewPackage(path, 8, 8)
	bad.AddGlobal(goir.Global{Sym: "global", TypeID: bad.AddBasicType(goir.TypeVoid)})
	bad.Freeze()
	if _, err := goir.EncodePackage(bad); err == nil || !strings.Contains(err.Error(), "invalid global type") {
		t.Fatalf("void global: %v", err)
	}
}

func TestImportRetainsCrossPackageIdentity(t *testing.T) {
	const path = "example.com/private/v2"
	const src = `package dep

type Box struct{ hidden int }
type Reader interface{ read() int }

func Make(r Reader) Box { return Box{hidden: read(r)} }

//go:norace
func read(r Reader) int { return r.read() }
`
	p := buildFromSource(t, path, src, nil, directive.ScopeUser, nil, nil)
	compact, err := goir.EncodeExportedBodies(p, map[string]bool{path + ".Make": true})
	if err != nil {
		t.Fatal(err)
	}
	warm, err := goir.DecodeExportedBodies(compact)
	if err != nil {
		t.Fatal(err)
	}
	for _, view := range []*goir.Package{p, warm} {
		raw, err := goir.EncodeImport(view)
		if err != nil {
			t.Fatal(err)
		}
		if view == warm && !bytes.Equal(raw, compact) {
			t.Fatal("transport changed the selective export")
		}
		got, err := goir.DecodeImport(raw)
		if err != nil {
			t.Fatal(err)
		}
		makeFn := got.Func(path + ".Make")
		if !makeFn.IsDefined() || goir.FuncBodyHash(makeFn) != goir.FuncBodyHash(view.Func(path+".Make")) {
			t.Fatal("import lost selected body or remapped its calls")
		}
		read := got.Func(path + ".read")
		if !read.Valid() || read.IsDecl() != (view == warm) {
			t.Fatal("import changed the available definitions")
		}
		if !read.IsNoRace() || makeFn.IsNoRace() {
			t.Fatal("import changed //go:norace policy")
		}
		sig := makeFn.Sig()
		if got.PkgShortName(path) != "dep" || sig.Result(0).Field(0).PkgPath != path || sig.Param(0).Method(0).PkgPath != path {
			t.Fatal("import lost declared package name or unexported member identity")
		}
	}
}
