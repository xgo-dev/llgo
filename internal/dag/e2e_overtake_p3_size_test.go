package dag_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

func TestE2E_OvertakeP3SizeAndReflectSoundness(t *testing.T) {
	spec, be := requireNativeToolchain(t)

	t.Run("MinimalDirectMainStripsRuntimeStartup", func(t *testing.T) {
		cases := []struct {
			name    string
			src     string
			wantOut string
		}{
			{
				name:    "hello",
				src:     "package main\nfunc main() { println(\"hello\") }\n",
				wantOut: "hello",
			},
			{
				name:    "fmt_const",
				src:     "package main\nimport \"fmt\"\nfunc main() { fmt.Printf(\"%d %s\\n\", 42, \"ok\") }\n",
				wantOut: "42 ok",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
				modDir := t.TempDir()
				writeTestFile(t, modDir, "go.mod", "module example.com/min_"+tc.name+"\n\ngo 1.24\n")
				writeTestFile(t, modDir, "main.go", tc.src)
				outBin := filepath.Join(t.TempDir(), tc.name)
				if _, err := drv.Build(context.Background(), build.Config{
					Dir:        modDir,
					Target:     spec,
					OutputPath: outBin,
					OptLevel:   build.OptO2,
				}, "."); err != nil {
					t.Fatalf("drv.Build(%s): %v", tc.name, err)
				}
				var got string
				if tc.name == "hello" {
					got = runNativeBinary(t, outBin)
				} else {
					got = strings.TrimSpace(string(runNativeBinaryRaw(t, outBin)))
				}
				if got != tc.wantOut {
					t.Fatalf("%s output = %q, want %q", tc.name, got, tc.wantOut)
				}
				for _, sym := range binarySymbolNames(t, outBin) {
					for _, forbidden := range []string{
						"runtime.init",
						"runtime.rtInitMainThread",
						"runtime.rtAllP",
						"runtime.rtWorkerMs",
						"runtime.gcScanAllRoots",
					} {
						if strings.Contains(sym, forbidden) {
							t.Fatalf("%s minimal binary unexpectedly retained runtime symbol %q", tc.name, sym)
						}
					}
				}
			})
		}
	})

	t.Run("FullRuntimeInitPreservedWhenUsed", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/full_rt\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"fmt"
	"os"
	"runtime"
)

func catchPanic() (ok bool) {
	defer func() {
		if recover() != nil {
			ok = true
		}
	}()
	panic("boom")
}

func main() {
	ch := make(chan int, 1)
	go func() { ch <- len(os.Args) }()
	nArgs := <-ch
	s := make([]int, 4)
	s[0] = nArgs
	runtime.GC()
	if !catchPanic() || s[0] < 1 {
		panic("runtime check failed")
	}
	fmt.Printf("rt-ok %d\n", s[0])
}
`)
		outBin := filepath.Join(t.TempDir(), "full_rt")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := strings.TrimSpace(string(runNativeBinaryRaw(t, outBin))); got != "rt-ok 1" {
			t.Fatalf("output = %q, want %q", got, "rt-ok 1")
		}
		sawRTInit := false
		for _, sym := range binarySymbolNames(t, outBin) {
			if strings.Contains(sym, "runtime.init") {
				sawRTInit = true
				break
			}
		}
		if !sawRTInit {
			t.Fatal("full runtime binary must retain runtime.init")
		}
	})

	t.Run("ReflectConstructorsTypelinksAndGCDataDedupSoundness", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/p3_reflect\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import (
	"bytes"
	"encoding/json"
	"reflect"
	"text/template"
)

type ZeroArgTarget struct {
	N int
}

func (z ZeroArgTarget) ValAdd(x int) int { return z.N + x }
func (z *ZeroArgTarget) Bump()           { z.N++ }

type View struct {
	Name  string   `+"`"+`json:"name"`+"`"+`
	Items []string `+"`"+`json:"items"`+"`"+`
}

func main() {
	// 1. PointerTo on value type whose *T was NEVER boxed directly, with 0-arg ptr method.
	zt := reflect.TypeOf(ZeroArgTarget{})
	pzt := reflect.PointerTo(zt)
	if pzt.NumMethod() != 2 {
		panic("PointerTo NumMethod mismatch")
	}
	if _, ok := pzt.MethodByName("Bump"); !ok {
		panic("PointerTo missing 0-arg Bump method")
	}
	zp := reflect.New(zt)
	zp.MethodByName("Bump").Call(nil)
	if zp.Elem().Field(0).Int() != 1 {
		panic("Bump call did not mutate target")
	}

	// 2. Value.MethodByName().Type() == reflect.FuncOf(...)
	intT := reflect.TypeOf(int(0))
	addFnT := reflect.FuncOf([]reflect.Type{intT}, []reflect.Type{intT}, false)
	if reflect.ValueOf(ZeroArgTarget{}).MethodByName("ValAdd").Type() != addFnT {
		panic("Value.MethodByName.Type != FuncOf")
	}

	// 3. SliceOf + nested SliceOf + non-comma-ok OpTypeAssert!
	s1T := reflect.SliceOf(intT)
	s2T := reflect.SliceOf(s1T)
	v2 := reflect.MakeSlice(s2T, 1, 1)
	v1 := reflect.MakeSlice(s1T, 2, 2)
	v1.Index(0).SetInt(7)
	v1.Index(1).SetInt(9)
	v2.Index(0).Set(v1)
	got2 := v2.Interface().([][]int)
	if len(got2) != 1 || got2[0][0] != 7 || got2[0][1] != 9 {
		panic("nested SliceOf non-comma-ok assert failed")
	}

	// 4. ArrayOf + Value.Slice matches SliceOf!
	var arr [2]int
	arrV := reflect.ValueOf(&arr).Elem()
	arrV.Index(0).SetInt(5)
	if arrV.Slice(0, 1).Type() != s1T {
		panic("Array Value.Slice type != SliceOf")
	}
	arrOfT := reflect.ArrayOf(2, intT)
	if arrOfT != reflect.TypeOf(arr) {
		panic("ArrayOf mismatch")
	}

	// 5. MapOf + ChanOf + non-comma-ok OpTypeAssert!
	mT := reflect.MapOf(reflect.TypeOf(""), intT)
	mv := reflect.MakeMap(mT)
	mv.SetMapIndex(reflect.ValueOf("k"), reflect.ValueOf(11))
	gm := mv.Interface().(map[string]int)
	if gm["k"] != 11 {
		panic("MapOf assert failed")
	}
	cT := reflect.ChanOf(reflect.BothDir, intT)
	cv := reflect.MakeChan(cT, 1)
	cv.Send(reflect.ValueOf(13))
	gc := cv.Interface().(chan int)
	if <-gc != 13 {
		panic("ChanOf assert failed")
	}

	// 6. StructOf + json + text/template!
	st := reflect.StructOf([]reflect.StructField{
		{Name: "A", Type: intT, Tag: `+"`"+`json:"a"`+"`"+`},
	})
	sv := reflect.New(st)
	sv.Elem().Field(0).SetInt(21)
	jb, err := json.Marshal(sv.Interface())
	if err != nil || string(jb) != `+"`"+`{"a":21}`+"`"+` {
		panic("StructOf json marshal failed")
	}

	tmpl := template.Must(template.New("t").Parse("{{.Name}}:{{range .Items}}{{.}}{{end}}"))
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, View{Name: "ok", Items: []string{"x", "y"}}); err != nil {
		panic(err)
	}
	println("p3-reflect-ok", buf.String(), gm["k"], got2[0][1])
}
`)
		outBin := filepath.Join(t.TempDir(), "p3_reflect")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := runNativeBinary(t, outBin); got != "p3-reflect-ok ok:xy 11 9" {
			t.Fatalf("output = %q, want %q", got, "p3-reflect-ok ok:xy 11 9")
		}

		syms := binarySymbolNames(t, outBin)
		sawDedupGCData := false
		for _, sym := range syms {
			if strings.Contains(sym, "rtti.gcdata.01") {
				sawDedupGCData = true
			}
			if strings.HasSuffix(sym, "$gcdata") {
				t.Fatalf("binary unexpectedly retained legacy per-type gcdata symbol %q", sym)
			}
		}
		if !sawDedupGCData {
			t.Fatal("expected deduplicated rtti.gcdata.01 symbol in binary")
		}
	})

	t.Run("Level1NumMethodMetadataOnlyPruning", func(t *testing.T) {
		drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/l1_nummethod\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main

import "reflect"

type Runner interface {
	Run() int
}

type Worker struct {
	Base int
}

func (w *Worker) Run() int { return w.Base + 1 }

//go:noinline
func (w *Worker) DeadOnlyMethod() int { return w.Base + 999 }

func main() {
	w := &Worker{Base: 41}
	var x any = w
	r, ok := x.(Runner)
	if !ok || r.Run() != 42 {
		panic("Runner assertion failed")
	}
	if reflect.TypeOf(w).NumMethod() != 2 || reflect.ValueOf(w).NumMethod() != 2 {
		panic("NumMethod count mismatch")
	}
	println("l1-ok", r.Run(), reflect.TypeOf(w).NumMethod())
}
`)
		outBin := filepath.Join(t.TempDir(), "l1_nummethod")
		if _, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			Target:     spec,
			OutputPath: outBin,
			OptLevel:   build.OptO2,
		}, "."); err != nil {
			t.Fatalf("drv.Build: %v", err)
		}
		if got := runNativeBinary(t, outBin); got != "l1-ok 42 2" {
			t.Fatalf("output = %q, want %q", got, "l1-ok 42 2")
		}
		for _, sym := range binarySymbolNames(t, outBin) {
			if strings.Contains(sym, "DeadOnlyMethod") {
				t.Fatalf("metadata-only dead method body was retained: %q", sym)
			}
		}
	})
}
