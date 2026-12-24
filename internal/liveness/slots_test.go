package liveness

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestLargeRootSetSkipsDenseColoring(t *testing.T) {
	need := make([]bool, ssa.DefaultMaxColorNodes+1)
	need[0], need[ssa.DefaultMaxColorNodes] = true, true
	slots, n := assignSlots(need, nil, nil)
	if n != 2 || slots[0] != 0 || slots[1] != -1 || slots[ssa.DefaultMaxColorNodes] != 1 {
		t.Fatalf("unexpected sparse live assignments in %d slots", n)
	}
}
