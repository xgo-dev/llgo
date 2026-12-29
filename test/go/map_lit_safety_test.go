package gotest

import "testing"

type mapLitItem struct{ X int }

var mapLitShared map[int]int
var mapLitObserved, mapLitCalls int

//go:noinline
func mapLitObserve() { mapLitObserved = len(mapLitShared) }

//go:noinline
func mapLitEffect() int { mapLitCalls++; return 7 }

type mapLitFullIface interface {
	A() int
	Z() int
}
type mapLitSubIface interface{ Z() int }
type mapLitImpl int

func (mapLitImpl) A() int { return 11 }
func (mapLitImpl) Z() int { return 22 }
func mapLitBox(n mapLitImpl) mapLitFullIface {
	return n
}

type mapLitAnyItem struct{ V any }
type mapLitIfaceItem struct{ V mapLitSubIface }

func TestLargeMapLiteralLoweringSafety(t *testing.T) {
	t.Run("publication", func(t *testing.T) {
		mapLitShared = nil
		mapLitObserved = 0
		m := map[int]int{
			0: 0, 1: 1, 2: 2, 3: 3, 4: 4, 5: 5, 6: 6, 7: 7, 8: 8, 9: 9,
			10: 10, 11: 11, 12: 12, 13: 13, 14: 14, 15: 15, 16: 16, 17: 17, 18: 18, 19: 19,
			20: 20, 21: 21, 22: 22, 23: 23, 24: 24,
		}
		mapLitShared = m
		mapLitObserve()
		m[25] = 25
		if mapLitObserved != 25 || len(m) != 26 {
			t.Fatalf("early publication: observed=%d len=%d", mapLitObserved, len(m))
		}
	})

	t.Run("zeroSnapshot", func(t *testing.T) {
		m := make(map[int]mapLitItem)
		var v mapLitItem
		m[0] = v
		v.X = 99
		for i := 1; i <= 25; i++ {
			m[i] = mapLitItem{i}
		}
		if m[0].X != 0 {
			t.Fatalf("zeroSnapshot: m[0].X = %d, want 0", m[0].X)
		}
	})

	t.Run("initializedSnapshot", func(t *testing.T) {
		m := make(map[int]mapLitItem)
		var v mapLitItem
		v.X = 1
		m[0] = v
		v.X = 99
		for i := 1; i <= 25; i++ {
			m[i] = mapLitItem{i}
		}
		if m[0].X != 1 {
			t.Fatalf("initializedSnapshot: m[0].X = %d, want 1", m[0].X)
		}
	})

	t.Run("overwrittenEffect", func(t *testing.T) {
		mapLitCalls = 0
		m := make(map[int]mapLitItem)
		var v mapLitItem
		v.X = mapLitEffect()
		v.X = 99
		m[0] = v
		for i := 1; i <= 25; i++ {
			m[i] = mapLitItem{i}
		}
		if m[0].X != 99 || mapLitCalls != 1 {
			t.Fatalf("overwrittenEffect: m[0].X=%d calls=%d, want 99, 1", m[0].X, mapLitCalls)
		}
	})

	t.Run("interfaceConversions", func(t *testing.T) {
		a := map[int]mapLitAnyItem{
			0: {mapLitBox(0)}, 1: {mapLitBox(1)}, 2: {mapLitBox(2)}, 3: {mapLitBox(3)}, 4: {mapLitBox(4)},
			5: {mapLitBox(5)}, 6: {mapLitBox(6)}, 7: {mapLitBox(7)}, 8: {mapLitBox(8)}, 9: {mapLitBox(9)},
			10: {mapLitBox(10)}, 11: {mapLitBox(11)}, 12: {mapLitBox(12)}, 13: {mapLitBox(13)}, 14: {mapLitBox(14)},
			15: {mapLitBox(15)}, 16: {mapLitBox(16)}, 17: {mapLitBox(17)}, 18: {mapLitBox(18)}, 19: {mapLitBox(19)},
			20: {mapLitBox(20)}, 21: {mapLitBox(21)}, 22: {mapLitBox(22)}, 23: {mapLitBox(23)}, 24: {mapLitBox(24)},
			25: {mapLitBox(25)},
		}
		n, ok := a[3].V.(mapLitImpl)
		if !ok || n != 3 {
			t.Fatalf("empty interface conversion: n=%v ok=%v", n, ok)
		}
		b := map[int]mapLitIfaceItem{
			0: {mapLitBox(0)}, 1: {mapLitBox(1)}, 2: {mapLitBox(2)}, 3: {mapLitBox(3)}, 4: {mapLitBox(4)},
			5: {mapLitBox(5)}, 6: {mapLitBox(6)}, 7: {mapLitBox(7)}, 8: {mapLitBox(8)}, 9: {mapLitBox(9)},
			10: {mapLitBox(10)}, 11: {mapLitBox(11)}, 12: {mapLitBox(12)}, 13: {mapLitBox(13)}, 14: {mapLitBox(14)},
			15: {mapLitBox(15)}, 16: {mapLitBox(16)}, 17: {mapLitBox(17)}, 18: {mapLitBox(18)}, 19: {mapLitBox(19)},
			20: {mapLitBox(20)}, 21: {mapLitBox(21)}, 22: {mapLitBox(22)}, 23: {mapLitBox(23)}, 24: {mapLitBox(24)},
			25: {mapLitBox(25)},
		}
		if got := b[3].V.Z(); got != 22 {
			t.Fatalf("interface method ordering: b[3].V.Z() = %d, want 22", got)
		}
	})
}
