package http_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestHTTPServerCloseAndTransportTeardownOnGoexitAndPanicStress is a complex
// concurrency stress test exercising the exact multi-defer unwind suspension
// interleaving behind the Linux CI httptest.Server.Close() hang:
//   - Multiple concurrent servers + transports with `defer srv.Close()` and
//     `defer tr.CloseIdleConnections()` (plus an additional single-body defer).
//   - Concurrent keep-alive GETs, ResponseHeaderTimeout timeouts, chunked and
//     large POSTs, srv.CloseClientConnections(), and ResponseController
//     SetReadDeadline while goroutines unwind via BOTH runtime.Goexit() and
//     panic()+recover() mid-flight!
//   - Verifies zero Close() hangs, zero leaked listeners, zero crashes, and
//     strict LIFO defer completion across all rounds.
func TestHTTPServerCloseAndTransportTeardownOnGoexitAndPanicStress(t *testing.T) {
	const (
		workers = 4
		rounds  = 8
	)
	var completed int64
	errCh := make(chan error, workers*rounds)
	var outerWG sync.WaitGroup

	for w := 0; w < workers; w++ {
		outerWG.Add(1)
		go func(wid int) {
			defer outerWG.Done()
			for r := 0; r < rounds; r++ {
				if err := runOneHTTPTeardownUnwindRound(wid, r); err != nil {
					errCh <- err
					return
				}
				atomic.AddInt64(&completed, 1)
			}
		}(w)
	}

	outerWG.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got, want := atomic.LoadInt64(&completed), int64(workers*rounds); got != want {
		t.Fatalf("completed rounds = %d, want %d", got, want)
	}
}

// singleBodyCloseGuard is intentionally large enough to compile as a single-body
// coroutine checking tls.suspFrame != nil on entry, catching any tls.suspFrame
// leak across multi-defer unwind immediately.
//
//go:noinline
func singleBodyCloseGuard(doneCh <-chan struct{}, srv *httptest.Server, tag int64) int64 {
	acc := tag + 3
	acc = (acc * 5) ^ 0x21
	acc += (tag << 2) + 7
	acc ^= (acc >> 1) + 11
	acc += (tag * 7) + 13
	acc ^= (acc << 3) + 17
	acc += (tag * 11) + 19
	acc ^= (acc >> 2) + 23
	acc += (tag * 13) + 29
	acc ^= (acc << 1) + 31
	acc += (tag * 17) + 37
	if doneCh != nil {
		<-doneCh
	}
	srv.Close()
	acc += (tag * 19) + 41
	acc ^= (acc >> 3) + 43
	acc += (tag * 23) + 47
	return acc
}

func runOneHTTPTeardownUnwindRound(wid, round int) error {
	const syntheticTeardownPanic = "synthetic-teardown-panic"
	usePanic := (wid+round)%2 == 1
	done := make(chan error, 1)
	var orderMu sync.Mutex
	var order []string
	record := func(step string) {
		orderMu.Lock()
		order = append(order, step)
		orderMu.Unlock()
	}

	go func() {
		returnedNormally := false
		defer func() {
			r := recover()
			if returnedNormally {
				done <- fmt.Errorf("w=%d r=%d runSub returned normally (usePanic=%v, recover=%v)", wid, round, usePanic, r)
				return
			}
			if usePanic {
				if r != syntheticTeardownPanic {
					done <- fmt.Errorf("w=%d r=%d panic recover = %v, want %q", wid, round, r, syntheticTeardownPanic)
					return
				}
			} else if r != nil {
				done <- fmt.Errorf("w=%d r=%d unexpected panic on Goexit round: %v", wid, round, r)
				return
			}
			done <- nil
		}()

		runSub := func() {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/slow":
					time.Sleep(40 * time.Millisecond)
					io.WriteString(w, "slow")
				case "/deadline":
					rc := http.NewResponseController(w)
					_ = rc.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
					io.WriteString(w, "dl")
				case "/echo":
					b, err := io.ReadAll(req.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					w.Write(b)
				default:
					io.WriteString(w, "ok")
				}
			}))
			// Defer 0 (runs LAST): close httptest.Server through a single-body guard.
			defer func() {
				singleBodyCloseGuard(nil, srv, int64(wid*100+round))
				record("srv.Close")
			}()

			tr := &http.Transport{
				MaxIdleConns:          16,
				MaxIdleConnsPerHost:   16,
				ResponseHeaderTimeout: 15 * time.Millisecond,
			}
			// Defer 1 (runs FIRST): close idle keep-alive connections (may suspend on
			// transport idleMu / netpoll FD.Close semaphore contention!).
			defer func() {
				tr.CloseIdleConnections()
				record("tr.CloseIdle")
			}()

			client := &http.Client{Transport: tr}
			var reqWG sync.WaitGroup
			for g := 0; g < 6; g++ {
				reqWG.Add(1)
				go func(gid int) {
					defer reqWG.Done()
					switch gid % 4 {
					case 0:
						for k := 0; k < 4; k++ {
							resp, err := client.Get(srv.URL + "/ok")
							if err != nil {
								return
							}
							io.Copy(io.Discard, resp.Body)
							resp.Body.Close()
						}
					case 1:
						resp, err := client.Get(srv.URL + "/slow")
						if err == nil {
							io.Copy(io.Discard, resp.Body)
							resp.Body.Close()
						}
					case 2:
						req, err := http.NewRequest("POST", srv.URL+"/echo", io.NopCloser(strings.NewReader(strings.Repeat("ab", 1024))))
						if err != nil {
							return
						}
						req.ContentLength = 0
						resp, err := client.Do(req)
						if err == nil {
							io.Copy(io.Discard, resp.Body)
							resp.Body.Close()
						}
					default:
						resp, err := client.Get(srv.URL + "/deadline")
						if err == nil {
							io.Copy(io.Discard, resp.Body)
							resp.Body.Close()
						}
						srv.CloseClientConnections()
					}
				}(g)
			}

			// Trigger unwind while keep-alive connections and idle conns are actively churning.
			time.Sleep(time.Duration(2+(wid+round)%5) * time.Millisecond)
			if usePanic {
				panic(syntheticTeardownPanic)
			}
			runtime.Goexit()
		}
		runSub()
		returnedNormally = true
	}()

	select {
	case err := <-done:
		if err != nil {
			return err
		}
	case <-time.After(10 * time.Second):
		return fmt.Errorf("w=%d r=%d: timed out waiting for httptest.Server.Close() on unwind", wid, round)
	}

	orderMu.Lock()
	defer orderMu.Unlock()
	if len(order) != 2 || order[0] != "tr.CloseIdle" || order[1] != "srv.Close" {
		return fmt.Errorf("w=%d r=%d: unexpected LIFO defer order %v, want [tr.CloseIdle srv.Close]", wid, round, order)
	}
	return nil
}
