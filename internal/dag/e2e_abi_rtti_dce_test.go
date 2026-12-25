package dag_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func TestE2E_ABIRTTIDeepDCEAndSoundness(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	t.Run("TypeAssertBranchDCEAndStructFieldsPruning", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/abi_rtti_dce\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import "runtime"

type UnseenRecord struct {
	Tag   string `+"`"+`json:"unseen_tag"`+"`"+`
	Value int
	Next  *UnseenRecord
}

//go:noinline
func deadFloatHelper(f float64) int {
	return int(f * 1000)
}

//go:noinline
func deadComplexHelper(c complex128) int {
	return int(real(c) + imag(c))
}

//go:noinline
func liveIntHelper(n int) int {
	return n + 1
}

//go:noinline
func dispatch(x any) int {
	switch v := x.(type) {
	case float64:
		return deadFloatHelper(v)
	case complex128:
		return deadComplexHelper(v)
	case int:
		return liveIntHelper(v)
	default:
		return -1
	}
}

//go:noinline
func assertPanicDirect(x any) (panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	_ = x.(float64)
	return false
}

func main() {
	// Exercise GC scanning, map hashing, and equality on unobserved struct UnseenRecord.
	r1 := &UnseenRecord{Tag: string([]byte{'a', 'b'}), Value: 7}
	r2 := &UnseenRecord{Tag: string([]byte{'a', 'b'}), Value: 7}
	r1.Next = r2
	r2.Next = r2
	runtime.GC()
	m := map[UnseenRecord]int{*r1: 99}
	eqOK := (*r1 == *r2) && (m[*r1] == 99) && r1.Next.Tag == "ab"
	if !eqOK {
		panic("UnseenRecord GC/eq/map failed")
	}

	got := dispatch(41)
	if got != 42 {
		panic("dispatch failed")
	}
	if !assertPanicDirect(41) {
		panic("direct non-comma-ok x.(float64) must still panic")
	}
	println("abi-dce-ok", got, m[*r1])
}
`)
		outBin := filepath.Join(t.TempDir(), "abi_rtti_dce")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := runNativeBinary(t, outBin); got != "abi-dce-ok 42 99" {
			t.Fatalf("output = %q, want %q", got, "abi-dce-ok 42 99")
		}

		syms := binarySymbolNames(t, outBin)
		sawLive := false
		for _, sym := range syms {
			if strings.Contains(sym, "main.liveIntHelper") {
				sawLive = true
			}
			for _, forbidden := range []string{
				"main.deadFloatHelper",
				"main.deadComplexHelper",
				"UnseenRecord",
			} {
				if forbidden == "UnseenRecord" {
					if strings.Contains(sym, "UnseenRecord") && strings.Contains(sym, "$fields") {
						t.Fatalf("unobserved struct UnseenRecord unexpectedly retained $fields symbol %q", sym)
					}
					continue
				}
				if strings.Contains(sym, forbidden) {
					t.Fatalf("dead unboxed type-switch helper %q was retained in binary", sym)
				}
			}
		}
		if !sawLive {
			t.Fatal("expected liveIntHelper symbol in binary")
		}
	})

	t.Run("DynamicFmtStripsAllTypelinks", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/fmt_no_tl\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"os"
)

func main() {
	f := "%d %s\n"
	if len(os.Args) > 99 {
		f = os.Args[1]
	}
	fmt.Printf(f, 42, "ok")
}
`)
		outBin := filepath.Join(t.TempDir(), "fmt_no_tl")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := strings.TrimSpace(string(runNativeBinaryRaw(t, outBin))); got != "42 ok" {
			t.Fatalf("output = %q, want %q", got, "42 ok")
		}
		for _, sym := range binarySymbolNames(t, outBin) {
			if strings.Contains(sym, "$typelinks") || strings.Contains(sym, "$registerTypelinks") {
				t.Fatalf("non-typelinks fmt binary unexpectedly retained typelink symbol %q", sym)
			}
		}
	})

	t.Run("ReflectStressAndPanicFloatSoundness", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/reflect_sound\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"encoding/json"
	"reflect"
)

type Inner struct {
	Code int `+"`"+`json:"code" tag:"c"`+"`"+`
}

type Outer struct {
	Inner
	Label string `+"`"+`json:"label" tag:"lbl"`+"`"+`
}

func (o Outer) Ping() int  { return o.Code + 1 }
func (o *Outer) Pong() int { return o.Code + 2 }

var globalBox any = float32(2.5)

func panicFloat() (got float64) {
	defer func() {
		if r := recover(); r != nil {
			if f, ok := r.(float64); ok {
				got = f
			}
		}
	}()
	panic(float64(1.5))
}

func main() {
	o := Outer{Inner: Inner{Code: 10}, Label: "ok"}
	rt := reflect.TypeOf(o)
	rv := reflect.ValueOf(o)
	if rt.NumField() != 2 || rt.Field(1).Tag.Get("tag") != "lbl" || rv.Field(1).String() != "ok" {
		panic("outer field failed")
	}
	if rt.Field(0).Type.Field(0).Tag.Get("tag") != "c" || rv.Field(0).Field(0).Int() != 10 {
		panic("inner field failed")
	}
	if rt.NumMethod() != 1 || reflect.TypeOf(&o).NumMethod() != 2 {
		panic("nummethod failed")
	}

	b, err := json.Marshal(o)
	if err != nil {
		panic(err)
	}
	var out Outer
	if err := json.Unmarshal(b, &out); err != nil || out.Code != 10 || out.Label != "ok" {
		panic("json roundtrip failed")
	}

	st := reflect.StructOf([]reflect.StructField{
		{Name: "A", Type: reflect.TypeOf(int(0)), Tag: `+"`"+`k:"v"`+"`"+`},
		{Name: "B", Type: reflect.TypeOf("")},
	})
	sv := reflect.New(st).Elem()
	sv.Field(0).SetInt(99)
	sv.Field(1).SetString("dyn")
	if st.Field(0).Tag.Get("k") != "v" || sv.Field(0).Int() != 99 || sv.Field(1).String() != "dyn" {
		panic("structof failed")
	}

	f64 := panicFloat()
	f32, ok := globalBox.(float32)
	if f64 != 1.5 || !ok || f32 != 2.5 {
		panic("float boxing soundness failed")
	}
	println("reflect-sound-ok", out.Code, out.Label, sv.Field(0).Int(), int(f64*10), int(f32*10))
}
`)
		outBin := filepath.Join(t.TempDir(), "reflect_sound")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := runNativeBinary(t, outBin); got != "reflect-sound-ok 10 ok 99 15 25" {
			t.Fatalf("output = %q, want %q", got, "reflect-sound-ok 10 ok 99 15 25")
		}
	})
}
