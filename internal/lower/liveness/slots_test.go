package liveness

import (
	"testing"

	"github.com/xgo-dev/llgo/internal/ssa"
)

func TestLargeRootSetSkipsDenseColoring(t *testing.T) {
	need := make([]bool, ssa.DefaultMaxColorNodes+1)
	need[0], need[ssa.DefaultMaxColorNodes] = true, true
	slots, n, active := colorMultiRoots(len(need), need, []int32{0}, nil)
	if n != 2 || active != 2 || slots[0] != 0 || slots[1] != -1 || slots[ssa.DefaultMaxColorNodes] != 1 {
		t.Fatalf("unexpected sparse live assignments: slots=%d active=%d", n, active)
	}
}
