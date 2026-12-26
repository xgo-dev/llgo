package runtimeabi

import (
	"bytes"
	"context"
	"io"
	"math/bits"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

type finNode struct {
	Child *int
	Next  *finNode
	Tag   string
}

type finTagger interface {
	GetTag() string
}

func (n *finNode) GetTag() string { return n.Tag }

func TestSetFinalizerAndAddCleanup(t *testing.T) {
	// 1. SetFinalizer with pointer arg & transitive child survival.
	finCh := make(chan int, 1)
	func() {
		v := 777
		n := &finNode{Child: &v, Tag: "ptr"}
		runtime.SetFinalizer(n, func(p *finNode) {
			finCh <- *p.Child
		})
	}()
	runtime.GC()
	select {
	case got := <-finCh:
		if got != 777 {
			t.Fatalf("fin_ptr = %d, want 777", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SetFinalizer pointer timed out")
	}

	// 2. SetFinalizer with any and non-empty interface arg.
	anyCh := make(chan string, 1)
	func() {
		n := &finNode{Tag: "iface-any"}
		runtime.SetFinalizer(n, func(x any) {
			anyCh <- x.(*finNode).Tag
		})
	}()
	ifaceCh := make(chan string, 1)
	func() {
		n := &finNode{Tag: "iface-tagger"}
		runtime.SetFinalizer(n, func(x finTagger) {
			ifaceCh <- x.GetTag()
		})
	}()
	runtime.GC()
	if gotAny, gotIface := <-anyCh, <-ifaceCh; gotAny != "iface-any" || gotIface != "iface-tagger" {
		t.Fatalf("fin_iface = (%q, %q), want (iface-any, iface-tagger)", gotAny, gotIface)
	}

	// 3. SetFinalizer blocking on an unbuffered channel (must run on its own goroutine).
	unbuf := make(chan int)
	func() {
		v := 99
		n := &finNode{Child: &v, Tag: "unbuf"}
		runtime.SetFinalizer(n, func(x *finNode) {
			unbuf <- *x.Child
		})
	}()
	runtime.GC()
	if got := <-unbuf; got != 99 {
		t.Fatalf("fin_unbuf = %d, want 99", got)
	}

	// 4. SetFinalizer(p, nil) clears previously registered finalizer.
	cleared := false
	func() {
		n := &finNode{Tag: "clear"}
		runtime.SetFinalizer(n, func(*finNode) { cleared = true })
		runtime.SetFinalizer(n, nil)
	}()
	runtime.GC()
	runtime.Gosched()
	if cleared {
		t.Fatal("cleared finalizer unexpectedly executed")
	}

	// 5. SetFinalizer supports finalizers returning large (>64B sret) values.
	sretCh := make(chan string, 1)
	func() {
		n := &finNode{Tag: "sret-ok"}
		runtime.SetFinalizer(n, func(p *finNode) [10]int {
			sretCh <- p.Tag
			return [10]int{1, 2, 3}
		})
	}()
	runtime.GC()
	if got := <-sretCh; got != "sret-ok" {
		t.Fatalf("fin_sret = %q, want sret-ok", got)
	}

	// 6. AddCleanup panics when arg == ptr.
	selfArgPanicked := false
	func() {
		defer func() { selfArgPanicked = recover() != nil }()
		n := &finNode{Tag: "self"}
		runtime.AddCleanup(n, func(*finNode) {}, n)
	}()
	if !selfArgPanicked {
		t.Fatal("AddCleanup(n, fn, n) did not panic")
	}

	// 7. io.MultiReader exhausted reader cleanup.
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
	first := string(buf)
	runtime.GC()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("AddCleanup MultiReader timed out")
	}
	n2, err2 := io.ReadFull(mr, buf[:2])
	if n1 != 4 || first != "foob" || err1 != nil || n2 != 2 || string(buf[:2]) != "ar" || err2 != nil {
		t.Fatalf("multireader = (%d,%q,%v) (%d,%q,%v)", n1, first, err1, n2, string(buf[:2]), err2)
	}

	// 8. Multiple AddCleanup on one object + Cleanup.Stop cancellation.
	cCh := make(chan int, 2)
	stopped := false
	func() {
		n := &finNode{Tag: "multi"}
		runtime.AddCleanup(n, func(v int) { cCh <- v }, 1)
		cStop := runtime.AddCleanup(n, func(b *bool) { *b = true }, &stopped)
		runtime.AddCleanup(n, func(v int) { cCh <- v }, 2)
		cStop.Stop()
	}()
	runtime.GC()
	v1, v2 := <-cCh, <-cCh
	if v1 > v2 {
		v1, v2 = v2, v1
	}
	if v1 != 1 || v2 != 2 || stopped {
		t.Fatalf("cleanup_multi = (%d, %d, stopped=%v), want (1, 2, false)", v1, v2, stopped)
	}

	// 9. SetFinalizer dependency ordering (A -> B) for both registration orders.
	runOrder := func(regBFirst bool) string {
		ordCh := make(chan string, 2)
		func() {
			b := &finNode{Tag: "B"}
			a := &finNode{Next: b, Tag: "A"}
			if regBFirst {
				runtime.SetFinalizer(b, func(p *finNode) { ordCh <- p.Tag })
				runtime.SetFinalizer(a, func(p *finNode) { ordCh <- p.Tag })
			} else {
				runtime.SetFinalizer(a, func(p *finNode) { ordCh <- p.Tag })
				runtime.SetFinalizer(b, func(p *finNode) { ordCh <- p.Tag })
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
			t.Fatalf("finalizer dependency order (regBFirst=%v) timed out: got %v", regBFirst, got)
		}
		return got[0] + "->" + got[1]
	}
	if gotBA, gotAB := runOrder(true), runOrder(false); gotBA != "A->B" || gotAB != "A->B" {
		t.Fatalf("fin_order = (%q, %q), want (A->B, A->B)", gotBA, gotAB)
	}

	// 10. Resurrection of A keeps B alive even when B was registered before A.
	var resurrectedA *finNode
	bRanOnResurrect := false
	resurrectDone := make(chan struct{}, 1)
	func() {
		b := &finNode{Tag: "kept-B"}
		a := &finNode{Next: b, Tag: "kept-A"}
		runtime.SetFinalizer(b, func(*finNode) { bRanOnResurrect = true })
		runtime.SetFinalizer(a, func(p *finNode) {
			resurrectedA = p
			resurrectDone <- struct{}{}
		})
	}()
	runtime.GC()
	select {
	case <-resurrectDone:
	case <-time.After(2 * time.Second):
		t.Fatal("finalizer resurrection timed out")
	}
	for range 3 {
		runtime.GC()
		runtime.Gosched()
	}
	if resurrectedA == nil || resurrectedA.Next == nil || resurrectedA.Next.Tag != "kept-B" || bRanOnResurrect {
		t.Fatalf("fin_resurrect failed: resurrectedA=%+v bRan=%v", resurrectedA, bRanOnResurrect)
	}
	runtime.KeepAlive(resurrectedA)
}

func TestSetFinalizerWrongTypeRejects(t *testing.T) {
	if os.Getenv("LLGO_TEST_FINALIZER_WRONG_TYPE") == "1" {
		n := &finNode{Tag: "wrong-type"}
		runtime.SetFinalizer(n, func(*int) {})
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSetFinalizerWrongTypeRejects$")
	cmd.Env = append(os.Environ(), "LLGO_TEST_FINALIZER_WRONG_TYPE=1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected non-zero exit for mismatched SetFinalizer param type, got exit 0: %q", string(out))
	}
	if !strings.Contains(string(out), "SetFinalizer") {
		t.Fatalf("expected SetFinalizer diagnostic, got: %q", string(out))
	}
}

func TestContextCancelErrDoneRaceAndMathBitsPanics(t *testing.T) {
	runRace10 := func() {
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

	runRace10()
	done := make(chan struct{})
	go func() {
		runRace10()
		close(done)
	}()
	<-done

	var r1 any
	func() {
		defer func() { r1 = recover() }()
		_, _ = bits.Div(0, 1, 0)
	}()
	e1, ok1 := r1.(error)
	if !ok1 || e1 == nil || e1.Error() != "runtime error: integer divide by zero" {
		t.Fatalf("bits.Div zero mismatch: %#v", r1)
	}

	var r2 any
	func() {
		defer func() { r2 = recover() }()
		_, _ = bits.Div(1, 0, 1)
	}()
	e2, ok2 := r2.(error)
	if !ok2 || e2 == nil || e2.Error() != "runtime error: integer overflow" {
		t.Fatalf("bits.Div overflow mismatch: %#v", r2)
	}
}
