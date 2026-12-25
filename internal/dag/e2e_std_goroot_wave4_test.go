package dag_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_StdGorootWave4Parity verifies all four Wave-4 stdlib & GOROOT
// compatibility buckets natively end-to-end against stock `go run .`:
//  1. Bucket 1: Recoverable nil-pointer dereferences (nil closure, deferred nil
//     func, nil interface call, (*T)(nil) value-receiver thunk on 0B/small/>64B,
//     oversized >64 KiB struct nil deref, promoted ptr-receiver on nil embedded
//     ptr, nil interface method value, elided ptr complit, map index to array).
//  2. Bucket 2: Compiled RTTI typelinks registry (reflect.FuncOf/SliceOf/PointerTo
//     type assertion identity, encoding/json.Marshal on value-receiver Marshaler
//     without *T referenced, fmt %#v struct formatting).
//  3. Bucket 3: //go:embed payload wiring for string, writable []byte, and
//     embed.FS (ReadFile, ReadDir, nested directories, all: hidden files).
//  4. Bucket 4: Go 1.27 generic methods on non-generic and generic receivers
//     (direct calls, inference, method values, method expressions, defer,
//     recursive List[E].Apply[P], and math/rand/v2.(*Rand).N).
func TestE2E_StdGorootWave4Parity(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/wave4parity\n\ngo 1.27\n")
	writeTestFile(t, modDir, "assets/hello.txt", "hello wave4")
	writeTestFile(t, modDir, "assets/.secret.txt", "hidden-ok")
	writeTestFile(t, modDir, "assets/nested/info.txt", "deep-data")
	writeTestFile(t, modDir, "main.go", `package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"reflect"
	"strings"
)

// --- Bucket 1 types ---

type ZeroVal struct{}
func (ZeroVal) Tag() string { return "zero" }

type SmallVal struct{ X int }
func (s SmallVal) Tag() string { return fmt.Sprintf("small:%d", s.X) }

type BigVal struct{ Pad [80]byte; X int }
func (b BigVal) Tag() string { return fmt.Sprintf("big:%d", b.X) }

type HugeStruct struct {
	Pad [128 << 10]byte
	End int
}

type Tagger interface{ Tag() string }

type Inner struct{ V int }
func (p *Inner) IsNil() bool { return p == nil }

type Outer struct{ *Inner }

type Pair struct{ A, B int }

func catchPanic(f func()) (panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	f()
	return false
}

func testBucket1() string {
	// 1. Nil closure call
	var nilFn func()
	p1 := catchPanic(func() { nilFn() })

	// 2. Deferred nil func call
	p2 := catchPanic(func() {
		var df func()
		defer df()
	})

	// 3. Nil interface call
	var nilIf Tagger
	p3 := catchPanic(func() { _ = nilIf.Tag() })

	// 4. Value-receiver thunks on (*T)(nil) for 0B, small, >64B
	var tz Tagger = (*ZeroVal)(nil)
	var ts Tagger = (*SmallVal)(nil)
	var tb Tagger = (*BigVal)(nil)
	p4z := catchPanic(func() { _ = tz.Tag() })
	p4s := catchPanic(func() { _ = ts.Tag() })
	p4b := catchPanic(func() { _ = tb.Tag() })

	// 5. Huge >64 KiB struct nil dereference (must not overflow OS stack)
	var huge *HugeStruct
	p5 := catchPanic(func() { _ = huge.End })

	// 6. Promoted pointer-receiver method on nil embedded pointer (must NOT panic)
	var o Outer
	promNil := o.IsNil()

	// 7. Method value on nil interface (must panic eagerly)
	p7 := catchPanic(func() { _ = nilIf.Tag })

	// 8. Elided pointer composite literal
	pairs := []*Pair{{1, 2}, {3, 4}}
	pSum := pairs[0].A + pairs[0].B + pairs[1].A + pairs[1].B

	// 9. Map index into array element
	m := map[int][2]int{7: {10, 32}}
	mVal := m[7][0] + m[7][1]

	// 10. Struct field holding slice/map of funcs (FieldVal index call)
	type FnHolder struct {
		fns  []func(int) int
		fmap map[string]func(int) int
	}
	fh := FnHolder{
		fns:  []func(int) int{func(x int) int { return x * 2 }},
		fmap: map[string]func(int) int{"k": func(x int) int { return x + 5 }},
	}
	fvSum := fh.fns[0](7) + fh.fmap["k"](9)

	return fmt.Sprintf("b1=%t,%t,%t,%t,%t,%t,%t,%t,%t,%d,%d,%d",
		p1, p2, p3, p4z, p4s, p4b, p5, promNil, p7, pSum, mVal, fvSum)
}

// --- Bucket 2 types ---

type M int
func (M) UniqueMethod(x int) int { return x + 1 }

type CustomMarshaler struct{}
func (CustomMarshaler) MarshalJSON() ([]byte, error) { return []byte("42"), nil }

func testBucket2() string {
	// 1. reflect.FuncOf/SliceOf/PointerTo/ChanOf return compiled RTTI descriptors so type identity & assertions pass.
	var fn any = func(m M) int { return m.UniqueMethod(10) }
	ft := reflect.FuncOf([]reflect.Type{reflect.TypeFor[M]()}, []reflect.Type{reflect.TypeFor[int]()}, false)
	fnVal := reflect.ValueOf(fn)
	sameFuncType := fnVal.Type() == ft
	_, assertOK := fn.(func(M) int)
	sameSliceType := reflect.SliceOf(reflect.TypeFor[M]()) == reflect.TypeFor[[]M]()
	samePtrType := reflect.PointerTo(reflect.TypeFor[M]()) == reflect.TypeFor[*M]()
	sameChanRecvType := reflect.ChanOf(reflect.BothDir, reflect.TypeFor[<-chan int]()) == reflect.TypeFor[chan (<-chan int)]()

	// 2. encoding/json.Marshal on value-receiver Marshaler without *CustomMarshaler anywhere.
	raw, err := json.Marshal(CustomMarshaler{})
	if err != nil {
		panic(err)
	}

	// 3. Struct formatting with %#v matches Go reflect.Type.String().
	type Local struct{ K int }
	sFmt := fmt.Sprintf("%#v", Local{K: 9})

	return fmt.Sprintf("b2=%t,%t,%t,%t,%t,%s,%s",
		sameFuncType, assertOK, sameSliceType, samePtrType, sameChanRecvType, string(raw), sFmt)
}

// --- Bucket 3 embeds ---

//go:embed assets/hello.txt
var helloStr string

//go:embed assets/hello.txt
var helloBytes []byte

//go:embed assets
var assetsFS embed.FS

//go:embed all:assets
var allAssetsFS embed.FS

func testBucket3() string {
	helloBytes[0] = 'H'
	b1, err := assetsFS.ReadFile("assets/hello.txt")
	if err != nil {
		panic(err)
	}
	b2, err := assetsFS.ReadFile("assets/nested/info.txt")
	if err != nil {
		panic(err)
	}
	_, hiddenErr := assetsFS.ReadFile("assets/.secret.txt")
	b3, err := allAssetsFS.ReadFile("assets/.secret.txt")
	if err != nil {
		panic(err)
	}
	var walked []string
	if err := fs.WalkDir(assetsFS, "assets", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			walked = append(walked, p+"/")
		} else {
			walked = append(walked, p)
		}
		return nil
	}); err != nil {
		panic(err)
	}
	return fmt.Sprintf("b3=%s|%s|%s|%s|%t|%s|%s",
		helloStr, string(helloBytes), string(b1), string(b2), hiddenErr != nil, string(b3), strings.Join(walked, ","))
}

// --- Bucket 4 types (Go 1.27 generic methods) ---

type Adder struct{ Base int }
func (a *Adder) Add[T ~int | ~int64](x T) T { return x + T(a.Base) }

type List[E any] struct {
	Head E
	Tail *List[E]
}

func (l List[E]) Apply[P any](f func(E) P) List[P] {
	var out List[P]
	out.Head = f(l.Head)
	if l.Tail != nil {
		next := l.Tail.Apply(f)
		out.Tail = &next
	}
	return out
}

func testBucket4() string {
	a := &Adder{Base: 5}
	v1 := a.Add[int](10)
	v2 := a.Add(int64(20))
	mv := a.Add[int]
	me := (*Adder).Add[int64]
	v3 := mv(1) + int(me(a, 2))

	deferOut := 0
	func() {
		defer func() { deferOut = a.Add(3) }()
	}()

	xs := List[int]{Head: 2, Tail: &List[int]{Head: 4}}
	ys := xs.Apply(func(n int) int64 { return int64(n * 10) })

	rng := rand.New(rand.NewPCG(1, 2))
	rn := rng.N(int64(100))

	return fmt.Sprintf("b4=%d,%d,%d,%d,%d,%d,%d",
		v1, v2, v3, deferOut, ys.Head, ys.Tail.Head, rn)
}

func main() {
	fmt.Println(testBucket1())
	fmt.Println(testBucket2())
	fmt.Println(testBucket3())
	fmt.Println(testBucket4())
}
`)

	wantOut := runStockGoRunRaw(t, modDir)

	binPath := filepath.Join(t.TempDir(), "wave4parity")
	cfg := build.Config{
		Dir:        modDir,
		OutputPath: binPath,
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}
	if _, _, err := drv.BuildWithMetrics(context.Background(), cfg, "."); err != nil {
		t.Fatalf("BuildWithMetrics failed: %v", err)
	}
	gotOut := runNativeBinaryRaw(t, binPath)
	if !bytes.Equal(gotOut, wantOut) {
		t.Fatalf("native output mismatch vs stock Go:\ngot:\n%s\nwant:\n%s", string(gotOut), string(wantOut))
	}
}
