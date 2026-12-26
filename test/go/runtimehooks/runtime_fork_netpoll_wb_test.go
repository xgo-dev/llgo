package runtimehooks

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRuntimeForkHelperChild(t *testing.T) {
	if os.Getenv("LLGO_FORK_HELPER_CHILD") != "1" {
		return
	}
	fmt.Println("FORK_HELPER_CHILD_OK")
}

func TestRuntimeForkUnderContinuousGC(t *testing.T) {
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	var stopGC atomic.Bool
	var gcWG sync.WaitGroup
	gcWG.Add(2)
	for g := 0; g < 2; g++ {
		go func(id int) {
			defer gcWG.Done()
			for !stopGC.Load() {
				junk := make([]*int, 128)
				for i := range junk {
					v := id*1000 + i
					junk[i] = &v
				}
				runtime.GC()
			}
		}(g)
	}

	const workers = 4
	const perWorker = 6
	errCh := make(chan error, workers*perWorker)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				cmd := exec.Command(exe, "-test.run=^TestRuntimeForkHelperChild$")
				cmd.Env = append(os.Environ(), "LLGO_FORK_HELPER_CHILD=1")
				out, runErr := cmd.CombinedOutput()
				if runErr != nil {
					errCh <- fmt.Errorf("worker=%d iter=%d: %v (out=%q)", wid, i, runErr, string(out))
					return
				}
				if !strings.Contains(string(out), "FORK_HELPER_CHILD_OK") {
					errCh <- fmt.Errorf("worker=%d iter=%d: missing marker in %q", wid, i, string(out))
					return
				}
			}
		}(w)
	}

	wg.Wait()
	stopGC.Store(true)
	gcWG.Wait()
	close(errCh)
	for e := range errCh {
		t.Fatal(e)
	}
}

func TestRuntimeNetpollDeadlineResetClearReuse(t *testing.T) {
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	// 1. Rapidly reset and clear tight deadlines on an active TCP connection
	//    and verify stale timers never expire a subsequent long deadline.
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		c, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer c.Close()
		var buf [8]byte
		_, _ = c.Read(buf[:])
		time.Sleep(15 * time.Millisecond)
		_, _ = c.Write([]byte("PONG"))
		_, _ = c.Read(buf[:])
	}()

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	defer conn.Close()

	for i := 0; i < 60; i++ {
		if err := conn.SetReadDeadline(time.Now().Add(time.Duration(1+i%3) * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline short iter %d: %v", i, err)
		}
		if i%2 == 0 {
			if err := conn.SetReadDeadline(time.Time{}); err != nil {
				t.Fatalf("SetReadDeadline clear iter %d: %v", i, err)
			}
		} else {
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatalf("SetReadDeadline long iter %d: %v", i, err)
			}
		}
	}
	// Let any in-flight short timers from the loop fire while a long deadline is active.
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline final long: %v", err)
	}
	if _, err := conn.Write([]byte("PING")); err != nil {
		t.Fatalf("Write PING: %v", err)
	}
	var resp [4]byte
	if _, err := conn.Read(resp[:]); err != nil {
		t.Fatalf("stale timer falsely timed out active long deadline: %v", err)
	}
	if string(resp[:]) != "PONG" {
		t.Fatalf("unexpected reply %q, want PONG", string(resp[:]))
	}

	// Verify an actual short read deadline fires cleanly with Timeout() == true.
	if err := conn.SetReadDeadline(time.Now().Add(25 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline 25ms: %v", err)
	}
	var extra [4]byte
	_, err = conn.Read(extra[:])
	if err == nil {
		t.Fatal("expected timeout error on Read")
	}
	if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("expected net timeout error, got %v", err)
	}
	conn.Close()
	<-serverDone

	// 2. Churn open/short-deadline/close/reuse cycles so pollDesc instances are
	//    recycled through rtPollFree while timers race with Close.
	const churn = 24
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for i := 0; i < churn; i++ {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(sc net.Conn) {
				defer sc.Close()
				_, _ = sc.Write([]byte("OK"))
				var b [4]byte
				_, _ = sc.Read(b[:])
			}(c)
		}
	}()

	for i := 0; i < churn; i++ {
		c, derr := net.Dial("tcp", ln.Addr().String())
		if derr != nil {
			t.Fatalf("churn dial %d: %v", i, derr)
		}
		// Arm a very short deadline and immediately replace it with a long one.
		_ = c.SetReadDeadline(time.Now().Add(time.Millisecond))
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var buf [2]byte
		if _, rerr := c.Read(buf[:]); rerr != nil {
			c.Close()
			t.Fatalf("churn read %d failed (possible recycled pollDesc timeout leak): %v", i, rerr)
		}
		// Arm another short deadline right before Close to race close vs timer fire.
		_ = c.SetReadDeadline(time.Now().Add(time.Millisecond))
		c.Close()
	}
	<-acceptDone
}

type wbTestNode struct {
	id   int
	tag  string
	next *wbTestNode
}

func TestRuntimeReflectAndChanWriteBarriersUnderGC(t *testing.T) {
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	var stopGC atomic.Bool
	var gcWG sync.WaitGroup
	gcWG.Add(1)
	go func() {
		defer gcWG.Done()
		for !stopGC.Load() {
			runtime.GC()
		}
	}()

	// 1. reflect.Copy + reflect.Value.SetZero on pointer slices under concurrent GC.
	const n = 64
	src := make([]*wbTestNode, n)
	dst := make([]*wbTestNode, n)
	for round := 0; round < 40; round++ {
		for i := 0; i < n; i++ {
			child := &wbTestNode{id: round*1000 + i, tag: "child"}
			src[i] = &wbTestNode{id: round*100 + i, tag: "parent", next: child}
		}
		copied := reflect.Copy(reflect.ValueOf(dst), reflect.ValueOf(src))
		if copied != n {
			stopGC.Store(true)
			gcWG.Wait()
			t.Fatalf("reflect.Copy returned %d, want %d", copied, n)
		}
		// Clear src via reflect.Value.SetZero (exercises reflect.typedarrayclear / typedmemclr).
		sv := reflect.ValueOf(src)
		for i := 0; i < n; i++ {
			sv.Index(i).SetZero()
		}
		runtime.GC()
		for i, nd := range dst {
			if nd == nil || nd.id != round*100+i || nd.next == nil || nd.next.id != round*1000+i {
				stopGC.Store(true)
				gcWG.Wait()
				t.Fatalf("corrupted node after reflect.Copy+GC at round=%d i=%d: %#v", round, i, nd)
			}
		}
	}

	// 2. Buffered and unbuffered pointer channel handoffs under concurrent GC.
	for _, capSize := range []int{0, 1, 8} {
		ch := make(chan *wbTestNode, capSize)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				ch <- &wbTestNode{
					id:   i,
					tag:  "chan",
					next: &wbTestNode{id: i + 10000, tag: "leaf"},
				}
			}
			close(ch)
		}()
		count := 0
		for nd := range ch {
			if nd == nil || nd.id != count || nd.next == nil || nd.next.id != count+10000 {
				stopGC.Store(true)
				gcWG.Wait()
				t.Fatalf("cap=%d corrupted chan node at %d: %#v", capSize, count, nd)
			}
			count++
		}
		wg.Wait()
		if count != 200 {
			stopGC.Store(true)
			gcWG.Wait()
			t.Fatalf("cap=%d received %d items, want 200", capSize, count)
		}
	}

	stopGC.Store(true)
	gcWG.Wait()
}
