package e2e

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestE2E_WasmMakeFuncAndMethodValueSuspend verifies coroutine suspension
// (runtime.Gosched, channel send/recv, sync.Mutex), GC root preservation under
// GOGC=1, and panic/recover across reflect.MakeFunc, reflect.Value.MethodByName
// (makeMethodValue), and reflect.Value.Call on both wasip1/wasm (-O0, -Os, -O2
// under wasmtime) and js/wasm (-O2 under Node.js wasm_exec_node.js).
func TestE2E_WasmMakeFuncAndMethodValueSuspend(t *testing.T) {
	t.Parallel()

	_, canWasmObj := probeClangForTriple(t, "wasm32-unknown-wasip1")
	wasmLD, _ := exec.LookPath("wasm-ld")
	if !canWasmObj || wasmLD == "" {
		t.Skip("clang(wasm32) or wasm-ld unavailable")
	}

	const src = `package main

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"sync"
)

type Payload struct {
	ID   int64
	Tag  string
	Data []byte
}

type BigResult struct {
	ID    int64
	Items [10]*Payload
	Note  string
}

type Doer interface {
	Do(int64, *Payload) (int64, *Payload)
}

type Svc struct {
	Base int64
	Name string
	Mu   sync.Mutex
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, "FAIL:", msg)
	os.Exit(1)
}

func makePayload(id int64, tag string) *Payload {
	buf := make([]byte, 32)
	for i := range buf {
		buf[i] = byte(id) + byte(i)
	}
	return &Payload{ID: id, Tag: tag, Data: buf}
}

func checkPayload(label string, p *Payload, wantID int64, wantTag string) {
	if p == nil {
		fail(label + ": nil payload")
	}
	if p.ID != wantID || p.Tag != wantTag || len(p.Data) != 32 {
		fail(fmt.Sprintf("%s: got (%d,%q,len=%d) want (%d,%q,32)", label, p.ID, p.Tag, len(p.Data), wantID, wantTag))
	}
	for i, b := range p.Data {
		if b != byte(wantID)+byte(i) {
			fail(fmt.Sprintf("%s: corrupt byte[%d]=%d want %d", label, i, b, byte(wantID)+byte(i)))
		}
	}
}

func chanRoundTrip(v int64) int64 {
	req := make(chan int64)
	resp := make(chan int64)
	go func() {
		x := <-req
		runtime.Gosched()
		runtime.GC()
		resp <- x * 2
	}()
	runtime.Gosched()
	req <- v
	runtime.GC()
	out := <-resp
	runtime.Gosched()
	return out
}

func (s *Svc) ComputeScalar(x int64) int64 {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	runtime.Gosched()
	v := chanRoundTrip(x)
	runtime.GC()
	return s.Base + v
}

func (s *Svc) ComputePtr(in *Payload) *Payload {
	runtime.Gosched()
	v := chanRoundTrip(in.ID)
	runtime.GC()
	checkPayload("mv.ComputePtr.in", in, in.ID, in.Tag)
	out := makePayload(s.Base+v, s.Name+":"+in.Tag)
	runtime.Gosched()
	runtime.GC()
	return out
}

func (s *Svc) ComputeMulti(x int, label string) (int, *Payload, string, error) {
	runtime.Gosched()
	v := chanRoundTrip(int64(x))
	runtime.GC()
	p := makePayload(s.Base+v, label)
	runtime.Gosched()
	runtime.GC()
	return int(v) + 1, p, s.Name + "/" + label, errors.New("mv-err-" + label)
}

func (s *Svc) ComputeBig(x int64, in *Payload) BigResult {
	runtime.Gosched()
	v := chanRoundTrip(x)
	runtime.GC()
	checkPayload("mv.ComputeBig.in", in, x, "big-in")
	var res BigResult
	res.ID = s.Base + v
	res.Note = s.Name + "-big"
	for i := range res.Items {
		res.Items[i] = makePayload(v+int64(i), fmt.Sprintf("b%d", i))
	}
	runtime.Gosched()
	runtime.GC()
	return res
}

func (s *Svc) ComputeTrailZero(x int64) (int64, struct{}) {
	runtime.Gosched()
	v := chanRoundTrip(x)
	runtime.GC()
	return s.Base + v, struct{}{}
}

func (s *Svc) Do(x int64, in *Payload) (int64, *Payload) {
	runtime.Gosched()
	v := chanRoundTrip(x)
	runtime.GC()
	return s.Base + v, makePayload(v, in.Tag+"-iface")
}

func (s *Svc) PanicAfterSuspend(x int64) int64 {
	runtime.Gosched()
	v := chanRoundTrip(x)
	runtime.GC()
	panic(fmt.Sprintf("mv-panic-%d", v))
}

func (s *Svc) RecoverInsideSuspend(x int64) (res int64, out *Payload) {
	defer func() {
		if r := recover(); r != nil {
			res = s.Base + x + 500
			out = makePayload(res, "mv-rec-inside")
		}
	}()
	runtime.Gosched()
	_ = chanRoundTrip(x)
	runtime.GC()
	panic("mv-inner-boom")
}

type ValSvc struct {
	Add int64
}

func (v ValSvc) ComputeVal(in *Payload) (int64, *Payload) {
	runtime.Gosched()
	n := chanRoundTrip(in.ID)
	runtime.GC()
	return v.Add + n, makePayload(v.Add+n, in.Tag+"-val")
}

func testMakeFuncSuite() {
	// 1. Scalar return with real sync.Mutex contention/parking + Gosched + chan + GC.
	var mu sync.Mutex
	held := make(chan struct{})
	released := false
	mu.Lock()
	go func() {
		<-held
		runtime.Gosched()
		runtime.Gosched()
		released = true
		mu.Unlock()
	}()
	mfScalar := reflect.MakeFunc(
		reflect.TypeOf((func(int64, float64) int64)(nil)),
		func(args []reflect.Value) []reflect.Value {
			a := args[0].Int()
			f := args[1].Float()
			close(held)
			mu.Lock()
			if !released {
				fail("mfScalar acquired mu before peer unlock")
			}
			runtime.Gosched()
			v := chanRoundTrip(a)
			mu.Unlock()
			runtime.GC()
			return []reflect.Value{reflect.ValueOf(v + int64(f))}
		},
	).Interface().(func(int64, float64) int64)
	if got := mfScalar(21, 7.0); got != 49 {
		fail(fmt.Sprintf("mfScalar=%d want 49", got))
	}

	// 2. Heap-pointer input & output under GOGC=1 (sole-root preservation).
	mfPtr := reflect.MakeFunc(
		reflect.TypeOf((func(*Payload) *Payload)(nil)),
		func(args []reflect.Value) []reflect.Value {
			in := args[0].Interface().(*Payload)
			runtime.Gosched()
			v := chanRoundTrip(in.ID)
			runtime.GC()
			checkPayload("mfPtr.in", in, 33, "sole-in")
			out := makePayload(v+5, in.Tag+"-out")
			runtime.Gosched()
			runtime.GC()
			return []reflect.Value{reflect.ValueOf(out)}
		},
	).Interface().(func(*Payload) *Payload)
	outPtr := mfPtr(makePayload(33, "sole-in"))
	runtime.GC()
	checkPayload("mfPtr.out", outPtr, 71, "sole-in-out")

	// 3. Multi-return (int, *Payload, string, error).
	mfMulti := reflect.MakeFunc(
		reflect.TypeOf((func(string, int) (int, *Payload, string, error))(nil)),
		func(args []reflect.Value) []reflect.Value {
			s := args[0].String()
			n := int(args[1].Int())
			runtime.Gosched()
			v := chanRoundTrip(int64(n))
			runtime.GC()
			p := makePayload(v+10, s)
			err := errors.New("mf-err-" + s)
			runtime.Gosched()
			runtime.GC()
			return []reflect.Value{
				reflect.ValueOf(int(v) + 3),
				reflect.ValueOf(p),
				reflect.ValueOf("ok:" + s),
				reflect.ValueOf(&err).Elem(),
			}
		},
	).Interface().(func(string, int) (int, *Payload, string, error))
	rn, rp, rs, rerr := mfMulti("alpha", 15)
	runtime.GC()
	if rn != 33 || rs != "ok:alpha" || rerr == nil || rerr.Error() != "mf-err-alpha" {
		fail(fmt.Sprintf("mfMulti got (%d,%q,%v)", rn, rs, rerr))
	}
	checkPayload("mfMulti.p", rp, 40, "alpha")

	// 4. Large >64B explicit-sret struct return.
	mfBig := reflect.MakeFunc(
		reflect.TypeOf((func(int64, *Payload) BigResult)(nil)),
		func(args []reflect.Value) []reflect.Value {
			x := args[0].Int()
			in := args[1].Interface().(*Payload)
			runtime.Gosched()
			v := chanRoundTrip(x)
			runtime.GC()
			checkPayload("mfBig.in", in, x, "mf-big-in")
			var res BigResult
			res.ID = v + 100
			res.Note = "mf-big-ok"
			for i := range res.Items {
				res.Items[i] = makePayload(v+int64(i)*3, fmt.Sprintf("m%d", i))
			}
			runtime.Gosched()
			runtime.GC()
			return []reflect.Value{reflect.ValueOf(res)}
		},
	).Interface().(func(int64, *Payload) BigResult)
	big := mfBig(12, makePayload(12, "mf-big-in"))
	runtime.GC()
	if big.ID != 124 || big.Note != "mf-big-ok" {
		fail(fmt.Sprintf("mfBig header got (%d,%q)", big.ID, big.Note))
	}
	for i := range big.Items {
		checkPayload("mfBig.item", big.Items[i], 24+int64(i)*3, fmt.Sprintf("m%d", i))
	}

	// 5. Trailing zero-sized multi-return (int64, struct{}).
	mfZero := reflect.MakeFunc(
		reflect.TypeOf((func(int64) (int64, struct{}))(nil)),
		func(args []reflect.Value) []reflect.Value {
			runtime.Gosched()
			v := chanRoundTrip(args[0].Int())
			runtime.GC()
			return []reflect.Value{reflect.ValueOf(v + 9), reflect.ValueOf(struct{}{})}
		},
	).Interface().(func(int64) (int64, struct{}))
	if z, _ := mfZero(19); z != 47 {
		fail(fmt.Sprintf("mfZero=%d want 47", z))
	}

	// 6. Void return via both direct call and go statement.
	done := make(chan int64, 2)
	mfVoid := reflect.MakeFunc(
		reflect.TypeOf((func())(nil)),
		func([]reflect.Value) []reflect.Value {
			runtime.Gosched()
			v := chanRoundTrip(25)
			runtime.GC()
			done <- v
			return nil
		},
	).Interface().(func())
	mfVoid()
	go mfVoid()
	if a, b := <-done, <-done; a != 50 || b != 50 {
		fail(fmt.Sprintf("mfVoid got (%d,%d) want (50,50)", a, b))
	}
}

func testMethodValueAndReflectCallSuite() {
	svc := &Svc{Base: 1000, Name: "svc"}
	vSvc := reflect.ValueOf(svc)

	// Bound MethodByName: scalar, ptr, multi, big, trailing-zero.
	mvScalar := vSvc.MethodByName("ComputeScalar").Interface().(func(int64) int64)
	if got := mvScalar(17); got != 1034 {
		fail(fmt.Sprintf("mvScalar=%d want 1034", got))
	}

	mvPtr := vSvc.MethodByName("ComputePtr").Interface().(func(*Payload) *Payload)
	pOut := mvPtr(makePayload(41, "mv-in"))
	runtime.GC()
	checkPayload("mvPtr.out", pOut, 1082, "svc:mv-in")

	mvMulti := vSvc.MethodByName("ComputeMulti").Interface().(func(int, string) (int, *Payload, string, error))
	mn, mp, ms, merr := mvMulti(22, "beta")
	runtime.GC()
	if mn != 45 || ms != "svc/beta" || merr == nil || merr.Error() != "mv-err-beta" {
		fail(fmt.Sprintf("mvMulti got (%d,%q,%v)", mn, ms, merr))
	}
	checkPayload("mvMulti.p", mp, 1044, "beta")

	mvBig := vSvc.MethodByName("ComputeBig").Interface().(func(int64, *Payload) BigResult)
	mb := mvBig(8, makePayload(8, "big-in"))
	runtime.GC()
	if mb.ID != 1016 || mb.Note != "svc-big" {
		fail(fmt.Sprintf("mvBig header got (%d,%q)", mb.ID, mb.Note))
	}
	for i := range mb.Items {
		checkPayload("mvBig.item", mb.Items[i], 16+int64(i), fmt.Sprintf("b%d", i))
	}

	mvZero := vSvc.MethodByName("ComputeTrailZero").Interface().(func(int64) (int64, struct{}))
	if mz, _ := mvZero(13); mz != 1026 {
		fail(fmt.Sprintf("mvZero=%d want 1026", mz))
	}

	// Value-receiver MethodByName.
	mvVal := reflect.ValueOf(ValSvc{Add: 200}).MethodByName("ComputeVal").Interface().(func(*Payload) (int64, *Payload))
	vn, vp := mvVal(makePayload(14, "val"))
	runtime.GC()
	if vn != 228 {
		fail(fmt.Sprintf("mvVal n=%d want 228", vn))
	}
	checkPayload("mvVal.p", vp, 228, "val-val")

	// Interface-receiver MethodByName.
	var d Doer = svc
	mvIface := reflect.ValueOf(&d).Elem().MethodByName("Do").Interface().(func(int64, *Payload) (int64, *Payload))
	in, ip := mvIface(9, makePayload(9, "do"))
	runtime.GC()
	if in != 1018 {
		fail(fmt.Sprintf("mvIface n=%d want 1018", in))
	}
	checkPayload("mvIface.p", ip, 18, "do-iface")

	// Direct reflect.Value.Call on compiled suspending methods & functions.
	callRes := vSvc.MethodByName("ComputeMulti").Call([]reflect.Value{reflect.ValueOf(30), reflect.ValueOf("rcall")})
	runtime.GC()
	if callRes[0].Int() != 61 || callRes[2].String() != "svc/rcall" || callRes[3].Interface().(error).Error() != "mv-err-rcall" {
		fail("reflect.Value.Call ComputeMulti mismatch")
	}
	checkPayload("rcall.p", callRes[1].Interface().(*Payload), 1060, "rcall")

	zeroCall := vSvc.MethodByName("ComputeTrailZero").Call([]reflect.Value{reflect.ValueOf(int64(7))})
	if zeroCall[0].Int() != 1014 {
		fail(fmt.Sprintf("reflect.Value.Call ComputeTrailZero=%d want 1014", zeroCall[0].Int()))
	}

	// reflect.Value.Call on a suspending MakeFunc value (exercises reflectcall isMF shortcut).
	mfForCall := reflect.MakeFunc(
		reflect.TypeOf((func(string, int) (int, *Payload, string, error))(nil)),
		func(args []reflect.Value) []reflect.Value {
			s := args[0].String()
			n := int(args[1].Int())
			runtime.Gosched()
			v := chanRoundTrip(int64(n))
			runtime.GC()
			p := makePayload(v+20, "ismf:"+s)
			err := errors.New("ismf-err-" + s)
			runtime.Gosched()
			return []reflect.Value{
				reflect.ValueOf(int(v) + 5),
				reflect.ValueOf(p),
				reflect.ValueOf("mfcall:" + s),
				reflect.ValueOf(&err).Elem(),
			}
		},
	)
	mfCallRes := mfForCall.Call([]reflect.Value{reflect.ValueOf("via-call"), reflect.ValueOf(13)})
	runtime.GC()
	if mfCallRes[0].Int() != 31 || mfCallRes[2].String() != "mfcall:via-call" || mfCallRes[3].Interface().(error).Error() != "ismf-err-via-call" {
		fail("reflect.Value.Call MakeFunc (isMF) mismatch")
	}
	checkPayload("ismf.p", mfCallRes[1].Interface().(*Payload), 46, "ismf:via-call")

	// reflect.Value.Call on a materialized bound method value (exercises reflectcall isMV shortcut).
	mvMatCallRes := reflect.ValueOf(mvMulti).Call([]reflect.Value{reflect.ValueOf(19), reflect.ValueOf("ismv")})
	runtime.GC()
	if mvMatCallRes[0].Int() != 39 || mvMatCallRes[2].String() != "svc/ismv" || mvMatCallRes[3].Interface().(error).Error() != "mv-err-ismv" {
		fail("reflect.Value.Call materialized MethodValue (isMV) mismatch")
	}
	checkPayload("ismv.p", mvMatCallRes[1].Interface().(*Payload), 1038, "ismv")

	// Recursive MakeFunc -> MethodByName -> MakeFunc nested suspension.
	mfInner := reflect.MakeFunc(
		reflect.TypeOf((func(*Payload) *Payload)(nil)),
		func(args []reflect.Value) []reflect.Value {
			p := args[0].Interface().(*Payload)
			runtime.Gosched()
			v := chanRoundTrip(p.ID)
			runtime.GC()
			return []reflect.Value{reflect.ValueOf(makePayload(v+1, p.Tag+"-in"))}
		},
	).Interface().(func(*Payload) *Payload)

	mfOuter := reflect.MakeFunc(
		reflect.TypeOf((func(*Payload) *Payload)(nil)),
		func(args []reflect.Value) []reflect.Value {
			p := args[0].Interface().(*Payload)
			runtime.Gosched()
			mid := mvPtr(p)
			runtime.GC()
			fin := mfInner(mid)
			runtime.Gosched()
			return []reflect.Value{reflect.ValueOf(fin)}
		},
	).Interface().(func(*Payload) *Payload)
	nested := mfOuter(makePayload(5, "nest"))
	runtime.GC()
	// mvPtr(5) -> 1000+10 = 1010 ("svc:nest"); mfInner(1010) -> 2020+1 = 2021 ("svc:nest-in")
	checkPayload("nested.out", nested, 2021, "svc:nest-in")
}
` + wasmMakeFuncSuspendExtraSrc

	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/wasmmfsusp\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", src)

	for _, opt := range []string{"-O0", "-Os", "-O2"} {
		opt := opt
		t.Run("wasip1_wasmtime_"+strings.TrimPrefix(opt, "-"), func(t *testing.T) {
			t.Parallel()
			outPath := filepath.Join(t.TempDir(), "mfsusp_wasi_"+strings.TrimPrefix(opt, "-")+".wasm")
			llgoBuild(t, buildOpts{
				Dir:    modDir,
				Output: outPath,
				Opt:    opt,
				Env:    []string{"GOOS=wasip1", "GOARCH=wasm"},
			})

			wasmtime, err := exec.LookPath("wasmtime")
			if err != nil {
				t.Skip("wasmtime unavailable; wasip1/wasm build passed")
			}
			runWasmtime := func(label string, extraArgs ...string) {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				args := append(extraArgs, outPath)
				cmd := exec.CommandContext(ctx, wasmtime, args...)
				cmd.Env = wasmtimeEnv()
				var stdout, stderr bytes.Buffer
				cmd.Stdout = &stdout
				cmd.Stderr = &stderr
				if err := cmd.Run(); err != nil {
					t.Fatalf("wasmtime (%s, %s) failed: %v\nstdout=%q\nstderr=%q", opt, label, err, stdout.String(), stderr.String())
				}
				if !strings.Contains(stdout.String(), "WASM-MAKEFUNC-SUSPEND-ALL-PASS") {
					t.Fatalf("wasmtime (%s, %s) unexpected output:\nstdout=%q\nstderr=%q", opt, label, stdout.String(), stderr.String())
				}
			}
			runWasmtime("default")
			runWasmtime("GOGC=1", "--env", "GOGC=1")
		})
	}

	t.Run("js_wasm_node_O2", func(t *testing.T) {
		t.Parallel()
		outPath := filepath.Join(t.TempDir(), "mfsusp_js_O2.wasm")
		llgoBuild(t, buildOpts{
			Dir:    modDir,
			Output: outPath,
			Opt:    "-O2",
			Env:    []string{"GOOS=js", "GOARCH=wasm"},
		})

		nodePath, err := exec.LookPath("node")
		wasmExecNode := findGoWasmExecFile(t, "wasm_exec_node.js")
		if err != nil || wasmExecNode == "" {
			t.Skip("node or GOROOT wasm_exec_node.js unavailable; js/wasm build passed")
		}
		runNode := func(label string, extraEnv ...string) {
			ctx, cancel := context.WithTimeout(context.Background(), wasmNodeExecTimeout())
			defer cancel()
			cmd := exec.CommandContext(ctx, nodePath, wasmExecNode, outPath)
			cmd.Env = wasmNodeMinimalEnv(extraEnv...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("node (%s) failed: %v\nstdout=%q\nstderr=%q", label, err, stdout.String(), stderr.String())
			}
			if !strings.Contains(stdout.String(), "WASM-MAKEFUNC-SUSPEND-ALL-PASS") {
				t.Fatalf("node (%s) unexpected output:\nstdout=%q\nstderr=%q", label, stdout.String(), stderr.String())
			}
		}
		runNode("default")
		runNode("GOGC=1", "GOGC=1")
	})
}
