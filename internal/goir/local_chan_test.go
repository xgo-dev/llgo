package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

func chanOpNonBlockStatus(t *testing.T, pkg *goir.Package, sym string) (sends, nonBlockSends, recvs, nonBlockRecvs int) {
	t.Helper()
	fn := pkg.Func(sym)
	if !fn.Valid() {
		t.Fatalf("missing function %s", sym)
	}
	for bi := range fn.NumBlocks() {
		blk := fn.BlockAt(bi)
		for vi := range blk.NumValues() {
			v := fn.Value(blk.ValueID(vi))
			switch v.Op() {
			case goir.OpChanSend:
				sends++
				if v.HasFlag(goir.FlagNonBlock) {
					nonBlockSends++
				}
			case goir.OpChanRecv:
				recvs++
				if v.HasFlag(goir.FlagNonBlock) {
					nonBlockRecvs++
				}
			}
		}
	}
	return sends, nonBlockSends, recvs, nonBlockRecvs
}

func TestLocalNonBlockBufferedChanPrecisionAndSoundness(t *testing.T) {
	const src = `package localchan

var globalChan chan int

func helper(ch chan int) {
	ch <- 1
}

// Positive cases: strictly local buffered channels provably never blocking.

func SingleRoundTrip(n int) int {
	c := make(chan int, 1)
	c <- n
	return <-c
}

func MultiSlotRoundTrip(a, b, d int) int {
	c := make(chan int, 3)
	c <- a
	c <- b
	c <- d
	return <-c + <-c + <-c
}

func DirectionalAliases(n int) int {
	c := make(chan int, 1)
	var s chan<- int = c
	var r <-chan int = c
	s <- n
	return <-r
}

func BothBranchesSend(cond bool, a, b int) int {
	c := make(chan int, 1)
	if cond {
		c <- a
	} else {
		c <- b
	}
	return <-c
}

func ConditionalSendWithSlack(cond bool) int {
	c := make(chan int, 2)
	if cond {
		c <- 1
	}
	c <- 2
	return <-c
}

func BalancedLoop(n int) int {
	c := make(chan int, 1)
	sum := 0
	for i := 0; i < n; i++ {
		c <- i
		sum += <-c
	}
	return sum
}

func AllocInsideLoop(n int) int {
	sum := 0
	for i := 0; i < n; i++ {
		c := make(chan int, 1)
		c <- i
		sum += <-c
	}
	return sum
}

func ClosedChanRecv() int {
	c := make(chan int, 1)
	close(c)
	return <-c
}

func ClosedChanRange() int {
	c := make(chan int, 2)
	c <- 10
	c <- 20
	close(c)
	sum := 0
	for v := range c {
		sum += v
	}
	return sum
}

// Negative cases: MUST remain blocking (zero false negatives).

func UnbufferedSendRecv(n int) int {
	c := make(chan int)
	c <- n
	return <-c
}

func ZeroCapSendRecv(n int) int {
	c := make(chan int, 0)
	c <- n
	return <-c
}

func DynamicCapSendRecv(capN, n int) int {
	c := make(chan int, capN)
	c <- n
	return <-c
}

func OverflowSend() int {
	c := make(chan int, 1)
	c <- 1
	c <- 2
	return <-c
}

func EmptyRecv() int {
	c := make(chan int, 1)
	return <-c
}

func ExtraRecv() int {
	c := make(chan int, 1)
	c <- 1
	a := <-c
	b := <-c
	return a + b
}

func ConditionalSendThenRecv(cond bool) int {
	c := make(chan int, 1)
	if cond {
		c <- 1
	}
	return <-c
}

func UnbalancedSendLoop(n int) {
	c := make(chan int, 1)
	for i := 0; i < n; i++ {
		c <- i
	}
}

func HugeCapUnbalancedSendLoop(n int) {
	c := make(chan int, 1000000)
	for i := 0; i < n; i++ {
		c <- i
	}
}

func UnclosedRange() int {
	c := make(chan int, 2)
	c <- 1
	c <- 2
	sum := 0
	for v := range c {
		sum += v
	}
	return sum
}

func EscapesToGoroutine(n int) int {
	c := make(chan int, 1)
	go func() {
		c <- n
	}()
	return <-c
}

func EscapesToCall(n int) int {
	c := make(chan int, 1)
	helper(c)
	return <-c
}

func EscapesToGlobal(n int) int {
	c := make(chan int, 1)
	globalChan = c
	c <- n
	return <-c
}

func EscapesByReturn(n int) chan int {
	c := make(chan int, 1)
	c <- n
	return c
}

func EscapesBySelfSend() int {
	type selfCh chan any
	c := make(selfCh, 1)
	c <- c
	_ = <-c
	return 1
}

func EscapesToSelect(n int) int {
	c := make(chan int, 1)
	c <- n
	select {
	case v := <-c:
		return v
	}
}

func ConditionalCloseBeforeSend(cond bool) {
	c := make(chan int, 1)
	if cond {
		close(c)
	}
	c <- 1
}
`

	pkg, err := buildGoIRChecked(t, "example.com/localchan", src, directive.ScopeUser, "darwin", "arm64")
	if err != nil {
		t.Fatalf("buildGoIRChecked: %v", err)
	}
	raw := pkg.Summary()
	sumBySym := make(map[string]goir.FuncSummary, len(raw.Funcs))
	for _, fs := range raw.Funcs {
		sumBySym[fs.Sym] = fs
	}

	positiveCases := []struct {
		name      string
		wantSends int
		wantRecvs int
	}{
		{"SingleRoundTrip", 1, 1},
		{"MultiSlotRoundTrip", 3, 3},
		{"DirectionalAliases", 1, 1},
		{"BothBranchesSend", 2, 1},
		{"ConditionalSendWithSlack", 2, 1},
		{"BalancedLoop", 1, 1},
		{"AllocInsideLoop", 1, 1},
		{"ClosedChanRecv", 0, 1},
		{"ClosedChanRange", 2, 1},
	}
	for _, tc := range positiveCases {
		sym := "example.com/localchan." + tc.name
		sends, nbSends, recvs, nbRecvs := chanOpNonBlockStatus(t, pkg, sym)
		if sends != tc.wantSends || nbSends != tc.wantSends || recvs != tc.wantRecvs || nbRecvs != tc.wantRecvs {
			t.Errorf("%s: sends=%d (nb=%d) recvs=%d (nb=%d), want all non-blocking (%d, %d)",
				tc.name, sends, nbSends, recvs, nbRecvs, tc.wantSends, tc.wantRecvs)
		}
		if fs := sumBySym[sym]; fs.LocalSuspend {
			t.Errorf("%s: LocalSuspend = true, want false", tc.name)
		}
	}

	negativeCases := []string{
		"UnbufferedSendRecv",
		"ZeroCapSendRecv",
		"DynamicCapSendRecv",
		"OverflowSend",
		"EmptyRecv",
		"ExtraRecv",
		"ConditionalSendThenRecv",
		"UnbalancedSendLoop",
		"HugeCapUnbalancedSendLoop",
		"UnclosedRange",
		"EscapesToGoroutine",
		"EscapesToCall",
		"EscapesToGlobal",
		"EscapesByReturn",
		"EscapesBySelfSend",
		"EscapesToSelect",
		"ConditionalCloseBeforeSend",
	}
	for _, name := range negativeCases {
		sym := "example.com/localchan." + name
		if fs := sumBySym[sym]; !fs.LocalSuspend {
			t.Errorf("%s: LocalSuspend = false, want true (soundness violation!)", name)
		}
	}
}
