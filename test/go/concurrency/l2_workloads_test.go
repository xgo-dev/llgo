package concurrency_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type pipeInput struct {
	id      int
	payload uint64
	sig     uint64
}

type pipeOutput struct {
	id       int
	computed uint64
	sig      uint64
}

func mixPipeValue(id int, payload uint64) uint64 {
	x := payload ^ (uint64(id) * 0x9e3779b97f4a7c15)
	x ^= x >> 13
	x *= 0x2545f4914f6cdd1d
	return x ^ (x >> 11)
}

func runL2PipelineNormal(t *testing.T, bufCap int) {
	t.Helper()
	totalItems := stressScale(1200, 300, 6000)
	workers := stressScale(6, 4, 12)

	inCh := make(chan pipeInput, bufCap)
	midCh := make(chan pipeOutput, bufCap)

	var wantSum, wantXOR uint64
	for i := 0; i < totalItems; i++ {
		payload := uint64(i)*131 + 17
		c := mixPipeValue(i, payload)
		wantSum += c
		wantXOR ^= c
	}

	var prodWG, xformWG, aggWG sync.WaitGroup
	var firstErr atomic.Pointer[string]

	prodWG.Add(1)
	go func() {
		defer prodWG.Done()
		defer close(inCh)
		for i := 0; i < totalItems; i++ {
			p := uint64(i)*131 + 17
			inCh <- pipeInput{id: i, payload: p, sig: p ^ 0x55aa55aa}
		}
	}()

	for w := 0; w < workers; w++ {
		xformWG.Add(1)
		go func() {
			defer xformWG.Done()
			for item := range inCh {
				if item.sig != (item.payload ^ 0x55aa55aa) {
					recordFirstErr(&firstErr, "corrupted pipeInput id=%d", item.id)
					return
				}
				c := mixPipeValue(item.id, item.payload)
				midCh <- pipeOutput{id: item.id, computed: c, sig: c ^ uint64(item.id)}
			}
		}()
	}

	go func() {
		xformWG.Wait()
		close(midCh)
	}()

	var gotCount int
	var gotSum, gotXOR uint64
	aggWG.Add(1)
	go func() {
		defer aggWG.Done()
		seen := make([]bool, totalItems)
		for out := range midCh {
			if out.id < 0 || out.id >= totalItems {
				recordFirstErr(&firstErr, "out-of-range id=%d", out.id)
				return
			}
			if out.sig != (out.computed ^ uint64(out.id)) {
				recordFirstErr(&firstErr, "corrupted pipeOutput id=%d", out.id)
				return
			}
			if seen[out.id] {
				recordFirstErr(&firstErr, "duplicate item id=%d", out.id)
				return
			}
			seen[out.id] = true
			gotCount++
			gotSum += out.computed
			gotXOR ^= out.computed
		}
	}()

	waitWGTimeout(t, &prodWG, deadlineScale(5*time.Second), "L2_pipe_prod", nil)
	waitWGTimeout(t, &aggWG, deadlineScale(5*time.Second), "L2_pipe_agg", nil)
	checkFirstErr(t, &firstErr)

	if gotCount != totalItems || gotSum != wantSum || gotXOR != wantXOR {
		t.Fatalf("pipeline conservation mismatch (cap=%d): count=%d/%d sum=%x/%x xor=%x/%x",
			bufCap, gotCount, totalItems, gotSum, wantSum, gotXOR, wantXOR)
	}
}

// TestL2_FanOutFanInPipelineCancellation exercises a bounded 3-tier worker
// pool (producer -> transform workers -> aggregator) under normal completion
// (zero loss, zero duplicate, exact checksum) and repeated mid-flight
// cancellation (zero goroutine leak). Respects active GOMAXPROCS (-cpu=1,4).
func TestL2_FanOutFanInPipelineCancellation(t *testing.T) {
	// Run parallel independent normal-completion pipelines inside a wrapper so
	// they actively collide on scheduler/mcache/GC before the sequential
	// zero-leak check snapshots runtime.NumGoroutine().
	t.Run("normal_completion", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			bufCap int
		}{
			{name: "bounded_16", bufCap: 16},
			{name: "unbuffered", bufCap: 0},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				runL2PipelineNormal(t, tc.bufCap)
			})
		}
	})

	t.Run("midflight_cancellation_zero_leak", func(t *testing.T) {
		baseG := waitGoroutineCountConverge(500*time.Millisecond, runtime.NumGoroutine())
		rounds := stressScale(6, 3, 20)
		workers := stressScale(6, 4, 10)
		cutoff := stressScale(40, 16, 150)

		for r := 0; r < rounds; r++ {
			var (
				ctx    context.Context
				cancel context.CancelFunc
			)
			if r%2 == 0 {
				ctx, cancel = context.WithCancel(context.Background())
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), deadlineScale(5*time.Second))
			}

			inCh := make(chan pipeInput, 4)
			midCh := make(chan pipeOutput, 4)
			var allWG, xformWG sync.WaitGroup
			var observed atomic.Int64
			cutoffHit := make(chan struct{})
			var hitOnce sync.Once

			// Producer emits continuously until context cancellation.
			allWG.Add(1)
			go func() {
				defer allWG.Done()
				defer close(inCh)
				for i := 0; ; i++ {
					item := pipeInput{id: i, payload: uint64(i)*73 + 9}
					select {
					case <-ctx.Done():
						return
					case inCh <- item:
					}
				}
			}()

			// Transform workers respect cancellation on both recv and send.
			for w := 0; w < workers; w++ {
				allWG.Add(1)
				xformWG.Add(1)
				go func() {
					defer allWG.Done()
					defer xformWG.Done()
					for {
						select {
						case <-ctx.Done():
							return
						case item, ok := <-inCh:
							if !ok {
								return
							}
							out := pipeOutput{id: item.id, computed: mixPipeValue(item.id, item.payload)}
							select {
							case <-ctx.Done():
								return
							case midCh <- out:
							}
						}
					}
				}()
			}

			// Closer waits for transform workers to finish then closes midCh.
			allWG.Add(1)
			go func() {
				defer allWG.Done()
				xformWG.Wait()
				close(midCh)
			}()

			// Aggregator reads until midCh closes or ctx is done.
			allWG.Add(1)
			go func() {
				defer allWG.Done()
				for {
					select {
					case <-ctx.Done():
						return
					case _, ok := <-midCh:
						if !ok {
							return
						}
						if observed.Add(1) >= int64(cutoff) {
							hitOnce.Do(func() { close(cutoffHit) })
						}
					}
				}
			}()

			requireChanReady(t, cutoffHit, deadlineScale(5*time.Second), "L2_cancel_cutoff", func() string {
				return fmt.Sprintf("round=%d observed=%d cutoff=%d", r, observed.Load(), cutoff)
			})
			cancel()
			waitWGTimeout(t, &allWG, deadlineScale(5*time.Second), "L2_cancel_join", func() string {
				return fmt.Sprintf("round=%d observed=%d", r, observed.Load())
			})
		}

		afterG := waitGoroutineCountConverge(deadlineScale(2*time.Second), baseG+2)
		if afterG > baseG+2 {
			buf := make([]byte, 64<<10)
			n := runtime.Stack(buf, true)
			t.Fatalf("goroutine leak after pipeline cancellation: before=%d after=%d\n%s",
				baseG, afterG, string(buf[:n]))
		}
	})
}

type payloadOp interface {
	Apply(seed int, tag string) (int, string)
}

type opScale struct{ factor int }

func (o opScale) Apply(seed int, tag string) (int, string) {
	return seed*o.factor + len(tag), fmt.Sprintf("s:%s:%d", tag, seed*o.factor)
}

type opShift struct{ offset int }

func (o opShift) Apply(seed int, tag string) (int, string) {
	return seed + o.offset + len(tag), fmt.Sprintf("o:%s:%d", tag, seed+o.offset)
}

type opMix struct{ salt int }

func (o opMix) Apply(seed int, tag string) (int, string) {
	v := (seed ^ o.salt) + len(tag)
	return v, fmt.Sprintf("m:%s:%d", tag, v)
}

type jsonEnvelope struct {
	Worker int    `json:"worker"`
	Iter   int    `json:"iter"`
	Tag    string `json:"tag"`
	Score  int    `json:"score"`
	Values []int  `json:"values"`
}

func makeDynamicReducer() reflect.Value {
	fnType := reflect.TypeOf((func(int, string, []int) (int, string, error))(nil))
	return reflect.MakeFunc(fnType, func(args []reflect.Value) []reflect.Value {
		seed := int(args[0].Int())
		tag := args[1].String()
		nums := args[2].Interface().([]int)
		sum := seed
		for _, v := range nums {
			sum += v
		}
		var errVal error
		if seed < 0 {
			errVal = errors.New("negative seed")
		}
		outErr := reflect.Zero(reflect.TypeOf((*error)(nil)).Elem())
		if errVal != nil {
			outErr = reflect.ValueOf(&errVal).Elem()
		}
		return []reflect.Value{
			reflect.ValueOf(sum),
			reflect.ValueOf(fmt.Sprintf("%s#%d", tag, sum)),
			outErr,
		}
	})
}

// TestL2_ConcurrentReflectMakeFuncAndJSONUnderGC stresses reflect.MakeFunc,
// reflect.Value.Call, dynamic interface assertions, sync.Pool buffers, and
// encoding/json marshal/unmarshal concurrently across parallel subtests under GC.
func TestL2_ConcurrentReflectMakeFuncAndJSONUnderGC(t *testing.T) {
	t.Run("shared_and_local_makefunc", func(t *testing.T) {
		t.Parallel()
		runL2ReflectAndJSONUnderGC(t, 0)
	})
	t.Run("parallel_collision_group", func(t *testing.T) {
		t.Parallel()
		runL2ReflectAndJSONUnderGC(t, 100)
	})
}

func runL2ReflectAndJSONUnderGC(t *testing.T, idOffset int) {
	t.Helper()
	workers := stressScale(4, 2, 8)
	iters := stressScale(80, 24, 400)

	sharedFn := makeDynamicReducer()
	bufPool := sync.Pool{
		New: func() any { return bytes.NewBuffer(make([]byte, 0, 256)) },
	}
	ops := []any{opScale{factor: 3}, opShift{offset: 19}, opMix{salt: 0x5a}}

	var completed atomic.Int64
	var gcCycles atomic.Int64
	var firstErr atomic.Pointer[string]

	stopGC := make(chan struct{})
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		ticker := time.NewTicker(4 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopGC:
				return
			case <-ticker.C:
				runtime.GC()
				gcCycles.Add(1)
			}
		}
	}()

	var wg sync.WaitGroup
	start := make(chan struct{})
	for w := 0; w < workers; w++ {
		wg.Add(1)
		wid := idOffset + w
		go func() {
			defer wg.Done()
			<-start
			localFn := makeDynamicReducer()
			for i := 0; i < iters; i++ {
				nums := []int{wid + 1, i + 2, (wid ^ i) + 3}
				tag := fmt.Sprintf("w%d-i%d", wid, i)
				fn := sharedFn
				if i&1 == 1 {
					fn = localFn
				}
				res := fn.Call([]reflect.Value{
					reflect.ValueOf(i + 1),
					reflect.ValueOf(tag),
					reflect.ValueOf(nums),
				})
				wantSum := (i + 1) + nums[0] + nums[1] + nums[2]
				gotSum := int(res[0].Int())
				gotTag := res[1].String()
				if gotSum != wantSum || gotTag != fmt.Sprintf("%s#%d", tag, wantSum) || !res[2].IsNil() {
					recordFirstErr(&firstErr, "MakeFunc mismatch w=%d i=%d got=(%d,%q,%v) want=%d",
						wid, i, gotSum, gotTag, res[2].Interface(), wantSum)
					return
				}

				// Dynamic interface assertion and dispatch.
				cand := ops[(wid+i)%len(ops)]
				op, ok := cand.(payloadOp)
				if !ok {
					recordFirstErr(&firstErr, "interface assertion failed for %T", cand)
					return
				}
				score, label := op.Apply(gotSum, gotTag)

				// Pooled buffer + JSON round-trip.
				env := jsonEnvelope{
					Worker: wid,
					Iter:   i,
					Tag:    label,
					Score:  score,
					Values: nums,
				}
				raw, err := json.Marshal(env)
				if err != nil {
					recordFirstErr(&firstErr, "json.Marshal failed: %v", err)
					return
				}
				buf := bufPool.Get().(*bytes.Buffer)
				buf.Reset()
				buf.Write(raw)
				var decoded jsonEnvelope
				err = json.Unmarshal(buf.Bytes(), &decoded)
				buf.Reset()
				bufPool.Put(buf)
				if err != nil {
					recordFirstErr(&firstErr, "json.Unmarshal failed: %v", err)
					return
				}
				if decoded.Worker != env.Worker || decoded.Iter != env.Iter ||
					decoded.Tag != env.Tag || decoded.Score != env.Score ||
					len(decoded.Values) != len(env.Values) || decoded.Values[2] != env.Values[2] {
					recordFirstErr(&firstErr, "json round-trip mismatch: got=%+v want=%+v", decoded, env)
					return
				}
				completed.Add(1)
			}
		}()
	}

	close(start)
	waitWGTimeout(t, &wg, deadlineScale(10*time.Second), "L2_reflect_json_workers", func() string {
		return fmt.Sprintf("completed=%d/%d gcCycles=%d", completed.Load(), workers*iters, gcCycles.Load())
	})
	close(stopGC)
	requireChanReady(t, gcDone, deadlineScale(5*time.Second), "L2_reflect_json_gc_stop", nil)
	checkFirstErr(t, &firstErr)

	wantOps := int64(workers * iters)
	if completed.Load() != wantOps {
		t.Fatalf("completed ops=%d want=%d", completed.Load(), wantOps)
	}
}
