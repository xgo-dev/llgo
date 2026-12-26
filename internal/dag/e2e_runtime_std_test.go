package dag_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xgo-dev/llgo/build"
)

func runNativeBinaryWithEnv(t *testing.T, binPath string, extraEnv []string, timeout time.Duration) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("native binary %s failed: %v\nstdout:\n%s\nstderr:\n%s", binPath, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("expected empty stderr for %s, got %q", binPath, stderr.String())
	}
	return stdout.Bytes()
}

func runStockGoRunWithEnv(t *testing.T, modDir string, extraEnv []string) []byte {
	t.Helper()
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = modDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	cmd.Env = append(cmd.Env, extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("stock go run in %s failed: %v\nstdout:\n%s\nstderr:\n%s", modDir, err, stdout.String(), stderr.String())
	}
	return stdout.Bytes()
}

// TestE2E_RuntimeStdCapabilities verifies native execution and exact Go parity
// for runtime.reflectcall (reflect.Value.Call across scalar/string/slice/struct/
// interface/pointer/closure/method/multi-return/float/sret/byval/panic/coro/gzip),
// runtime.SetFinalizer & runtime.AddCleanup/Stop, GODEBUG initial + live Setenv/
// Unsetenv/Clearenv updates (net/url.ParseQuery), context.TestContextErrDoneRace
// cooperative scheduling, and math/bits divideError/overflowError panic recovery.
func TestE2E_RuntimeStdCapabilities(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go binary not available on PATH")
	}

	cases := []struct {
		name     string
		extraEnv []string
		mainSrc  string
	}{
		{
			name: "reflect_call_and_gzip",
			mainSrc: `package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"reflect"
	"strings"
)

type Point struct {
	X float64
	Y float64
}

type Pair struct {
	Name string
	Val  int
}

type Adder struct {
	Base int
}

func (a *Adder) AddPtr(x int) int { return a.Base + x }
func (a Adder) AddVal(x int) int  { return a.Base + x }
func (a *Adder) Label() string    { return fmt.Sprintf("base=%d", a.Base) }

type Labeler interface {
	Label() string
}

type Big10 [10]int

func makeBig10(seed int) Big10 {
	var b Big10
	for i := range b {
		b[i] = seed + i
	}
	return b
}

func sumBig10(b Big10, extra int) int {
	s := extra
	for _, v := range b {
		s += v
	}
	return s
}

func main() {
	// 1. 0-arg void
	called0 := false
	reflect.ValueOf(func() { called0 = true }).Call(nil)
	fmt.Println("zero:", called0)

	// 2. 10 integer args (spilling beyond hardware arg registers)
	sum10 := func(a0, a1, a2, a3, a4, a5, a6, a7, a8, a9 int) int {
		return a0 + a1 + a2 + a3 + a4 + a5 + a6 + a7 + a8 + a9
	}
	args10 := make([]reflect.Value, 10)
	for i := range 10 {
		args10[i] = reflect.ValueOf(i + 1)
	}
	fmt.Println("sum10:", reflect.ValueOf(sum10).Call(args10)[0].Int())

	// 3. string + slice + struct + interface + pointer + multi-return
	fnMix := func(s string, bs []byte, p Pair, a any, ip *int) (string, int) {
		*ip += p.Val
		return fmt.Sprintf("%s:%s:%s:%v", s, string(bs), p.Name, a), *ip
	}
	n := 10
	outMix := reflect.ValueOf(fnMix).Call([]reflect.Value{
		reflect.ValueOf("hi"),
		reflect.ValueOf([]byte("go")),
		reflect.ValueOf(Pair{Name: "p", Val: 5}),
		reflect.ValueOf(99),
		reflect.ValueOf(&n),
	})
	fmt.Println("mix:", outMix[0].String(), outMix[1].Int(), n)

	// 4. Closure capturing mutable state
	bias := 100
	clo := func(x int) int {
		bias += x
		return bias
	}
	outClo := reflect.ValueOf(clo).Call([]reflect.Value{reflect.ValueOf(23)})
	fmt.Println("clo:", outClo[0].Int(), bias)

	// 5. Method values: pointer receiver, value receiver, interface method
	ad := &Adder{Base: 40}
	outMP := reflect.ValueOf(ad).MethodByName("AddPtr").Call([]reflect.Value{reflect.ValueOf(2)})
	outMV := reflect.ValueOf(*ad).MethodByName("AddVal").Call([]reflect.Value{reflect.ValueOf(7)})
	var lbl Labeler = ad
	outMI := reflect.ValueOf(&lbl).Elem().MethodByName("Label").Call(nil)
	fmt.Println("methods:", outMP[0].Int(), outMV[0].Int(), outMI[0].String())

	// 6. Variadic Call and CallSlice
	joinSum := func(prefix string, nums ...int) string {
		tot := 0
		for _, v := range nums {
			tot += v
		}
		return fmt.Sprintf("%s=%d", prefix, tot)
	}
	outVar := reflect.ValueOf(joinSum).Call([]reflect.Value{
		reflect.ValueOf("v"), reflect.ValueOf(3), reflect.ValueOf(4), reflect.ValueOf(5),
	})
	outVarSl := reflect.ValueOf(joinSum).CallSlice([]reflect.Value{
		reflect.ValueOf("vs"), reflect.ValueOf([]int{10, 20}),
	})
	fmt.Println("variadic:", outVar[0].String(), outVarSl[0].String())

	// 7. Wide 5-int, ([]byte, string), and anonymous 5-field struct returns
	fn5i := func(x int) (int, int, int, int, int) {
		return x, x + 1, x + 2, x + 3, x + 4
	}
	out5i := reflect.ValueOf(fn5i).Call([]reflect.Value{reflect.ValueOf(10)})
	fmt.Println("ret5i:", out5i[0].Int(), out5i[1].Int(), out5i[2].Int(), out5i[3].Int(), out5i[4].Int())

	fnBS := func(s string) ([]byte, string) {
		return []byte(s + "!"), s + "?"
	}
	outBS := reflect.ValueOf(fnBS).Call([]reflect.Value{reflect.ValueOf("ok")})
	fmt.Println("retBS:", string(outBS[0].Bytes()), outBS[1].String())

	fnAnon := func(v int) struct{ A, B, C, D, E int } {
		return struct{ A, B, C, D, E int }{v, v + 1, v + 2, v + 3, v + 4}
	}
	outAnon := reflect.ValueOf(fnAnon).Call([]reflect.Value{reflect.ValueOf(20)})
	fmt.Println("anon5:", outAnon[0].Field(0).Int(), outAnon[0].Field(4).Int())

	// 8. Floats, complex, and float-struct
	fnF := func(a float32, b float64) (float64, int) {
		return float64(a) + b, 7
	}
	outF := reflect.ValueOf(fnF).Call([]reflect.Value{reflect.ValueOf(float32(1.5)), reflect.ValueOf(2.25)})
	fnPt := func(p Point, dx float64) Point { return Point{X: p.X + dx, Y: p.Y * 2} }
	outPt := reflect.ValueOf(fnPt).Call([]reflect.Value{reflect.ValueOf(Point{1, 3}), reflect.ValueOf(4.0)})
	gotPt := outPt[0].Interface().(Point)
	fnC := func(c complex128) complex128 { return complex(real(c)+1, imag(c)+2) }
	outC := reflect.ValueOf(fnC).Call([]reflect.Value{reflect.ValueOf(complex(3, 4))})
	fmt.Printf("floats: %.2f %d %.1f %.1f %v\n", outF[0].Float(), outF[1].Int(), gotPt.X, gotPt.Y, outC[0].Complex())

	// 9. >64B sret return and byval parameter
	outBig := reflect.ValueOf(makeBig10).Call([]reflect.Value{reflect.ValueOf(10)})
	gotBig := outBig[0].Interface().(Big10)
	outSumBig := reflect.ValueOf(sumBig10).Call([]reflect.Value{reflect.ValueOf(gotBig), reflect.ValueOf(5)})
	fmt.Println("big10:", gotBig[0], gotBig[9], outSumBig[0].Int())

	// 10. Panic unwind through reflect.Value.Call (with outer closure context preserved)
	outerTag := "kept"
	var gotPanic any
	func() {
		defer func() { gotPanic = recover() }()
		reflect.ValueOf(func() { panic("reflect-boom") }).Call(nil)
	}()
	fmt.Println("panic:", gotPanic, outerTag)

	// 11. Coroutine suspension through reflect.Value.Call
	fnChan := func(v int) int {
		ch := make(chan int)
		go func() { ch <- v * 3 }()
		return <-ch
	}
	outChan := reflect.ValueOf(fnChan).Call([]reflect.Value{reflect.ValueOf(14)})
	fmt.Println("coro:", outChan[0].Int())

	// 12. Real compress/gzip round-trip via reflect.Value.Call (FuzzReader pattern) + >8 float args
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write([]byte("hello gzip reflect"))
	_ = gw.Close()
	fuzzGzip := func(data []byte) string {
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return "gzip-err"
		}
		plain, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			return "read-err"
		}
		return strings.ToUpper(string(plain))
	}
	outFuzz := reflect.ValueOf(fuzzGzip).Call([]reflect.Value{reflect.ValueOf(gzBuf.Bytes())})
	fmt.Println("fuzz:", outFuzz[0].String())

	sum10f := func(f0, f1, f2, f3, f4, f5, f6, f7, f8, f9 float64) float64 {
		return f0 + f1 + f2 + f3 + f4 + f5 + f6 + f7 + f8 + f9
	}
	fArgs := make([]reflect.Value, 10)
	for i := range 10 {
		fArgs[i] = reflect.ValueOf(float64(i+1) * 0.5)
	}
	fmt.Printf("sum10f: %.1f\n", reflect.ValueOf(sum10f).Call(fArgs)[0].Float())

	// 13. Out-of-order Go-ABI stack/register spills: [2]int before int,
	// byval + sret, mixed (Big10, int) sret return, simultaneous int+float overflow,
	// and 3-float return.
	arrBeforeInt := func(a [2]int, x int) int { return a[0]*100 + a[1]*10 + x }
	outArr := reflect.ValueOf(arrBeforeInt).Call([]reflect.Value{
		reflect.ValueOf([2]int{3, 4}), reflect.ValueOf(5),
	})
	byvalSRet := func(b Big10, extra int) (Big10, int) {
		b[0] += extra
		b[9] += extra * 2
		return b, b[0] + b[9]
	}
	outBSR := reflect.ValueOf(byvalSRet).Call([]reflect.Value{reflect.ValueOf(gotBig), reflect.ValueOf(7)})
	gotBSR := outBSR[0].Interface().(Big10)
	bothSpill := func(i0, i1, i2, i3, i4, i5, i6 int, f0, f1, f2, f3, f4, f5, f6, f7, f8, f9 float64) float64 {
		return float64(i0+i1+i2+i3+i4+i5+i6) + f0 + f1 + f2 + f3 + f4 + f5 + f6 + f7 + f8 + f9
	}
	bothArgs := make([]reflect.Value, 0, 17)
	for i := range 7 {
		bothArgs = append(bothArgs, reflect.ValueOf(i+1))
	}
	for i := range 10 {
		bothArgs = append(bothArgs, reflect.ValueOf(float64(i+1)*0.5))
	}
	ret3f := func(x float64) (float64, float64, float64) { return x, x + 1, x + 2 }
	out3f := reflect.ValueOf(ret3f).Call([]reflect.Value{reflect.ValueOf(1.5)})
	fmt.Printf("spill: %d %d %d %d %.1f %.1f %.1f %.1f\n",
		outArr[0].Int(), gotBSR[0], gotBSR[9], outBSR[1].Int(),
		reflect.ValueOf(bothSpill).Call(bothArgs)[0].Float(),
		out3f[0].Float(), out3f[1].Float(), out3f[2].Float())
}
`,
		},
		{
			name: "finalizer_and_cleanup",
			mainSrc: `package main

import (
	"bytes"
	"fmt"
	"io"
	"runtime"
	"time"
)

type Node struct {
	Child *int
	Next  *Node
	Tag   string
}

type Tagger interface {
	GetTag() string
}

func (n *Node) GetTag() string { return n.Tag }

func main() {
	// 1. SetFinalizer with pointer arg & transitive child survival
	finCh := make(chan int, 1)
	func() {
		v := 777
		n := &Node{Child: &v, Tag: "ptr"}
		runtime.SetFinalizer(n, func(p *Node) {
			finCh <- *p.Child
		})
	}()
	runtime.GC()
	select {
	case got := <-finCh:
		fmt.Println("fin_ptr:", got)
	case <-time.After(2 * time.Second):
		panic("SetFinalizer pointer timed out")
	}

	// 2. SetFinalizer with any and non-empty interface arg
	anyCh := make(chan string, 1)
	func() {
		n := &Node{Tag: "iface-any"}
		runtime.SetFinalizer(n, func(x any) {
			anyCh <- x.(*Node).Tag
		})
	}()
	ifaceCh := make(chan string, 1)
	func() {
		n := &Node{Tag: "iface-tagger"}
		runtime.SetFinalizer(n, func(x Tagger) {
			ifaceCh <- x.GetTag()
		})
	}()
	runtime.GC()
	fmt.Println("fin_iface:", <-anyCh, <-ifaceCh)

	// 3. SetFinalizer blocking on an unbuffered channel (must run on its own goroutine)
	unbuf := make(chan int)
	allocUnbuf := func() {
		v := 99
		n := &Node{Child: &v, Tag: "unbuf"}
		runtime.SetFinalizer(n, func(x *Node) {
			unbuf <- *x.Child
		})
	}
	allocUnbuf()
	runtime.GC()
	fmt.Println("fin_unbuf:", <-unbuf)

	// 4. SetFinalizer(p, nil) clears previously registered finalizer
	cleared := false
	allocCleared := func() {
		n := &Node{Tag: "clear"}
		runtime.SetFinalizer(n, func(*Node) { cleared = true })
		runtime.SetFinalizer(n, nil)
	}
	allocCleared()
	runtime.GC()
	runtime.Gosched()
	fmt.Println("fin_cleared:", cleared)

	// 4b. SetFinalizer supports finalizers returning large (>64B sret) values
	sretCh := make(chan string, 1)
	func() {
		n := &Node{Tag: "sret-ok"}
		runtime.SetFinalizer(n, func(p *Node) [10]int {
			sretCh <- p.Tag
			return [10]int{1, 2, 3}
		})
	}()
	runtime.GC()
	fmt.Println("fin_sret:", <-sretCh)

	// 4d. AddCleanup panics when arg == ptr
	selfArgPanicked := false
	func() {
		defer func() { selfArgPanicked = recover() != nil }()
		n := &Node{Tag: "self"}
		runtime.AddCleanup(n, func(*Node) {}, n)
	}()
	fmt.Println("cleanup_self_arg:", selfArgPanicked)

	// 5. io.MultiReader exhausted reader cleanup (exact TestMultiReaderFreesExhaustedReaders pattern)
	var mr io.Reader
	closed := make(chan struct{})
	func() {
		buf1 := bytes.NewReader([]byte("foo"))
		buf2 := bytes.NewReader([]byte("bar"))
		mr = io.MultiReader(buf1, buf2)
		runtime.AddCleanup(buf1, func(ch chan struct{}) { close(ch) }, closed)
	}()
	buf := make([]byte, 4)
	n1, err1 := io.ReadFull(mr, buf)
	runtime.GC()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		panic("AddCleanup MultiReader timed out")
	}
	n2, err2 := io.ReadFull(mr, buf[:2])
	fmt.Println("multireader:", n1, string(buf), err1 == nil, n2, string(buf[:2]), err2 == nil)

	// 6. Multiple AddCleanup on one object + Cleanup.Stop cancellation
	cCh := make(chan int, 2)
	stopped := false
	allocMulti := func() {
		n := &Node{Tag: "multi"}
		runtime.AddCleanup(n, func(v int) { cCh <- v }, 1)
		cStop := runtime.AddCleanup(n, func(b *bool) { *b = true }, &stopped)
		runtime.AddCleanup(n, func(v int) { cCh <- v }, 2)
		cStop.Stop()
	}
	allocMulti()
	runtime.GC()
	v1, v2 := <-cCh, <-cCh
	if v1 > v2 {
		v1, v2 = v2, v1
	}
	fmt.Println("cleanup_multi:", v1, v2, stopped)

	// 7. SetFinalizer dependency ordering (A -> B) for both registration orders
	//    and resurrection of A keeping B alive.
	runOrder := func(regBFirst bool) string {
		ordCh := make(chan string, 2)
		func() {
			b := &Node{Tag: "B"}
			a := &Node{Next: b, Tag: "A"}
			if regBFirst {
				runtime.SetFinalizer(b, func(p *Node) { ordCh <- p.Tag })
				runtime.SetFinalizer(a, func(p *Node) { ordCh <- p.Tag })
			} else {
				runtime.SetFinalizer(a, func(p *Node) { ordCh <- p.Tag })
				runtime.SetFinalizer(b, func(p *Node) { ordCh <- p.Tag })
			}
		}()
		var got []string
		for range 8 {
			runtime.GC()
			select {
			case s := <-ordCh:
				got = append(got, s)
			case <-time.After(150 * time.Millisecond):
			}
			if len(got) == 2 {
				break
			}
		}
		if len(got) != 2 {
			panic("finalizer dependency order timed out")
		}
		return got[0] + "->" + got[1]
	}
	fmt.Println("fin_order_ba:", runOrder(true))
	fmt.Println("fin_order_ab:", runOrder(false))

	var resurrectedA *Node
	bRanOnResurrect := false
	resurrectDone := make(chan struct{}, 1)
	func() {
		b := &Node{Tag: "kept-B"}
		a := &Node{Next: b, Tag: "kept-A"}
		// Register B before A to ensure dependency ordering protects B even
		// when A resurrects itself.
		runtime.SetFinalizer(b, func(*Node) { bRanOnResurrect = true })
		runtime.SetFinalizer(a, func(p *Node) {
			resurrectedA = p
			resurrectDone <- struct{}{}
		})
	}()
	runtime.GC()
	select {
	case <-resurrectDone:
	case <-time.After(2 * time.Second):
		panic("finalizer resurrection timed out")
	}
	for range 3 {
		runtime.GC()
		runtime.Gosched()
	}
	fmt.Println("fin_resurrect:", resurrectedA != nil && resurrectedA.Next != nil && resurrectedA.Next.Tag == "kept-B", bRanOnResurrect)
	runtime.KeepAlive(resurrectedA)
}
`,
		},
		{
			name:     "godebug_net_url",
			extraEnv: []string{"GODEBUG=urlmaxqueryparams=5"},
			mainSrc: `package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"
)

func makeQuery(n int) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteByte('&')
		}
		fmt.Fprintf(&b, "p%d", i)
	}
	return b.String()
}

func check(n int) bool {
	_, err := url.ParseQuery(makeQuery(n))
	return err != nil
}

func main() {
	// Initial env: urlmaxqueryparams=5 (< 5 allowed, >= 5 rejected)
	fmt.Println("init:", check(4), check(5))

	// Dynamic Setenv updates
	_ = os.Setenv("GODEBUG", "urlmaxqueryparams=9")
	fmt.Println("set9:", check(8), check(10))

	_ = os.Setenv("GODEBUG", "urlmaxqueryparams=0")
	fmt.Println("set0:", check(10001))

	// Unsetenv restores default 10000 limit
	_ = os.Unsetenv("GODEBUG")
	fmt.Println("unset:", check(10000), check(10001))

	// Clearenv clears GODEBUG back to default
	_ = os.Setenv("GODEBUG", "urlmaxqueryparams=3")
	fmt.Println("set3:", check(3))
	os.Clearenv()
	fmt.Println("clear:", check(10), check(10001))
}
`,
		},
		{
			name: "context_race_and_math_bits",
			mainSrc: `package main

import (
	"context"
	"math/bits"
	"os"
)

func runRace10() {
	for range 10 {
		ctx, cancel := context.WithCancel(context.Background())
		donec := ctx.Done()
		go cancel()
		for ctx.Err() == nil {
		}
		select {
		case <-donec:
		default:
			panic("ctx.Err is non-nil, but ctx.Done is not closed")
		}
	}
}

func main() {
	// Direct in main goroutine
	runRace10()

	// Inside a spawned goroutine (mirroring testing.tRunner)
	done := make(chan struct{})
	go func() {
		runRace10()
		close(done)
	}()
	<-done

	// Verify math/bits runtime.divideError and runtime.overflowError recover as error
	var r1 any
	func() {
		defer func() { r1 = recover() }()
		_, _ = bits.Div(0, 1, 0)
	}()
	e1, ok1 := r1.(error)
	if !ok1 || e1 == nil || e1.Error() != "runtime error: integer divide by zero" {
		panic("bits.Div zero mismatch")
	}

	var r2 any
	func() {
		defer func() { r2 = recover() }()
		_, _ = bits.Div(1, 0, 1)
	}()
	e2, ok2 := r2.(error)
	if !ok2 || e2 == nil || e2.Error() != "runtime error: integer overflow" {
		panic("bits.Div overflow mismatch")
	}

	_, _ = os.Stdout.WriteString("ok_context_bits\n")
}
`,
		},
	}

	drv := newTestDriver(t, be, sharedE2ECache(t))
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			writeTestFile(t, modDir, "go.mod", "module example.com/rtstd-"+tc.name+"\n\ngo 1.24\n")
			writeTestFile(t, modDir, "main.go", tc.mainSrc)

			wantOut := runStockGoRunWithEnv(t, modDir, tc.extraEnv)

			binPath := filepath.Join(t.TempDir(), "rtstd-"+tc.name)
			res, m, err := drv.BuildWithMetrics(context.Background(), build.Config{
				Dir:        modDir,
				OutputPath: binPath,
				Target:     spec,
				OptLevel:   build.OptO2,
				GCProfile:  "precise",
				CoroMode:   "stackless",
			}, ".")
			if err != nil {
				t.Fatalf("BuildWithMetrics(%s) failed: %v", tc.name, err)
			}

			gotOut := runNativeBinaryWithEnv(t, res.OutputPath, tc.extraEnv, 15*time.Second)
			if !bytes.Equal(gotOut, wantOut) {
				t.Fatalf("%s stdout mismatch:\ngot : %q\nwant: %q", tc.name, string(gotOut), string(wantOut))
			}
			t.Logf("%s OK: size=%dB total=%s", tc.name, m.ArtifactSizeBytes, m.StageDurations.Total)
		})
	}

	// Stock Go terminates via unrecoverable runtime.throw on mismatched
	// SetFinalizer param types; verify LLGo also rejects mismatched non-interface
	// finalizer parameters with a non-zero exit mentioning SetFinalizer.
	t.Run("finalizer_wrong_type_rejects", func(t *testing.T) {
		modDir := t.TempDir()
		writeTestFile(t, modDir, "go.mod", "module example.com/rtstd-finwrong\n\ngo 1.24\n")
		writeTestFile(t, modDir, "main.go", `package main
import "runtime"
type Node struct{ X int }
func main() {
	n := &Node{X: 1}
	runtime.SetFinalizer(n, func(*int) {})
}
`)
		binPath := filepath.Join(t.TempDir(), "rtstd-finwrong")
		res, err := drv.Build(context.Background(), build.Config{
			Dir:        modDir,
			OutputPath: binPath,
			Target:     spec,
			OptLevel:   build.OptO2,
			GCProfile:  "precise",
			CoroMode:   "stackless",
		}, ".")
		if err != nil {
			t.Fatalf("Build(finwrong) failed: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, res.OutputPath).CombinedOutput()
		if err == nil {
			t.Fatalf("expected non-zero exit for mismatched SetFinalizer param type, got exit 0: %q", string(out))
		}
		if !strings.Contains(string(out), "SetFinalizer") {
			t.Fatalf("expected SetFinalizer diagnostic, got: %q", string(out))
		}
	})
}
