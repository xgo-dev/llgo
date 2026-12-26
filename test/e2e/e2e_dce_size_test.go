package e2e

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func buildDCEModule(t *testing.T, modName string, files map[string]string) string {
	t.Helper()
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/"+modName+"\n\ngo 1.24\n")
	for rel, src := range files {
		writeTestFile(t, modDir, rel, src)
	}
	outBin, _ := llgoBuild(t, buildOpts{
		Dir:    modDir,
		Output: filepath.Join(t.TempDir(), modName),
		Opt:    "-O2",
		GC:     "precise",
		Coro:   "stackless",
	})
	return outBin
}

func TestE2E_MinimalDirectMainStripsRuntimeStartup(t *testing.T) {
	t.Parallel()
	requireClang(t)

	for _, tc := range []struct {
		name      string
		src       string
		wantOut   string
		rawStdout bool
	}{
		{"hello", "package main\nfunc main() { println(\"hello\") }\n", "hello", false},
		{"fmt_const", "package main\nimport \"fmt\"\nfunc main() { fmt.Printf(\"%d %s\\n\", 42, \"ok\") }\n", "42 ok", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bin := buildDCEModule(t, "min_"+tc.name, map[string]string{"main.go": tc.src})
			var got string
			if tc.rawStdout {
				got = strings.TrimSpace(string(runNativeBinaryRaw(t, bin)))
			} else {
				got = runNativeBinary(t, bin)
			}
			if got != tc.wantOut {
				t.Fatalf("%s output = %q, want %q", tc.name, got, tc.wantOut)
			}
			assertSymbolsAbsent(t, binarySymbolNames(t, bin),
				"runtime.init", "runtime.rtInitMainThread", "runtime.rtAllP",
				"runtime.rtAllocWorkerM", "runtime.rtSysmonEntry", "runtime.rtWorkerEntryPC",
				"runtime.gcScanAllRoots")
		})
	}

	t.Run("FullRuntimeInitPreservedWhenUsed", func(t *testing.T) {
		t.Parallel()
		bin := buildDCEModule(t, "full_rt", map[string]string{
			"main.go": `package main

import ("fmt"; "os"; "runtime")

func catchPanic() (ok bool) {
	defer func() { ok = recover() != nil }()
	panic("boom")
}

func main() {
	ch := make(chan int, 1)
	go func() { ch <- len(os.Args) }()
	s := make([]int, 4)
	s[0] = <-ch
	runtime.GC()
	if !catchPanic() || s[0] < 1 {
		panic("runtime check failed")
	}
	fmt.Printf("rt-ok %d\n", s[0])
}
`,
		})
		if got := strings.TrimSpace(string(runNativeBinaryRaw(t, bin))); got != "rt-ok 1" {
			t.Fatalf("output = %q, want rt-ok 1", got)
		}
		sawRTInit := false
		for _, sym := range binarySymbolNames(t, bin) {
			if strings.Contains(sym, "runtime.init") {
				sawRTInit = true
				break
			}
		}
		if !sawRTInit {
			t.Fatal("full runtime binary must retain runtime.init")
		}
	})
}

func TestE2E_ReflectMethodPruningAndMethodByName(t *testing.T) {
	t.Parallel()
	requireClang(t)

	t.Run("NumMethodAndBoundedIfacePruneDeadBodies", func(t *testing.T) {
		t.Parallel()
		bin := buildDCEModule(t, "rta_nummethod", map[string]string{
			"lib/lib.go": `package lib

type Remote struct{ N int }

//go:noinline
func (r Remote) First(ch chan int) int { return r.N + <-ch }
//go:noinline
func (r Remote) Second() int { return r.N + 2 }
//go:noinline
func (r *Remote) ThirdPtr(ch chan int) int { return r.N + <-ch }
//go:noinline
func (r *Remote) secret() int { return r.N + 9 }
`,
			"main.go": `package main

import ("example.com/rta_nummethod/lib"; "reflect")

type IntCloner interface{ Clone() int }
type Good struct{ V int }
func (g *Good) Clone() int      { return g.V * 2 }
func (g *Good) DeadMethod() int { return 999 }
type Other struct{ S string }
func (o *Other) Clone() string { return o.S + "!" }

type TwoIface interface { One(); Two() int }
type MixedIface interface { Pub() int; priv() int }
type impl struct{}
func (impl) One() {}
func (impl) Two() int { return 2 }

func checkAny(x any) (int, bool) {
	if c, ok := x.(IntCloner); ok {
		return c.Clone(), true
	}
	return 0, false
}

func main() {
	g, o := &Good{V: 21}, &Other{S: "nope"}
	if v, ok := checkAny(g); !ok || v != 42 { panic("assert *Good") }
	if _, ok := checkAny(o); ok { panic("assert *Other") }
	icT := reflect.TypeFor[IntCloner]()
	if !reflect.TypeOf(g).Implements(icT) || reflect.TypeOf(o).Implements(icT) { panic("Implements") }

	var r lib.Remote
	n1, n2, n3, n4 := reflect.TypeOf(r).NumMethod(), reflect.ValueOf(r).NumMethod(),
		reflect.TypeOf(&r).NumMethod(), reflect.ValueOf(&r).NumMethod()
	var x TwoIface = impl{}
	i0 := reflect.TypeOf((*any)(nil)).Elem().NumMethod()
	i2 := reflect.TypeOf((*TwoIface)(nil)).Elem().NumMethod()
	im := reflect.TypeOf((*MixedIface)(nil)).Elem().NumMethod()
	iv := reflect.ValueOf(&x).Elem().NumMethod()
	println(n1, n2, n3, n4, i0, i2, im, iv, reflect.TypeOf(g).NumMethod())
}
`,
		})
		if got := runNativeBinary(t, bin); got != "2 2 3 3 0 2 2 2 2" {
			t.Fatalf("output = %q, want %q", got, "2 2 3 3 0 2 2 2 2")
		}
		syms := binarySymbolNames(t, bin)
		assertSymbolsAbsent(t, syms,
			"Remote).First", "Remote).Second", "Remote).ThirdPtr", "Remote).secret", "Good).DeadMethod")
	})

	t.Run("MethodByNameRetainsAndCallsMethod", func(t *testing.T) {
		t.Parallel()
		bin := buildDCEModule(t, "rta_mbn", map[string]string{
			"main.go": `package main

import "reflect"

type Calc struct{ Base int }
//go:noinline
func (c *Calc) Add(x int) int { return c.Base + x }
//go:noinline
func (c *Calc) Mul(x int) int { return c.Base * x }
func (c *Calc) hidden() int   { return -1 }

func main() {
	c := &Calc{Base: 10}
	rt, rv := reflect.TypeOf(c), reflect.ValueOf(c)
	if rv.MethodByName("NoSuch").IsValid() { panic("unexpected NoSuch") }
	tm, ok := rt.MethodByName("Add")
	if !ok || tm.Type.NumIn() != 2 || tm.Func.Pointer() == 0 { panic("Type.MethodByName") }
	res := rv.MethodByName("Add").Call([]reflect.Value{reflect.ValueOf(32)})
	println(rt.NumMethod(), rv.NumMethod(), res[0].Int())
}
`,
		})
		if got := runNativeBinary(t, bin); got != "2 2 42" {
			t.Fatalf("output = %q, want 2 2 42", got)
		}
	})
}

func TestE2E_ABIRTTIAndTypelinksDCE(t *testing.T) {
	t.Parallel()
	requireClang(t)

	t.Run("TypeAssertBranchDCEAndStructFieldsPruning", func(t *testing.T) {
		t.Parallel()
		bin := buildDCEModule(t, "abi_rtti_dce", map[string]string{
			"main.go": `package main

import "runtime"

type UnseenRecord struct {
	Tag   string ` + "`" + `json:"unseen_tag"` + "`" + `
	Value int
	Next  *UnseenRecord
}

//go:noinline
func deadFloatHelper(f float64) int      { return int(f * 1000) }
//go:noinline
func deadComplexHelper(c complex128) int { return int(real(c) + imag(c)) }
//go:noinline
func liveIntHelper(n int) int            { return n + 1 }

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
	defer func() { panicked = recover() != nil }()
	_ = x.(float64)
	return false
}

func main() {
	r1 := &UnseenRecord{Tag: string([]byte{'a', 'b'}), Value: 7}
	r2 := &UnseenRecord{Tag: string([]byte{'a', 'b'}), Value: 7}
	r1.Next, r2.Next = r2, r2
	runtime.GC()
	m := map[UnseenRecord]int{*r1: 99}
	if !(*r1 == *r2 && m[*r1] == 99 && r1.Next.Tag == "ab") { panic("UnseenRecord") }
	got := dispatch(41)
	if got != 42 || !assertPanicDirect(41) { panic("dispatch") }
	println("abi-dce-ok", got, m[*r1])
}
`,
		})
		if got := runNativeBinary(t, bin); got != "abi-dce-ok 42 99" {
			t.Fatalf("output = %q, want abi-dce-ok 42 99", got)
		}
		syms := binarySymbolNames(t, bin)
		sawLive := false
		for _, sym := range syms {
			if strings.Contains(sym, "main.liveIntHelper") {
				sawLive = true
			}
			if strings.Contains(sym, "UnseenRecord") && strings.Contains(sym, "$fields") {
				t.Fatalf("unobserved struct UnseenRecord retained $fields symbol %q", sym)
			}
		}
		if !sawLive {
			t.Fatal("expected liveIntHelper symbol in binary")
		}
		assertSymbolsAbsent(t, syms, "main.deadFloatHelper", "main.deadComplexHelper")
	})

	t.Run("DynamicFmtStripsAllTypelinks", func(t *testing.T) {
		t.Parallel()
		bin := buildDCEModule(t, "fmt_no_tl", map[string]string{
			"main.go": `package main
import ("fmt"; "os")
func main() {
	f := "%d %s\n"
	if len(os.Args) > 99 { f = os.Args[1] }
	fmt.Printf(f, 42, "ok")
}
`,
		})
		if got := strings.TrimSpace(string(runNativeBinaryRaw(t, bin))); got != "42 ok" {
			t.Fatalf("output = %q, want 42 ok", got)
		}
		assertSymbolsAbsent(t, binarySymbolNames(t, bin), "$typelinks", "$registerTypelinks")
	})

	t.Run("ReflectConstructorsTypelinksAndGCDataDedup", func(t *testing.T) {
		t.Parallel()
		bin := buildDCEModule(t, "reflect_gcdata", map[string]string{
			"main.go": `package main

import ("bytes"; "encoding/json"; "reflect"; "text/template")

type Target struct{ N int }
func (z Target) ValAdd(x int) int { return z.N + x }
func (z *Target) Bump()           { z.N++ }
type View struct {
	Name  string   ` + "`" + `json:"name"` + "`" + `
	Items []string ` + "`" + `json:"items"` + "`" + `
}
var globalBox any = float32(2.5)

func panicFloat() (got float64) {
	defer func() {
		if r := recover(); r != nil {
			if f, ok := r.(float64); ok { got = f }
		}
	}()
	panic(float64(1.5))
}

func main() {
	zt := reflect.TypeOf(Target{})
	pzt := reflect.PointerTo(zt)
	if pzt.NumMethod() != 2 { panic("PointerTo NumMethod") }
	zp := reflect.New(zt)
	zp.MethodByName("Bump").Call(nil)
	if zp.Elem().Field(0).Int() != 1 { panic("Bump") }

	intT := reflect.TypeOf(int(0))
	if reflect.ValueOf(Target{}).MethodByName("ValAdd").Type() != reflect.FuncOf([]reflect.Type{intT}, []reflect.Type{intT}, false) {
		panic("FuncOf")
	}
	s1T := reflect.SliceOf(intT)
	s2T := reflect.SliceOf(s1T)
	v2, v1 := reflect.MakeSlice(s2T, 1, 1), reflect.MakeSlice(s1T, 2, 2)
	v1.Index(0).SetInt(7)
	v1.Index(1).SetInt(9)
	v2.Index(0).Set(v1)
	got2 := v2.Interface().([][]int)
	if len(got2) != 1 || got2[0][1] != 9 { panic("SliceOf") }

	var arr [2]int
	if reflect.ValueOf(&arr).Elem().Slice(0, 1).Type() != s1T || reflect.ArrayOf(2, intT) != reflect.TypeOf(arr) {
		panic("ArrayOf")
	}
	mv := reflect.MakeMap(reflect.MapOf(reflect.TypeOf(""), intT))
	mv.SetMapIndex(reflect.ValueOf("k"), reflect.ValueOf(11))
	gm := mv.Interface().(map[string]int)
	cv := reflect.MakeChan(reflect.ChanOf(reflect.BothDir, intT), 1)
	cv.Send(reflect.ValueOf(13))
	if <-cv.Interface().(chan int) != 13 { panic("ChanOf") }

	st := reflect.StructOf([]reflect.StructField{{Name: "A", Type: intT, Tag: ` + "`" + `json:"a"` + "`" + `}})
	sv := reflect.New(st)
	sv.Elem().Field(0).SetInt(21)
	if jb, err := json.Marshal(sv.Interface()); err != nil || string(jb) != ` + "`" + `{"a":21}` + "`" + ` { panic("StructOf json") }

	tmpl := template.Must(template.New("t").Parse("{{.Name}}:{{range .Items}}{{.}}{{end}}"))
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, View{Name: "ok", Items: []string{"x", "y"}}); err != nil { panic(err) }
	if f64, f32 := panicFloat(), globalBox.(float32); f64 != 1.5 || f32 != 2.5 { panic("float box") }
	println("reflect-ok", buf.String(), gm["k"], got2[0][1])
}
`,
		})
		if got := runNativeBinary(t, bin); got != "reflect-ok ok:xy 11 9" {
			t.Fatalf("output = %q, want reflect-ok ok:xy 11 9", got)
		}
		sawDedupGCData := false
		for _, sym := range binarySymbolNames(t, bin) {
			if strings.Contains(sym, "rtti.gcdata.01") {
				sawDedupGCData = true
			}
			if strings.HasSuffix(sym, "$gcdata") {
				t.Fatalf("binary retained legacy per-type gcdata symbol %q", sym)
			}
		}
		if !sawDedupGCData {
			t.Fatal("expected deduplicated rtti.gcdata.01 symbol in binary")
		}
	})
}

func parseVerboseMetricInt(t *testing.T, stderr, key string) int {
	t.Helper()
	re := regexp.MustCompile(`\b` + regexp.QuoteMeta(key) + `=(\d+)\b`)
	m := re.FindStringSubmatch(stderr)
	if len(m) != 2 {
		t.Fatalf("missing %s in llgo -v stderr:\n%s", key, stderr)
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatalf("parse %s=%q: %v", key, m[1], err)
	}
	return n
}

func TestE2E_SpecializeFmtBinaryJSONPrunesSubgraph(t *testing.T) {
	t.Parallel()
	requireClang(t)

	cases := []struct {
		name      string
		minRew    int
		checkWarm bool
		mainSrc   string
	}{
		{
			name:      "fmt_binary",
			minRew:    4,
			checkWarm: true,
			mainSrc: `package main

import ("encoding/binary"; "fmt")

func main() {
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint64(buf, 0x0102030405060708)
	fmt.Printf("hi=%d lo=%d ok=%t\n", binary.BigEndian.Uint32(buf[0:4]), binary.BigEndian.Uint32(buf[4:8]), true)
}
`,
		},
		{
			name:   "json_marshal_unmarshal",
			minRew: 2,
			mainSrc: `package main

import ("encoding/json"; "fmt")

type Meta struct {
	Note string ` + "`json:\"note,omitempty\"`" + `
	Rev  uint32 ` + "`json:\"rev\"`" + `
}
type Item struct {
	ID    int64    ` + "`json:\"id\"`" + `
	Name  string   ` + "`json:\"name\"`" + `
	Score float64  ` + "`json:\"score\"`" + `
	Tags  []string ` + "`json:\"tags\"`" + `
	OK    bool     ` + "`json:\"ok\"`" + `
	Meta  Meta     ` + "`json:\"meta\"`" + `
}

func main() {
	in := Item{ID: 42, Name: "a<b>&\"c\"", Score: 98.75, Tags: []string{"compiler", "goir", "coro", "gc"}, OK: true, Meta: Meta{Rev: 3}}
	b, err := json.Marshal(&in)
	if err != nil { panic(err) }
	var out Item
	if err := json.Unmarshal(b, &out); err != nil { panic(err) }
	fmt.Printf("%s\nid=%d name=%s score=%.2f tags=%d ok=%t rev=%d note=%q\n",
		string(b), out.ID, out.Name, out.Score, len(out.Tags), out.OK, out.Meta.Rev, out.Meta.Note)
}
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			modDir := t.TempDir()
			writeTestFile(t, modDir, "go.mod", "module example.com/spec_"+tc.name+"\n\ngo 1.24\n")
			writeTestFile(t, modDir, "main.go", tc.mainSrc)

			want := runStockGoRunRaw(t, modDir)
			cacheDir := ""
			if tc.checkWarm {
				cacheDir = filepath.Join(t.TempDir(), "cache")
			}
			opts := buildOpts{
				Dir:      modDir,
				Output:   filepath.Join(t.TempDir(), tc.name),
				CacheDir: cacheDir,
				Opt:      "-O2",
				GC:       "precise",
				Coro:     "stackless",
				Verbose:  true,
			}
			binPath, coldStderr := llgoBuild(t, opts)
			if rewrites := parseVerboseMetricInt(t, coldStderr, "spec_rewrites"); rewrites < tc.minRew {
				t.Fatalf("%s: spec_rewrites = %d, want >= %d\n%s", tc.name, rewrites, tc.minRew, coldStderr)
			}
			if pruned := parseVerboseMetricInt(t, coldStderr, "spec_pruned"); pruned == 0 {
				t.Fatalf("%s: expected stdlib subgraph pruning (spec_pruned > 0)\n%s", tc.name, coldStderr)
			}
			if got := runNativeBinaryRaw(t, binPath); !bytes.Equal(got, want) {
				t.Fatalf("%s output mismatch vs stock Go:\ngot:\n%s\nwant:\n%s", tc.name, got, want)
			}
			if tc.checkWarm {
				_, warmStderr := llgoBuild(t, opts)
				if !strings.Contains(warmStderr, "plan_cache_hit=true") ||
					parseVerboseMetricInt(t, warmStderr, "cgus_rebuilt") != 0 ||
					!strings.Contains(warmStderr, "relinked=false") {
					t.Fatalf("%s: warm rebuild expected cache hit, got:\n%s", tc.name, warmStderr)
				}
			}
		})
	}
}
