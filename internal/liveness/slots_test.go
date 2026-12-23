package liveness

import "testing"

func TestLargeRootSetSkipsDenseColoring(t *testing.T) {
	need := make([]bool, maxColorRoots+1)
	need[0], need[maxColorRoots] = true, true
	slots, n := assignSlots(need, nil, nil)
	if n != 2 || slots[0] != 0 || slots[1] != -1 || slots[maxColorRoots] != 1 {
		t.Fatalf("unexpected sparse live assignments in %d slots", n)
	}
}
