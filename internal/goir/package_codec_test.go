package goir_test

import (
	"bytes"
	"crypto/sha256"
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

func TestPackageSnapshotDerivedCall(t *testing.T) {
	p := goir.NewPackage("lib", 8, 4)
	i := p.AddBasicType(goir.TypeInt32)
	sig := p.AddFuncType(nil, []goir.TypeID{i}, directive.CallConvGo, false)
	global := goir.Global{Sym: "lib.x", TypeID: i, Section: ".fast", Align: 16, Weak: true, Volatile: true}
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
	p.Freeze()
	raw, err := goir.EncodePackage(p)
	if err != nil {
		t.Fatal(err)
	}
	q, err := goir.DecodePackage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := q.Global(0); got.Section != global.Section || got.Align != global.Align || !got.Weak || !got.Volatile || !bytes.Equal(got.DataCopy(), global.DataCopy()) {
		t.Fatal("global metadata or contents changed")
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
	badData := bytes.Clone(raw)
	badData[10] ^= 1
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
		"corrupt":   badData,
		"truncated": checksum(body[:len(body)-1]),
		"trailing":  checksum(append(bytes.Clone(body), 1)),
	} {
		if _, err := goir.DecodePackage(data); err == nil {
			t.Errorf("accepted %s snapshot", name)
		}
	}
}
