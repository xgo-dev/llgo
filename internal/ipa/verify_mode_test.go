package ipa_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
	"github.com/xgo-dev/llgo/internal/ipa"
)

func TestAnalyzeCheckedProductionFastModeKeepsUserNoSplitDiagnostics(t *testing.T) {
	goir.SetVerifyModeForTest(-1)
	defer goir.SetVerifyModeForTest(0)

	// User-facing LLGO0176 (//go:nosplit transitively suspending) MUST still
	// fail even when internal compiler self-checks are gated off.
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
	if err == nil || !strings.Contains(err.Error(), "LLGO0176") {
		t.Fatalf("expected always-on LLGO0176 in fast mode, got err=%v", err)
	}

	// Internal runtime closed-world contract self-check (LLGO0177) is skipped
	// when internal verifiers are gated off, and enforced when PushVerify is active.
	rtSums := []*goir.RawSummary{
		{
			PkgPath: "runtime",
			Funcs: []goir.FuncSummary{
				{Sym: "runtime.unlistedInternalDecl", IsDecl: true},
			},
		},
	}
	if _, err := ipa.AnalyzeChecked(rtSums, ipa.PlanOptions{EntryID: "runtime"}); err != nil {
		t.Fatalf("fast mode AnalyzeChecked should skip internal runtime self-check, got: %v", err)
	}

	goir.PushVerify()
	defer goir.PopVerify()
	if _, err := ipa.AnalyzeChecked(rtSums, ipa.PlanOptions{EntryID: "runtime"}); err == nil || !strings.Contains(err.Error(), "LLGO0177") {
		t.Fatalf("PushVerify AnalyzeChecked must enforce LLGO0177, got err=%v", err)
	}
}
