package dag_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/build"
)

// TestE2E_CoroNamedRecoverEdgeCases exercises end-to-end recovery edge cases
// across deep coroutine stacks under GOMAXPROCS=1, GOMAXPROCS=4, and GOGC=0:
//   - Large !CursorOK (>64B) named result recovering without and with defer suspend
//   - Non-captured stack-local named result alongside a suspending recovering defer
//     on both initial and resumed stacks
//   - 5+ named results (exercising rtRecoverWrapFrame overflow extra buffer)
//   - Re-panic inside a post-recover suspending defer caught by an outer frame
//   - Over-64KiB ([8192]int64 = 65536B) result recovering cleanly to all-zero
func TestE2E_CoroNamedRecoverEdgeCases(t *testing.T) {
	spec, be := requireNativeToolchain(t)
	drv := newTestDriver(t, be, filepath.Join(t.TempDir(), "cache"))
	modDir := t.TempDir()

	writeTestFile(t, modDir, "go.mod", "module example.com/coronamedrec\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", coroNamedRecoverE2ESrc)

	cfg := build.Config{
		Dir:        modDir,
		OutputPath: filepath.Join(t.TempDir(), "coro_named_rec_bin"),
		Target:     spec,
		OptLevel:   build.OptO2,
		GCProfile:  "precise",
		CoroMode:   "stackless",
	}
	res, err := drv.Build(context.Background(), cfg, ".")
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"GOMAXPROCS=1", []string{"GOMAXPROCS=1"}},
		{"GOMAXPROCS=4", []string{"GOMAXPROCS=4"}},
		{"GOMAXPROCS=4_GOGC=0", []string{"GOMAXPROCS=4", "GOGC=0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(res.OutputPath)
			cmd.Env = append(cmd.Environ(), tc.env...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\noutput:\n%s", tc.name, err, out)
			}
			got := strings.TrimSpace(string(out))
			if got != "coro-named-recover-ok" {
				t.Fatalf("%s unexpected output: %q", tc.name, got)
			}
		})
	}
}

const coroNamedRecoverE2ESrc = `package main

import (
	"fmt"
	"runtime"
)

type bigArr [10]int64      // 80B (>64B, !CursorOK)
type over64K [8192]int64  // 65536B (>65535, unencoded retSize)

//go:noinline
func largeNamedRecover(ch, deferCh chan int) (res int, b bigArr) {
	defer func() {
		if recover() != nil {
			res = 77
			if deferCh != nil {
				<-deferCh
			}
			b[0] = 11
			b[9] = 99
		}
	}()
	if ch != nil {
		<-ch
	}
	panic("large-named")
}

//go:noinline
func wrapLargeNamed(depth int, ch, deferCh chan int) (int, bigArr) {
	if depth > 0 {
		r, b := wrapLargeNamed(depth-1, ch, deferCh)
		return r + 1, b
	}
	return largeNamedRecover(ch, deferCh)
}

//go:noinline
func uncapturedAndCapturedNamed(ch, deferCh chan int) (captured int, uncaptured int) {
	defer func() {
		if recover() != nil {
			<-deferCh
			captured = 33
		}
	}()
	uncaptured = 88
	if ch != nil {
		<-ch
	}
	panic("uncaptured")
}

//go:noinline
func wrapUncaptured(depth int, ch, deferCh chan int) (int, int) {
	if depth > 0 {
		a, b := wrapUncaptured(depth-1, ch, deferCh)
		return a + 1, b + 1
	}
	return uncapturedAndCapturedNamed(ch, deferCh)
}

//go:noinline
func fiveNamedRecover(ch, deferCh chan int) (a, b, c, d, e int) {
	defer func() {
		if recover() != nil {
			a, b = 1, 2
			<-deferCh
			c, d, e = 3, 4, 5
		}
	}()
	if ch != nil {
		<-ch
	}
	panic("five")
}

//go:noinline
func repanicInSuspendingDefer(ch, deferCh chan int) (res int) {
	defer func() {
		if recover() != nil {
			<-deferCh
			panic("second-boom")
		}
	}()
	<-ch
	panic("first-boom")
}

//go:noinline
func catchRepanic(depth int, ch, deferCh chan int) (caught string) {
	if depth > 0 {
		return catchRepanic(depth-1, ch, deferCh)
	}
	defer func() {
		if r := recover(); r != nil {
			caught = fmt.Sprint(r)
		}
	}()
	_ = repanicInSuspendingDefer(ch, deferCh)
	return "none"
}

//go:noinline
func over64KRecover(ch chan int, shouldPanic bool) (out over64K) {
	defer func() {
		_ = recover()
	}()
	<-ch
	if shouldPanic {
		panic("over64k")
	}
	out[0] = 5
	out[8191] = 9
	return out
}

//go:noinline
func over64KLoop(ch chan int) int64 {
	var sum int64
	for round := 0; round < 2; round++ {
		v := over64KRecover(ch, round == 1)
		sum += v[0] + v[4096] + v[8191]
	}
	return sum
}

func main() {
	// 1. Large !CursorOK named result recovering on resumed deep stack (no defer suspend + with defer suspend).
	for _, withDeferCh := range []bool{false, true} {
		ch := make(chan int)
		var dch chan int
		if withDeferCh {
			dch = make(chan int)
		}
		done := make(chan int)
		go func() {
			r, b := wrapLargeNamed(10, ch, dch)
			if r != 87 || b[0] != 11 || b[5] != 0 || b[9] != 99 {
				panic(fmt.Sprintf("largeNamedRecover(defer=%v) got (%d,%d,%d,%d)", withDeferCh, r, b[0], b[5], b[9]))
			}
			done <- 1
		}()
		ch <- 1
		if withDeferCh {
			dch <- 1
		}
		<-done
	}

	// 2. Uncaptured stack-local named result + captured named result across suspending defer (initial & resumed).
	for _, resumed := range []bool{false, true} {
		var ch chan int
		if resumed {
			ch = make(chan int)
		}
		dch := make(chan int)
		done := make(chan int)
		go func() {
			a, b := wrapUncaptured(6, ch, dch)
			if a != 39 || b != 94 {
				panic(fmt.Sprintf("wrapUncaptured(resumed=%v) got (%d,%d) want (39,94)", resumed, a, b))
			}
			done <- 1
		}()
		if resumed {
			ch <- 1
		}
		dch <- 1
		<-done
	}

	// 3. 5 named results (overflows inline [4]rtNamedCopy into wrap.extra).
	{
		ch := make(chan int)
		dch := make(chan int)
		done := make(chan int)
		go func() {
			a, b, c, d, e := fiveNamedRecover(ch, dch)
			if a != 1 || b != 2 || c != 3 || d != 4 || e != 5 {
				panic(fmt.Sprintf("fiveNamedRecover got %d %d %d %d %d", a, b, c, d, e))
			}
			done <- 1
		}()
		ch <- 1
		dch <- 1
		<-done
	}

	// 4. Re-panic inside a post-recover suspending defer caught by outer frame.
	{
		ch := make(chan int)
		dch := make(chan int)
		done := make(chan string)
		go func() {
			done <- catchRepanic(4, ch, dch)
		}()
		ch <- 1
		dch <- 1
		if got := <-done; got != "second-boom" {
			panic(fmt.Sprintf("catchRepanic got %q want second-boom", got))
		}
	}

	// 5. Over-64KiB (65536B) result loop: iter 0 returns non-zero, iter 1 recovers cleanly to zero.
	{
		ch := make(chan int)
		done := make(chan int64)
		go func() {
			done <- over64KLoop(ch)
		}()
		ch <- 1
		ch <- 2
		if got := <-done; got != 14 {
			panic(fmt.Sprintf("over64KLoop got %d want 14", got))
		}
	}

	for i := 0; i < 64 && runtime.NumGoroutine() > 1; i++ {
		runtime.Gosched()
	}
	if n := runtime.NumGoroutine(); n != 1 {
		panic(fmt.Sprintf("leaked goroutines: %d", n))
	}
	fmt.Println("coro-named-recover-ok")
}
`
