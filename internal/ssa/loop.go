package ssa

// Loop describes one natural loop in the loop nesting forest
// (mirroring cmd/compile/internal/ssa/loopbce.go).
type Loop struct {
	Header    BlockID
	Preheader BlockID // NoBlock if multiple outside entries
	Latches   []BlockID
	Exits     []BlockID
	Blocks    []BlockID
	Parent    *Loop
	Depth     int
}

func (l *Loop) Contains(b BlockID) bool {
	for _, id := range l.Blocks {
		if id == b {
			return true
		}
	}
	return false
}

func (l *Loop) IsLatch(b BlockID) bool {
	for _, id := range l.Latches {
		if id == b {
			return true
		}
	}
	return false
}

func (l *Loop) IsExit(b BlockID) bool {
	for _, id := range l.Exits {
		if id == b {
			return true
		}
	}
	return false
}

// Loops computes the natural loop nesting forest using this dominator tree.
func (d *DomTree) Loops(f FuncView) []*Loop {
	panic("not implemented")
}
