package gotest

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSelectReadyCaseDistribution(t *testing.T) {
	const trials = 4000
	for _, tc := range []struct {
		idle     int
		disabled bool
	}{{idle: 2}, {idle: 1}, {idle: 1, disabled: true}} {
		var channels [3]chan int
		var cases [3]reflect.SelectCase
		for i := range channels {
			if i != tc.idle || !tc.disabled {
				channels[i] = make(chan int)
			}
			if i != tc.idle {
				close(channels[i])
			}
			cases[i] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(channels[i])}
		}

		var direct, reflected [3]int
		for range trials {
			select {
			case <-channels[0]:
				direct[0]++
			case <-channels[1]:
				direct[1]++
			case <-channels[2]:
				direct[2]++
			default:
				t.Fatal("selected default with two ready cases")
			}
			chosen, _, _ := reflect.Select(cases[:])
			reflected[chosen]++
		}

		// A random cyclic start gives case 0 either 1/3 or 2/3 of the
		// selections. Both fall well outside this tolerance around 1/2.
		balanced := func(counts [3]int) bool {
			return counts[tc.idle] == 0 && counts[0] >= trials*4/10 && counts[0] <= trials*6/10
		}
		if !balanced(direct) || !balanced(reflected) {
			t.Errorf("idle case %d (disabled=%t), select %v, reflect.Select %v, want an even split between ready cases", tc.idle, tc.disabled, direct, reflected)
		}
	}
}

func TestSelectDefaultObservesChannelAtomically(t *testing.T) {
	// On a one-slot channel either a send or a receive can always proceed.
	// Concurrent selects can change which operation is ready between probes.
	const trials = 10000
	ch := make(chan int, 1)
	channel := reflect.ValueOf(ch)
	cases := []reflect.SelectCase{
		{Dir: reflect.SelectSend, Chan: channel, Send: reflect.ValueOf(1)},
		{Dir: reflect.SelectRecv, Chan: channel},
		{Dir: reflect.SelectDefault},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range trials {
			select {
			case ch <- 1:
			case <-ch:
			default:
				t.Errorf("select chose default at iteration %d", i)
				return
			}
		}
	}()

	for i := range trials {
		if chosen, _, _ := reflect.Select(cases); cases[chosen].Dir == reflect.SelectDefault {
			t.Errorf("reflect.Select chose default at iteration %d", i)
			break
		}
	}
	<-done
}

func TestSelectDefaultDuringChannelHandoff(t *testing.T) {
	const trials = 10000
	var channels [4]chan int
	var cases [len(channels) + 1]reflect.SelectCase
	for i := range channels {
		channels[i] = make(chan int, 1)
		cases[i] = reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(channels[i])}
	}
	cases[len(channels)].Dir = reflect.SelectDefault

	// Publish the token on the next channel before removing it from the
	// previous one, so every select has at least one ready receive.
	channels[0] <- 1
	done := make(chan struct{})
	go func() {
		for i := range trials {
			channels[(i+1)%len(channels)] <- 1
			<-channels[i%len(channels)]
		}
		close(done)
	}()
	for i := range trials {
		chosen, _, _ := reflect.Select(cases[:])
		if chosen == len(channels) {
			t.Errorf("selected default during channel handoff at iteration %d", i)
			break
		}
		channels[chosen] <- 1
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("channel handoff producer did not finish")
	}
}

func TestNilChannelSendRecvBlock(t *testing.T) {
	done := make(chan string, 2)
	var ch chan int

	go func() {
		ch <- 1
		done <- "send"
	}()
	go func() {
		<-ch
		done <- "recv"
	}()

	time.Sleep(20 * time.Millisecond)
	select {
	case op := <-done:
		t.Fatalf("nil channel %s completed, want block", op)
	default:
	}
}

func TestNilChannelSelectCasesUseDefault(t *testing.T) {
	var ch chan int

	select {
	case ch <- 1:
		t.Fatal("nil channel send case selected")
	case <-ch:
		t.Fatal("nil channel receive case selected")
	default:
	}
}

func TestClosedChannelSendPanics(t *testing.T) {
	ch := make(chan int)
	close(ch)

	expectChannelPanicContaining(t, "send on closed channel", func() {
		ch <- 1
	})
}

func TestClosedChannelSelectSendPanics(t *testing.T) {
	ch := make(chan int)
	close(ch)

	expectChannelPanicContaining(t, "send on closed channel", func() {
		select {
		case ch <- 1:
		default:
			t.Fatal("closed channel send selected default")
		}
	})
}

func TestClosedChannelSelectRecvReturnsZero(t *testing.T) {
	ch := make(chan int)
	close(ch)

	select {
	case v, ok := <-ch:
		if v != 0 || ok {
			t.Fatalf("closed channel receive = %d, %v; want 0, false", v, ok)
		}
	default:
		t.Fatal("closed channel receive did not select")
	}
}

func TestHighFrequencySelectRecvHandshake(t *testing.T) {
	const n = 100000
	ch := make(chan int)
	dummy := make(chan int)
	done := make(chan struct{})

	go func() {
		for i := 0; i < n; i++ {
			ch <- i
		}
		close(done)
	}()

	for i := 0; i < n; i++ {
		select {
		case v := <-ch:
			if v != i {
				t.Fatalf("receive %d = %d", i, v)
			}
		case <-dummy:
			t.Fatal("dummy channel selected")
		}
	}

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("sender did not finish")
	}
}

func TestSelectMoreThanInlineCases(t *testing.T) {
	// Exercise blocking select with more than the 8 inline cached waiters,
	// covering both inline and heap-allocated waiters plus close/panic reuse.
	ch := make([]chan int, 12)
	for i := range ch {
		ch[i] = make(chan int)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for round := 0; round < 20; round++ {
			idx := round % len(ch)
			ch[idx] <- round + 1
		}
	}()

	for round := 0; round < 20; round++ {
		var got int
		select {
		case got = <-ch[0]:
		case got = <-ch[1]:
		case got = <-ch[2]:
		case got = <-ch[3]:
		case got = <-ch[4]:
		case got = <-ch[5]:
		case got = <-ch[6]:
		case got = <-ch[7]:
		case got = <-ch[8]:
		case got = <-ch[9]:
		case got = <-ch[10]:
		case got = <-ch[11]:
		}
		if got != round+1 {
			t.Fatalf("round %d: got %d, want %d", round, got, round+1)
		}
	}

	// Block across all 12 open channels (so 4 cases spill past the 8 inline slots
	// to heap-allocated waiters) while another goroutine closes one channel.
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		time.Sleep(time.Millisecond)
		close(ch[11])
	}()
	select {
	case v, ok := <-ch[0]:
		t.Fatalf("unexpected recv on ch[0]: (%d, %v)", v, ok)
	case v, ok := <-ch[1]:
		t.Fatalf("unexpected recv on ch[1]: (%d, %v)", v, ok)
	case v, ok := <-ch[2]:
		t.Fatalf("unexpected recv on ch[2]: (%d, %v)", v, ok)
	case v, ok := <-ch[3]:
		t.Fatalf("unexpected recv on ch[3]: (%d, %v)", v, ok)
	case v, ok := <-ch[4]:
		t.Fatalf("unexpected recv on ch[4]: (%d, %v)", v, ok)
	case v, ok := <-ch[5]:
		t.Fatalf("unexpected recv on ch[5]: (%d, %v)", v, ok)
	case v, ok := <-ch[6]:
		t.Fatalf("unexpected recv on ch[6]: (%d, %v)", v, ok)
	case v, ok := <-ch[7]:
		t.Fatalf("unexpected recv on ch[7]: (%d, %v)", v, ok)
	case v, ok := <-ch[8]:
		t.Fatalf("unexpected recv on ch[8]: (%d, %v)", v, ok)
	case v, ok := <-ch[9]:
		t.Fatalf("unexpected recv on ch[9]: (%d, %v)", v, ok)
	case v, ok := <-ch[10]:
		t.Fatalf("unexpected recv on ch[10]: (%d, %v)", v, ok)
	case v, ok := <-ch[11]:
		if v != 0 || ok {
			t.Fatalf("closed ch[11] = (%d, %v), want (0, false)", v, ok)
		}
	}
	<-closeDone
	<-done

	// Verify a blocking send-on-closed wake releases the cached select state cleanly
	// and allows a subsequent blocking select to reuse it.
	sendClosed := make(chan int)
	panicCloseDone := make(chan struct{})
	go func() {
		defer close(panicCloseDone)
		time.Sleep(time.Millisecond)
		close(sendClosed)
	}()
	expectChannelPanicContaining(t, "send on closed channel", func() {
		select {
		case sendClosed <- 1:
		case <-ch[0]:
		}
	})
	<-panicCloseDone

	reuseDone := make(chan struct{})
	go func() {
		defer close(reuseDone)
		time.Sleep(time.Millisecond)
		ch[10] <- 99
	}()
	select {
	case v := <-ch[10]:
		if v != 99 {
			t.Fatalf("post-panic blocking select got %d, want 99", v)
		}
	case <-ch[0]:
		t.Fatal("unexpected recv on ch[0]")
	}
	<-reuseDone
}

func TestChannelCloseWakesManyWaiters(t *testing.T) {
	const waiters = 24
	for round := 0; round < 10; round++ {
		recvCh := make(chan int)
		sendCh := make(chan int)
		idle := make(chan int)
		ready := make(chan struct{}, waiters*3)
		done := make(chan error, waiters*3)

		for i := 0; i < waiters; i++ {
			go func() {
				ready <- struct{}{}
				v, ok := <-recvCh
				if v != 0 || ok {
					done <- fmt.Errorf("recv got (%d, %v), want (0, false)", v, ok)
					return
				}
				done <- nil
			}()
			go func() {
				ready <- struct{}{}
				select {
				case v, ok := <-recvCh:
					if v != 0 || ok {
						done <- fmt.Errorf("select recv got (%d, %v), want (0, false)", v, ok)
						return
					}
					done <- nil
				case <-idle:
					done <- fmt.Errorf("unexpected idle recv")
				}
			}()
			go func() {
				ready <- struct{}{}
				defer func() {
					if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "send on closed channel") {
						done <- fmt.Errorf("send panic = %v, want send on closed channel", r)
						return
					}
					done <- nil
				}()
				sendCh <- 1
			}()
		}

		for i := 0; i < waiters*3; i++ {
			<-ready
		}
		time.Sleep(time.Millisecond)
		close(recvCh)
		close(sendCh)
		for i := 0; i < waiters*3; i++ {
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("round %d: %v", round, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("round %d: timed out waiting for waiter %d", round, i)
			}
		}
	}
}

func expectChannelPanicContaining(t *testing.T, want string, f func()) {
	t.Helper()
	defer func() {
		err := recover()
		if err == nil {
			t.Fatalf("expected panic containing %q", want)
		}
		if got := fmt.Sprint(err); !strings.Contains(got, want) {
			t.Fatalf("panic = %q, want contains %q", got, want)
		}
	}()
	f()
}
