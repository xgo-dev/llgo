package types

import (
	"go/token"
	gotypes "go/types"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/target"
)

func TestTransitiveImportCallConvPropagation(t *testing.T) {
	wasmSpec, err := target.Resolve("wasip1", "wasm", "")
	if err != nil {
		t.Fatal(err)
	}

	// Package A defines a native //llgo:cdecl function type.
	pkgA, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, nil, "example.com/a", map[string]string{
		"a.go": `package a

//llgo:cdecl
type Callback func(int32) int32
`,
	})
	if err != nil {
		t.Fatalf("check A failed: %v", err)
	}

	// Package B imports A and re-exposes a.Callback via a struct field and return type.
	impB := ImporterFromExportData(map[string][]byte{
		"example.com/a": pkgA.ExportData(),
	}, nil)
	pkgB, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, impB, "example.com/b", map[string]string{
		"b.go": `package b

import "example.com/a"

type Holder struct {
	CB a.Callback
}

func Make(cb a.Callback) Holder { return Holder{CB: cb} }
func Get(h Holder) a.Callback   { return h.CB }
`,
	})
	if err != nil {
		t.Fatalf("check B failed: %v", err)
	}

	// Package C imports ONLY B (never importing A directly!).
	impC := ImporterFromExportData(map[string][]byte{
		"example.com/a": pkgA.ExportData(),
		"example.com/b": pkgB.ExportData(),
	}, nil)
	pkgC, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, impC, "example.com/c", map[string]string{
		"c.go": `package c

import (
	"example.com/b"
	"unsafe"
)

const (
	SzTransitiveCB = unsafe.Sizeof(b.Holder{}.CB)
	SzGoFunc       = unsafe.Sizeof((func(int32) int32)(nil))
)

func top(x int32) int32 { return x + 1 }

func Use() b.Holder {
	h := b.Make(top)
	_ = b.Get(h)
	return h
}
`,
	})
	if err != nil {
		t.Fatalf("check C failed: %v (diags: %v)", err, pkgC.Diagnostics())
	}
	if got := constInt64(t, pkgC, "SzTransitiveCB"); got != 4 {
		t.Fatalf("wasm32 transitive unsafe.Sizeof(b.Holder{}.CB) = %d, want 4", got)
	}
	if got := constInt64(t, pkgC, "SzGoFunc"); got != 8 {
		t.Fatalf("wasm32 unsafe.Sizeof(func(int32) int32) = %d, want 8", got)
	}

	// Verify frozen pkgC.Type(...) retains CallConvCdecl for the transitively imported a.Callback!
	holderT := pkgC.Lookup("Use").Type().GoType().(*gotypes.Signature).Results().At(0).Type()
	cbFieldT := holderT.Underlying().(*gotypes.Struct).Field(0).Type()
	if got := pkgC.Type(cbFieldT).CallConv(); got != directive.CallConvCdecl {
		t.Fatalf("frozen pkgC.Type(b.Holder.CB).CallConv() = %v, want cdecl", got)
	}

	// Package C MUST also reject capturing closure / Go func passed to b.Make!
	badPkg, _, err := checkFilesForTest(t, wasmSpec, directive.ScopeUser, impC, "example.com/cbad", map[string]string{
		"cbad.go": `package cbad

import "example.com/b"

func Bad(g func(int32) int32) {
	k := int32(7)
	_ = b.Make(func(x int32) int32 { return x + k })
	_ = b.Make(g)
}
`,
	})
	if err == nil {
		t.Fatal("expected LLGO0202 errors for transitive cdecl Callback violations in cbad")
	}
	nCC := 0
	for _, d := range badPkg.Diagnostics() {
		if d.Code == "LLGO0202" {
			nCC++
		}
	}
	if nCC != 2 {
		t.Fatalf("expected 2 LLGO0202 diagnostics, got %d: %v", nCC, badPkg.Diagnostics())
	}
}

func TestExportDataFuncMetaVarMetaAndUintptrEscapesRoundTrip(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	rtSrc := `package rt

/*
#cgo noescape fast_c
#cgo nocallback fast_c
*/
import "C"

//llgointernal:tls
var CurG uintptr

//llgointernal:gls
var CurM uintptr

//go:linkname ExtGlobal C.ext_global
var ExtGlobal int32

//go:uintptrescapes
func Syscall(p uintptr) uintptr { return p }

//llgo:link FastC C.fast_c
//llgo:nonblocking
func FastC(p *byte) int32 { return 0 }

type Handle struct{}

//go:uintptrescapes
func (h *Handle) Call(p uintptr) uintptr { return p }

//llgo:nonblocking
func (h *Handle) Fast() int32 { return 1 }

type Gen[T any] struct {
	V T
}

//llgo:nonblocking
func (g *Gen[T]) Peek() int32 { return 2 }
`
	rtPkg, _, err := checkFilesForTest(t, spec, directive.ScopeRuntime, nil, "example.com/rt", map[string]string{
		"rt.go": rtSrc,
	})
	if err != nil {
		t.Fatalf("check rt failed: %v (diags: %v)", err, rtPkg.Diagnostics())
	}

	// Verify DecodeExportData preserves all metadata including UintptrEscapes and StorageClass.
	sum, err := DecodeExportData(rtPkg.ExportData())
	if err != nil {
		t.Fatalf("DecodeExportData failed: %v", err)
	}
	if v, ok := sum.LookupVar("CurG"); !ok || v.StorageClass != StorageTLS {
		t.Fatalf("CurG ExportVar mismatch: %+v ok=%v", v, ok)
	}
	if v, ok := sum.LookupVar("CurM"); !ok || v.StorageClass != StorageGLS {
		t.Fatalf("CurM ExportVar mismatch: %+v ok=%v", v, ok)
	}
	if v, ok := sum.LookupVar("ExtGlobal"); !ok || v.Link == nil || v.Link.TargetSym != "ext_global" {
		t.Fatalf("ExtGlobal ExportVar mismatch: %+v ok=%v", v, ok)
	}
	if fn, ok := sum.LookupFunc("Syscall"); !ok || !fn.UintptrEscapes {
		t.Fatalf("Syscall ExportFunc mismatch: %+v ok=%v", fn, ok)
	}
	if fn, ok := sum.LookupFunc("FastC"); !ok || fn.Link == nil || fn.Link.TargetSym != "fast_c" ||
		!fn.NonBlocking || !fn.NoEscape || !fn.NoCallback {
		t.Fatalf("FastC ExportFunc mismatch: %+v ok=%v", fn, ok)
	}

	// Downstream imports rt strictly via ImporterFromExportData and queries Package.Object(...).
	expImp := ImporterFromExportData(map[string][]byte{
		"example.com/rt": rtPkg.ExportData(),
	}, nil)
	appSrc := `package app

import "example.com/rt"

func Use(p *byte) uintptr {
	var h rt.Handle
	var g rt.Gen[int]
	_ = rt.CurG + rt.CurM + uintptr(rt.ExtGlobal)
	_ = rt.FastC(p) + h.Fast() + g.Peek()
	return rt.Syscall(0) + h.Call(0)
}
`
	appPkg, appInfo, err := checkFilesForTest(t, spec, directive.ScopeUser, expImp, "example.com/app", map[string]string{
		"app.go": appSrc,
	})
	if err != nil {
		t.Fatalf("check app failed: %v (diags: %v)", err, appPkg.Diagnostics())
	}

	importedRT := appPkg.GoPackage().Imports()[0]
	checkObj := func(name string) *Object {
		raw := importedRT.Scope().Lookup(name)
		if raw == nil {
			t.Fatalf("missing imported object %q", name)
		}
		return appPkg.Object(raw)
	}

	if o := checkObj("CurG"); !o.IsTLS() || o.StorageClass() != StorageTLS {
		t.Fatalf("imported CurG lost StorageTLS: %+v", o)
	}
	if o := checkObj("CurM"); !o.IsGLS() || o.StorageClass() != StorageGLS {
		t.Fatalf("imported CurM lost StorageGLS: %+v", o)
	}
	if o := checkObj("ExtGlobal"); o == nil {
		t.Fatal("missing ExtGlobal")
	} else if ls, ok := o.LinkSpec(); !ok || ls.Origin != directive.LinkOriginC || ls.TargetSym != "ext_global" {
		t.Fatalf("imported ExtGlobal lost LinkSpec: %+v ok=%v", ls, ok)
	}
	if o := checkObj("Syscall"); !o.IsUintptrEscapes() {
		t.Fatal("imported Syscall lost IsUintptrEscapes()")
	}
	if o := checkObj("FastC"); !o.IsNonBlocking() || !o.IsNoEscape() || !o.IsNoCallback() {
		t.Fatalf("imported FastC lost call flags: nb=%v ne=%v nc=%v", o.IsNonBlocking(), o.IsNoEscape(), o.IsNoCallback())
	} else if ls, ok := o.LinkSpec(); !ok || ls.TargetSym != "fast_c" || !ls.IsPullOnly {
		t.Fatalf("imported FastC lost LinkSpec: %+v ok=%v", ls, ok)
	}

	// Verify methods (both concrete Handle and instantiated generic Gen[int]) preserved metadata!
	sawHandleCall := false
	sawHandleFast := false
	sawGenPeek := false
	for _, sel := range appInfo.Selections {
		fn, ok := sel.Obj().(*gotypes.Func)
		if !ok {
			continue
		}
		oh := appPkg.Object(fn)
		switch fn.Name() {
		case "Call":
			sawHandleCall = true
			if !oh.IsUintptrEscapes() {
				t.Fatal("imported Handle.Call method lost IsUintptrEscapes()")
			}
		case "Fast":
			sawHandleFast = true
			if !oh.IsNonBlocking() {
				t.Fatal("imported Handle.Fast method lost IsNonBlocking()")
			}
		case "Peek":
			sawGenPeek = true
			if !oh.IsNonBlocking() {
				t.Fatal("imported instantiated Gen[int].Peek method lost IsNonBlocking()")
			}
		}
	}
	if !sawHandleCall || !sawHandleFast || !sawGenPeek {
		t.Fatalf("missing expected method selections: call=%v fast=%v peek=%v", sawHandleCall, sawHandleFast, sawGenPeek)
	}
}

func TestExportDataFBoundedGenericRoundTrip(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	libSrc := `package fbound

type Self[T Self[T]] interface {
	Clone() T
}

type Box[T Self[T]] struct {
	Val  T
	Next *Box[T]
}

type A[T interface {
	A[T]
	B[T]
}] interface {
	ToB() T
}

type B[U interface {
	A[U]
	B[U]
}] interface {
	ToA() U
}

func Duplicate[T Self[T]](x T) T {
	return x.Clone()
}

func Wrap[T Self[T]](x T) *Box[T] {
	return &Box[T]{Val: x}
}
`
	libPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/fbound", map[string]string{
		"fbound.go": libSrc,
	})
	if err != nil {
		t.Fatalf("check fbound failed: %v (diags: %v)", err, libPkg.Diagnostics())
	}

	imp := ImporterFromExportData(map[string][]byte{
		"example.com/fbound": libPkg.ExportData(),
	}, nil)

	appSrc := `package app

import "example.com/fbound"

type Item struct{ V int }

func (i Item) Clone() Item { return i }

type Peer struct{}

func (p Peer) ToB() Peer { return p }
func (p Peer) ToA() Peer { return p }

func Use() (Item, *fbound.Box[Item], fbound.A[Peer], fbound.B[Peer]) {
	var a fbound.A[Peer] = Peer{}
	var b fbound.B[Peer] = a.ToB()
	return fbound.Duplicate(Item{V: 7}), fbound.Wrap(Item{V: 9}), a, b
}
`
	appPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, imp, "example.com/app", map[string]string{
		"app.go": appSrc,
	})
	if err != nil {
		t.Fatalf("downstream F-bounded generic check failed: %v (diags: %v)", err, appPkg.Diagnostics())
	}
}

func TestExportDataGenericAndRecursiveAliasRoundTrip(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	libSrc := `package aliases

type ARef = *ZRec

type ZRec struct {
	Val  int
	Self ARef
}

type ALnk[T any] = *ZNode[T]

type ZNode[T any] struct {
	Val  T
	Next ALnk[T]
}

type SliceOf[T any] = []T

type Pair[K comparable, V any] = map[K]V

func MakeInts() SliceOf[int] { return nil }
func MakeLink(v int) ALnk[int] { return &ZNode[int]{Val: v} }
`
	libPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/aliases", map[string]string{
		"aliases.go": libSrc,
	})
	if err != nil {
		t.Fatalf("check aliases failed: %v (diags: %v)", err, libPkg.Diagnostics())
	}

	imp := ImporterFromExportData(map[string][]byte{
		"example.com/aliases": libPkg.ExportData(),
	}, nil)

	importedPkg, err := imp.Import("example.com/aliases")
	if err != nil {
		t.Fatalf("Import(aliases) failed: %v", err)
	}
	sliceOfOrig := importedPkg.Scope().Lookup("SliceOf").Type().(*gotypes.Alias)
	makeIntsSig := importedPkg.Scope().Lookup("MakeInts").Type().(*gotypes.Signature)
	retAlias, ok := makeIntsSig.Results().At(0).Type().(*gotypes.Alias)
	if !ok {
		t.Fatalf("expected MakeInts return type to stay *gotypes.Alias, got %T", makeIntsSig.Results().At(0).Type())
	}
	if retAlias.Origin() != sliceOfOrig {
		t.Fatalf("instantiated alias Origin() mismatch: got %v, want %v", retAlias.Origin(), sliceOfOrig)
	}
	if retAlias.TypeArgs().Len() != 1 || retAlias.TypeArgs().At(0) != gotypes.Typ[gotypes.Int] {
		t.Fatalf("instantiated alias TypeArgs() mismatch: %v", retAlias.TypeArgs())
	}

	appSrc := `package app

import "example.com/aliases"

func Use() (aliases.SliceOf[string], aliases.Pair[string, int], aliases.ALnk[int], aliases.ARef) {
	var xs aliases.SliceOf[int] = aliases.MakeInts()
	_ = xs
	n := aliases.MakeLink(42)
	n.Next = n
	r := &aliases.ZRec{Val: 1}
	r.Self = r
	return aliases.SliceOf[string]{"ok"}, aliases.Pair[string, int]{"a": 1}, n, r
}
`
	appPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, imp, "example.com/app", map[string]string{
		"app.go": appSrc,
	})
	if err != nil {
		t.Fatalf("downstream generic/recursive alias check failed: %v (diags: %v)", err, appPkg.Diagnostics())
	}
}

func TestCallConvRedeclarationDefineRejectsCaptureAndMismatch(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	okSrc := `package redecl

//llgo:cdecl
type CB func(int32) int32

func top(x int32) int32 { return x * 2 }

func Good() (CB, error) {
	var cb CB
	cb, err := top, error(nil)
	return cb, err
}
`
	if pkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/redeclok", map[string]string{
		"ok.go": okSrc,
	}); err != nil {
		t.Fatalf("expected valid := redeclaration to pass, got %v (diags: %v)", err, pkg.Diagnostics())
	}

	badSrc := `package redeclbad

//llgo:cdecl
type CB func(int32) int32

func Bad(g func(int32) int32) {
	k := int32(9)
	var cb CB
	cb, err1 := func(x int32) int32 { return x + k }, error(nil)
	cb, err2 := g, error(nil)
	g, err3 := cb, error(nil)
	_, _, _, _, _ = cb, g, err1, err2, err3
}
`
	badPkg, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/redeclbad", map[string]string{
		"bad.go": badSrc,
	})
	if err == nil {
		t.Fatal("expected LLGO0202 errors for := redeclarations with capturing closure / callconv mismatch")
	}
	nCC := 0
	for _, d := range badPkg.Diagnostics() {
		if d.Code == "LLGO0202" {
			nCC++
		}
	}
	if nCC != 3 {
		t.Fatalf("expected 3 LLGO0202 diagnostics, got %d: %v", nCC, badPkg.Diagnostics())
	}
}

type barrierFallbackImporter struct {
	started1 chan struct{}
	started2 chan struct{}
	sharedN  atomic.Int32
}

func (b *barrierFallbackImporter) Import(path string) (*gotypes.Package, error) {
	switch path {
	case "example.com/fb1":
		close(b.started1)
		select {
		case <-b.started2:
		case <-time.After(3 * time.Second):
			return nil, gotypes.Error{Msg: "deadlock: global lock held across fallback.Import"}
		}
		p := gotypes.NewPackage(path, "fb1")
		p.MarkComplete()
		return p, nil
	case "example.com/fb2":
		close(b.started2)
		select {
		case <-b.started1:
		case <-time.After(3 * time.Second):
			return nil, gotypes.Error{Msg: "deadlock: global lock held across fallback.Import"}
		}
		p := gotypes.NewPackage(path, "fb2")
		p.MarkComplete()
		return p, nil
	case "example.com/shared":
		b.sharedN.Add(1)
		time.Sleep(15 * time.Millisecond)
		p := gotypes.NewPackage(path, "shared")
		p.MarkComplete()
		return p, nil
	default:
		return nil, gotypes.Error{Msg: "unknown " + path}
	}
}

func TestExportImporterFallbackUnlockedConcurrency(t *testing.T) {
	fb := &barrierFallbackImporter{
		started1: make(chan struct{}),
		started2: make(chan struct{}),
	}
	imp := ImporterFromExportData(nil, fb)

	// 1. Two independent fallback imports MUST proceed concurrently without deadlock.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = imp.Import("example.com/fb1")
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = imp.Import("example.com/fb2")
	}()
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent fallback imports failed: err1=%v err2=%v", errs[0], errs[1])
	}

	// 2. Concurrent imports of the same fallback path share one in-flight call.
	const n = 8
	pkgs := make([]*gotypes.Package, n)
	wg.Add(n)
	for i := range n {
		go func(idx int) {
			defer wg.Done()
			p, err := imp.Import("example.com/shared")
			if err != nil {
				t.Errorf("Import(shared)[%d] failed: %v", idx, err)
				return
			}
			pkgs[idx] = p
		}(i)
	}
	wg.Wait()
	if got := fb.sharedN.Load(); got != 1 {
		t.Fatalf("expected singleflight fallback.Import count == 1, got %d", got)
	}
	for i := 1; i < n; i++ {
		if pkgs[i] != pkgs[0] {
			t.Fatalf("concurrent Import(shared) returned distinct *gotypes.Package instances")
		}
	}
}

func TestExportImporterConcurrentCyclicBlobsNoDeadlock(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}

	// Build two valid export blobs that mutually reference each other:
	// cyca.A references *cycb.B and cycb.B references *cyca.A.
	stubB := gotypes.NewPackage("example.com/cycb", "cycb")
	stubBNamed := gotypes.NewNamed(
		gotypes.NewTypeName(token.NoPos, stubB, "B", nil),
		gotypes.NewStruct(nil, nil),
		nil,
	)
	stubB.Scope().Insert(stubBNamed.Obj())
	stubB.MarkComplete()

	pkgA, _, err := checkFilesForTest(t, spec, directive.ScopeUser, stubMapImporter{"example.com/cycb": stubB}, "example.com/cyca", map[string]string{
		"a.go": `package cyca
import "example.com/cycb"
type A struct { Peer *cycb.B }
`,
	})
	if err != nil {
		t.Fatalf("check cyca failed: %v", err)
	}

	stubA := gotypes.NewPackage("example.com/cyca", "cyca")
	stubANamed := gotypes.NewNamed(
		gotypes.NewTypeName(token.NoPos, stubA, "A", nil),
		gotypes.NewStruct(nil, nil),
		nil,
	)
	stubA.Scope().Insert(stubANamed.Obj())
	stubA.MarkComplete()

	pkgB, _, err := checkFilesForTest(t, spec, directive.ScopeUser, stubMapImporter{"example.com/cyca": stubA}, "example.com/cycb", map[string]string{
		"b.go": `package cycb
import "example.com/cyca"
type B struct { Peer *cyca.A }
`,
	})
	if err != nil {
		t.Fatalf("check cycb failed: %v", err)
	}

	blobA := pkgA.ExportData()
	blobB := pkgB.ExportData()

	for iter := range 20 {
		imp := ImporterFromExportData(map[string][]byte{
			"example.com/cyca": blobA,
			"example.com/cycb": blobB,
		}, nil)

		done := make(chan struct{})
		errs := make([]error, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, errs[0] = imp.Import("example.com/cyca")
		}()
		go func() {
			defer wg.Done()
			<-start
			_, errs[1] = imp.Import("example.com/cycb")
		}()
		close(start)
		go func() {
			wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("iter %d: concurrent cyclic export import deadlocked", iter)
		}
		for i, e := range errs {
			if e == nil || !strings.Contains(e.Error(), "cyclic package import") {
				t.Fatalf("iter %d goroutine %d: expected cyclic package import error, got %v", iter, i, e)
			}
		}
	}
}

type stubMapImporter map[string]*gotypes.Package

func (m stubMapImporter) Import(path string) (*gotypes.Package, error) {
	if p, ok := m[path]; ok {
		return p, nil
	}
	return nil, gotypes.Error{Msg: "unknown " + path}
}

func TestExportRoundTripPreservesByteAndRuneAliases(t *testing.T) {
	spec, err := target.Resolve("linux", "amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	pkgA, _, err := checkFilesForTest(t, spec, directive.ScopeUser, nil, "example.com/aliases", map[string]string{
		"a.go": `package aliases

type Formatter interface {
	Format(verb rune)
}

func TakeByte(b byte)     {}
func TakeUint8(u uint8)   {}
func TakeRune(r rune)     {}
func TakeInt32(i int32)   {}
func TakeBytes(p []byte)  {}
`,
	})
	if err != nil {
		t.Fatalf("check A failed: %v", err)
	}
	imp := ImporterFromExportData(map[string][]byte{
		"example.com/aliases": pkgA.ExportData(),
	}, nil)
	gotPkg, err := imp.Import("example.com/aliases")
	if err != nil {
		t.Fatalf("import aliases failed: %v", err)
	}
	checkParamStr := func(fnName, want string) {
		t.Helper()
		fn, ok := gotPkg.Scope().Lookup(fnName).(*gotypes.Func)
		if !ok {
			t.Fatalf("missing func %s", fnName)
		}
		got := fn.Type().(*gotypes.Signature).Params().At(0).Type().String()
		if got != want {
			t.Fatalf("%s param type = %q, want %q", fnName, got, want)
		}
	}
	checkParamStr("TakeByte", "byte")
	checkParamStr("TakeUint8", "uint8")
	checkParamStr("TakeRune", "rune")
	checkParamStr("TakeInt32", "int32")
	checkParamStr("TakeBytes", "[]byte")

	iface := gotPkg.Scope().Lookup("Formatter").Type().Underlying().(*gotypes.Interface)
	if got := iface.Method(0).Type().(*gotypes.Signature).Params().At(0).Type().String(); got != "rune" {
		t.Fatalf("Formatter.Format param type = %q, want %q", got, "rune")
	}
}
