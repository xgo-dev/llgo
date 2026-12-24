package goir_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/internal/goir"
)

// TestBuildSSANestedLoopDeterminism verifies that Cytron Phi placement and
// incoming-edge operand population in nested loops produce identical
// FuncBodyHash and RawSummary.Digest across repeated builds (preventing
// non-deterministic OpConstZero ordering in b0 that would cause spurious L3
// cache misses in downstream packages like net/http, crypto/tls, crypto/x509).
func TestBuildSSANestedLoopDeterminism(t *testing.T) {
	const src = `package nested

func Validate(labels []string) bool {
	if len(labels) == 0 {
		return false
	}
	for _, l := range labels {
		n := len(l)
		if n == 0 {
			return false
		}
		for i, r := range l {
			if r == '-' && (i == 0 || i == n-1) {
				return false
			}
			if (r < '0' || r > '9') && (r < 'a' || r > 'z') && r != '-' {
				return false
			}
		}
	}
	return true
}
`
	base := buildFromSource(t, "example.com/nested", src, nil, directive.ScopeUser, nil, nil)
	wantHash := goir.FuncBodyHash(base.Func("example.com/nested.Validate"))
	wantDigest := base.Summary().Digest()
	if wantHash == ([32]byte{}) || wantDigest == ([32]byte{}) {
		t.Fatal("expected non-zero hashes")
	}
	for iter := range 20 {
		pkg := buildFromSource(t, "example.com/nested", src, nil, directive.ScopeUser, nil, nil)
		gotHash := goir.FuncBodyHash(pkg.Func("example.com/nested.Validate"))
		gotDigest := pkg.Summary().Digest()
		if gotHash != wantHash {
			t.Fatalf("iter %d: non-deterministic Validate FuncBodyHash: %x != %x", iter, gotHash, wantHash)
		}
		if gotDigest != wantDigest {
			t.Fatalf("iter %d: non-deterministic RawSummary.Digest: %x != %x", iter, gotDigest, wantDigest)
		}
	}
}

// TestMainNonBoxedClosuresKeepSummaryDigestStable verifies that unimportable
// non-boxed helpers/closures inside package main omit InlineCandidate so
// constant-only edits keep main's RawSummary.Digest and Stage 3 PlanKey stable,
// while boxed interface methods in main remain eligible for cross-package
// devirtualized inlining.
func TestMainNonBoxedClosuresKeepSummaryDigestStable(t *testing.T) {
	makeSrc := func(rev string) string {
		return `package main

type W interface {
	Write(int) int
}

type myW struct{}

func (myW) Write(x int) int { return x + 1 }

func use(w W) int { return w.Write(1) }

func main() {
	fn := func(x int) int { return x + ` + rev + ` }
	_ = fn(1)
	_ = use(myW{})
}
`
	}
	p1 := buildFromSource(t, "main", makeSrc("41"), nil, directive.ScopeUser, nil, nil)
	p2 := buildFromSource(t, "main", makeSrc("42"), nil, directive.ScopeUser, nil, nil)

	s1, s2 := p1.Summary(), p2.Summary()
	if f1, ok := s1.Func("main.main$func1"); !ok || f1.InlineCandidate {
		t.Fatalf("non-boxed main closure should not be cross-package InlineCandidate: ok=%v fs=%+v", ok, f1)
	}
	if wm, ok := s1.Func("(main.myW).Write"); !ok || !wm.InlineCandidate {
		t.Fatalf("boxed interface method in main should remain InlineCandidate: ok=%v fs=%+v", ok, wm)
	}
	if s1.Digest() != s2.Digest() {
		t.Fatalf("constant edit in main closure changed main RawSummary.Digest: %x != %x", s1.Digest(), s2.Digest())
	}
}
