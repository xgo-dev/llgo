package ipa_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

func TestAnalyzeCheckedNoSplitTransitiveSuspend(t *testing.T) {
	t.Run("user_nosplit_transitive_call_rejected", func(t *testing.T) {
		const src = `package main

//go:noinline
func blockOnChan(ch chan int) int { return <-ch }

//go:noinline
func midHelper(ch chan int) int { return blockOnChan(ch) }

//go:nosplit
func badNoSplit(ch chan int) int { return midHelper(ch) }

func main() {
	ch := make(chan int, 1)
	_ = badNoSplit(ch)
}
`
		sum := buildAttrTestSummary(t, "main", src, directive.ScopeUser)
		_, err := ipa.AnalyzeChecked([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: "main"})
		if err == nil {
			t.Fatal("expected LLGO0176 error for //go:nosplit transitively calling blocking recv")
		}
		msg := err.Error()
		for _, want := range []string{"LLGO0176", "main.badNoSplit", "main.midHelper", "main.blockOnChan"} {
			if !strings.Contains(msg, want) {
				t.Errorf("expected diagnostic containing %q, got:\n%s", want, msg)
			}
		}
	})

	t.Run("user_nosplit_non_suspending_chain_allowed", func(t *testing.T) {
		const src = `package main

//go:noinline
func pureLeaf(x int) int { return x * 3 }

//go:nosplit
func goodNoSplit(x int) int { return pureLeaf(x) + 1 }

func main() {
	_ = goodNoSplit(7)
}
`
		sum := buildAttrTestSummary(t, "main", src, directive.ScopeUser)
		if _, err := ipa.AnalyzeChecked([]*goir.RawSummary{sum}, ipa.PlanOptions{EntryID: "main"}); err != nil {
			t.Fatalf("non-suspending //go:nosplit unexpectedly failed: %v", err)
		}
	})

	t.Run("runtime_uncontracted_nosplit_transitive_suspend_rejected", func(t *testing.T) {
		// runtime.tlsPtr is registered as SuspendNone (not allowed to suspend
		// under //go:nosplit); calling runtime.rtPublishLeafFrame transitively
		// MUST trigger LLGO0176.
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{},
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.rtPublishLeafFrame", IsRoot: true, IsNoSplit: true, LocalSuspend: true},
				{Sym: "runtime.tlsPtr", IsRoot: true, IsNoSplit: true, DirectCalls: []string{"runtime.rtPublishLeafFrame"}},
			},
		}
		_, err := ipa.AnalyzeChecked([]*goir.RawSummary{rtSum}, ipa.PlanOptions{EntryID: "runtime"})
		if err == nil {
			t.Fatal("expected LLGO0176 for non-contracted //go:nosplit runtime function suspending")
		}
		if !strings.Contains(err.Error(), "LLGO0176") || !strings.Contains(err.Error(), "runtime.tlsPtr") {
			t.Fatalf("expected LLGO0176 naming runtime.tlsPtr, got: %v", err)
		}
	})

	t.Run("runtime_audited_nosplit_wrapper_allowed", func(t *testing.T) {
		// time.Sleep is contracted as SuspendNoSplitWrapper in internal/rtcontract.
		rtSum := &goir.RawSummary{
			PkgPath: "runtime",
			Reach:   &goir.ReachSummary{},
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.rtPublishLeafFrame", IsRoot: true, IsNoSplit: true, LocalSuspend: true},
				{Sym: "runtime.rtSleepNs", IsRoot: true, IsNoSplit: true, LocalSuspend: true, DirectCalls: []string{"runtime.rtPublishLeafFrame"}},
				{Sym: "time.Sleep", IsRoot: true, IsNoSplit: true, DirectCalls: []string{"runtime.rtSleepNs"}},
			},
		}
		if _, err := ipa.AnalyzeChecked([]*goir.RawSummary{rtSum}, ipa.PlanOptions{EntryID: "runtime"}); err != nil {
			t.Fatalf("audited runtime //go:nosplit wrapper failed AnalyzeChecked: %v", err)
		}
	})
}
