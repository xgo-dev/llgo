package syntax_test

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
)

type counterVal struct {
	n int
}

func (c counterVal) Add(d int) int { return c.n + d }
func (c *counterVal) Bump(d int) int {
	c.n += d
	return c.n
}

type jsonWire struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
	OK    bool   `json:"ok"`
}

func deferNamedReturnWithRecover() (res int, log []int) {
	defer func() {
		if r := recover(); r != nil {
			res += 100
			log = append(log, 99)
		}
	}()
	for i := 1; i <= 3; i++ {
		v := i * 10
		defer func(x int) {
			res += x
			log = append(log, x)
		}(v)
	}
	res = 5
	panic("trigger-recover")
}

func TestControlFlowDeferSelectGoroutinesAndMethodValues(t *testing.T) {
	t.Run("defer_lifo_loop_named_return_recover", func(t *testing.T) {
		res, log := deferNamedReturnWithRecover()
		// res = 5 + 30 + 20 + 10 + 100 = 165; LIFO log = [30 20 10 99].
		if res != 165 || !slices.Equal(log, []int{30, 20, 10, 99}) {
			t.Fatalf("deferNamedReturnWithRecover = (%d, %v), want (165, [30 20 10 99])", res, log)
		}
	})

	t.Run("select_blocking_and_default", func(t *testing.T) {
		ch := make(chan int, 1)
		var nilCh chan int
		defaultHit := false
		select {
		case <-nilCh:
			t.Fatal("nil chan selected")
		case <-ch:
			t.Fatal("empty chan selected")
		default:
			defaultHit = true
		}
		if !defaultHit {
			t.Fatal("expected select default branch")
		}

		done := make(chan int, 1)
		go func() { ch <- 77 }()
		select {
		case v := <-ch:
			done <- v
		case <-nilCh:
			t.Fatal("nil chan selected")
		}
		if got := <-done; got != 77 {
			t.Fatalf("blocking select got %d, want 77", got)
		}
	})

	t.Run("goroutines_and_waitgroup", func(t *testing.T) {
		const workers = 8
		var wg sync.WaitGroup
		var mu sync.Mutex
		total := 0
		wg.Add(workers)
		for i := 1; i <= workers; i++ {
			go func(n int) {
				defer wg.Done()
				mu.Lock()
				total += n
				mu.Unlock()
			}(i)
		}
		wg.Wait()
		if total != workers*(workers+1)/2 {
			t.Fatalf("goroutine total = %d, want %d", total, workers*(workers+1)/2)
		}
	})

	t.Run("goto_labeled_break_and_continue", func(t *testing.T) {
		sum := 0
	outer:
		for i := 0; i < 4; i++ {
			for j := 0; j < 4; j++ {
				if j == 1 {
					continue outer
				}
				if i == 3 {
					break outer
				}
				sum += i*10 + j
			}
		}
		if sum != 0+10+20 {
			t.Fatalf("labeled break/continue sum = %d, want 30", sum)
		}
		step := 0
		goto jumpTarget
	jumpTarget:
		step = 42
		if step != 42 {
			t.Fatalf("goto failed")
		}
	})

	t.Run("method_values_and_method_expressions", func(t *testing.T) {
		c := counterVal{n: 10}
		mv := c.Add
		c.n = 999 // value receiver captured at method-value evaluation time
		if got := mv(5); got != 15 {
			t.Fatalf("value method value = %d, want 15", got)
		}
		me := counterVal.Add
		if got := me(counterVal{n: 20}, 7); got != 27 {
			t.Fatalf("value method expr = %d, want 27", got)
		}
		cp := &counterVal{n: 100}
		pmv := cp.Bump
		pme := (*counterVal).Bump
		if a, b := pmv(5), pme(cp, 10); a != 105 || b != 115 || cp.n != 115 {
			t.Fatalf("ptr method value/expr = (%d,%d,%d), want (105,115,115)", a, b, cp.n)
		}
	})

	t.Run("stdlib_specialize_runtime_parity", func(t *testing.T) {
		sConst := fmt.Sprintf("k=%s n=%d ok=%t", "llgo", 42, true)
		if sConst != "k=llgo n=42 ok=true" {
			t.Fatalf("fmt const path = %q", sConst)
		}
		sDyn := fmt.Sprintf("%+v|%T", jsonWire{Name: "a", Count: 3, OK: true}, int32(0))
		if sDyn != "{Name:a Count:3 OK:true}|int32" {
			t.Fatalf("fmt dyn path = %q", sDyn)
		}

		var b [8]byte
		binary.LittleEndian.PutUint32(b[:4], 0x12345678)
		binary.BigEndian.PutUint32(b[4:], 0xdeadbeef)
		if binary.LittleEndian.Uint32(b[:4]) != 0x12345678 || binary.BigEndian.Uint32(b[4:]) != 0xdeadbeef {
			t.Fatalf("encoding/binary round-trip failed: %x", b)
		}

		in := jsonWire{Name: "wire", Count: 7, OK: true}
		raw, err := json.Marshal(in)
		if err != nil || string(raw) != `{"name":"wire","count":7,"ok":true}` {
			t.Fatalf("json.Marshal = (%q, %v)", string(raw), err)
		}
		var out jsonWire
		if err := json.Unmarshal(raw, &out); err != nil || out != in {
			t.Fatalf("json.Unmarshal = (%+v, %v)", out, err)
		}
	})
}
