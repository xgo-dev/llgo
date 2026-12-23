// Formal Verification (Group 8 - SwissMap Iteration Under Concurrent Body Mutation):
// Exhaustive reference model for Go 1.24+ SwissMap table & iterator (mirrors
// Marmot's verify/model/mapiter_test.go; pairs with verify/lean/SwissMap.lean):
//   - Power-of-2 group table (2 slots per group), triangular group probing
//     `(h + i*(i+1)/2) & mask`, control bytes (`ctrlEmpty`, `ctrlDeleted`, `h2`),
//     table growth/rehash when load exceeds threshold.
//   - Exhaustively tests EVERY starting group/slot offset and EVERY loop-body
//     mutation sequence of up to 3 operations (`delete`, `insert`, `update`, `clear`)
//     on small keys `{1, 2, 3, 4}`.
//
// Checked Go specification invariants for map iteration:
//  1. No key is yielded twice during a single iteration.
//  2. Every yielded (k, v) exists in the map at the moment it is yielded with its
//     current up-to-date value v.
//  3. Every key present in the map throughout the entire loop (never deleted or
//     cleared) is yielded at least once (hence exactly once).
//
// Negative mutant (Criterion #2):
//   - Mutant: iterator pre-advances to the next slot BEFORE the loop body executes
//     -> yields a deleted/cleared key after body removes it (catches Marmot's
//     pre-256065cb bug!).
package gc_test

import (
	"fmt"
	"maps"
	"testing"
)

const (
	smEmpty   uint8 = 0x80
	smDeleted uint8 = 0xFE
	groupSize       = 2
)

type smGroup struct {
	ctrl [groupSize]uint8
	keys [groupSize]int
	vals [groupSize]int
}

type smTable struct {
	groups     []smGroup // len is always a power of 2
	count      int
	growthLeft int
	version    int
}

func newSMTable(numGroups int) *smTable {
	t := &smTable{
		groups:     make([]smGroup, numGroups),
		growthLeft: numGroups*groupSize - 1, // triggers grow on heavy insert
	}
	for g := range t.groups {
		for s := range groupSize {
			t.groups[g].ctrl[s] = smEmpty
		}
	}
	return t
}

func smHash(k int) (h1 uint, h2 uint8) {
	// Deliberately allows hash collisions across small keys to stress triangular probing!
	h1 = uint(k / 2)
	h2 = uint8(k & 0x7F)
	return h1, h2
}

func (t *smTable) lookup(k int) (int, bool) {
	h1, h2 := smHash(k)
	mask := uint(len(t.groups) - 1)
	for i := uint(0); i < uint(len(t.groups)); i++ {
		g := (h1 + i*(i+1)/2) & mask
		grp := &t.groups[g]
		for s := range groupSize {
			if grp.ctrl[s] == h2 && grp.keys[s] == k {
				return grp.vals[s], true
			}
		}
		for s := range groupSize {
			if grp.ctrl[s] == smEmpty {
				return 0, false
			}
		}
	}
	return 0, false
}

func (t *smTable) assign(k, v int) {
	// First check update of existing key.
	h1, h2 := smHash(k)
	mask := uint(len(t.groups) - 1)
	firstDelG, firstDelS := -1, -1
	for i := uint(0); i < uint(len(t.groups)); i++ {
		g := int((h1 + i*(i+1)/2) & mask)
		grp := &t.groups[g]
		for s := range groupSize {
			if grp.ctrl[s] == h2 && grp.keys[s] == k {
				grp.vals[s] = v
				return
			}
			if grp.ctrl[s] == smDeleted && firstDelG < 0 {
				firstDelG, firstDelS = g, s
			}
		}
		for s := range groupSize {
			if grp.ctrl[s] == smEmpty {
				if firstDelG >= 0 {
					t.groups[firstDelG].ctrl[firstDelS] = h2
					t.groups[firstDelG].keys[firstDelS] = k
					t.groups[firstDelG].vals[firstDelS] = v
					t.count++
					return
				}
				if t.growthLeft == 0 {
					t.grow()
					t.assign(k, v)
					return
				}
				grp.ctrl[s] = h2
				grp.keys[s] = k
				grp.vals[s] = v
				t.count++
				t.growthLeft--
				return
			}
		}
	}
	t.grow()
	t.assign(k, v)
}

func (t *smTable) grow() {
	old := t.groups
	nt := newSMTable(len(old) * 2)
	nt.version = t.version + 1
	for g := range old {
		for s := range groupSize {
			if old[g].ctrl[s] < 0x80 {
				nt.assign(old[g].keys[s], old[g].vals[s])
			}
		}
	}
	*t = *nt
}

func (t *smTable) deleteKey(k int) {
	h1, h2 := smHash(k)
	mask := uint(len(t.groups) - 1)
	for i := uint(0); i < uint(len(t.groups)); i++ {
		g := (h1 + i*(i+1)/2) & mask
		grp := &t.groups[g]
		for s := range groupSize {
			if grp.ctrl[s] == h2 && grp.keys[s] == k {
				grp.ctrl[s] = smDeleted
				grp.keys[s] = 0
				grp.vals[s] = 0
				t.count--
				return
			}
		}
		for s := range groupSize {
			if grp.ctrl[s] == smEmpty {
				return
			}
		}
	}
}

func (t *smTable) clear() {
	for g := range t.groups {
		for s := range groupSize {
			t.groups[g].ctrl[s] = smEmpty
			t.groups[g].keys[s] = 0
			t.groups[g].vals[s] = 0
		}
	}
	t.count = 0
	t.growthLeft = len(t.groups)*groupSize - 1
	t.version++
}

type smIter struct {
	live         *smTable
	snapGroups   []smGroup // immutable snapshot of groups at iter init (models Go SwissMap table snapshot)
	snapVersion  int
	startOffset  int
	pos          int
	totalSlots   int
	curKey       int
	curVal       int
	hasCur       bool
	buggyPreStep bool // Mutant: advances to next key BEFORE body executes!
}

func newSMIter(t *smTable, startOffset int, buggyPreStep bool) *smIter {
	snap := make([]smGroup, len(t.groups))
	copy(snap, t.groups)
	it := &smIter{
		live:         t,
		snapGroups:   snap,
		snapVersion:  t.version,
		startOffset:  startOffset,
		totalSlots:   len(snap) * groupSize,
		buggyPreStep: buggyPreStep,
	}
	it.advance()
	return it
}

func (it *smIter) advance() {
	it.hasCur = false
	for it.pos < it.totalSlots {
		idx := (it.startOffset + it.pos) % it.totalSlots
		it.pos++
		g := idx / groupSize
		s := idx % groupSize
		if it.snapGroups[g].ctrl[s] >= 0x80 {
			continue
		}
		k := it.snapGroups[g].keys[s]
		// Always consult live table for current existence & updated value (handles delete, update, clear, grow!).
		v, ok := it.live.lookup(k)
		if !ok {
			continue
		}
		it.curKey = k
		it.curVal = v
		it.hasCur = true
		return
	}
}

type mapMutOpKind uint8

const (
	opNop mapMutOpKind = iota
	opDelete
	opInsert
	opUpdate
	opClear
)

type mapMutOp struct {
	kind mapMutOpKind
	key  int
	val  int
}

func applyMapOp(t *smTable, truth map[int]int, op mapMutOp) {
	switch op.kind {
	case opDelete:
		t.deleteKey(op.key)
		delete(truth, op.key)
	case opInsert, opUpdate:
		t.assign(op.key, op.val)
		truth[op.key] = op.val
	case opClear:
		t.clear()
		clear(truth)
	}
}

func runIterScenario(startOff int, ops []mapMutOp, buggyPreStep bool) error {
	tbl := newSMTable(2) // 2 groups * 2 slots = 4 slots; grows to 4 groups on inserts!
	truth := map[int]int{1: 10, 2: 20, 3: 30}
	for k, v := range truth {
		tbl.assign(k, v)
	}
	survivors := maps.Clone(truth) // keys present throughout the entire loop

	it := newSMIter(tbl, startOff, buggyPreStep)
	seen := make(map[int]bool)
	step := 0

	for it.hasCur {
		k, v := it.curKey, it.curVal

		// Invariant 1: No duplicate key yielded!
		if seen[k] {
			return fmt.Errorf("duplicate key %d yielded (startOff=%d, ops=%+v)", k, startOff, ops)
		}
		// Invariant 2: Yielded key MUST currently exist with its exact current value!
		tv, ok := truth[k]
		if !ok || tv != v {
			return fmt.Errorf("stale/deleted key (%d,%d) yielded when truth has (%d,%v) (startOff=%d, ops=%+v)",
				k, v, tv, ok, startOff, ops)
		}
		seen[k] = true

		if buggyPreStep {
			// BUG: pre-advances BEFORE executing body mutations!
			it.advance()
		}

		// Execute loop-body mutation at this iteration step.
		if step < len(ops) {
			op := ops[step]
			applyMapOp(tbl, truth, op)
			if op.kind == opDelete {
				delete(survivors, op.key)
			} else if op.kind == opClear {
				clear(survivors)
			}
			step++
		}

		if !buggyPreStep {
			// Reference: advance AFTER body mutations so deleted/cleared keys are NEVER yielded!
			it.advance()
		}
	}

	// Invariant 3: Every key present from start through end MUST have been yielded!
	for k := range survivors {
		if !seen[k] {
			return fmt.Errorf("surviving key %d was NOT yielded (startOff=%d, ops=%+v)", k, startOff, ops)
		}
	}
	return nil
}

// TestFormalModelGroup8_SwissMapIterUnderMutation exhaustively validates Go 1.24+
// SwissMap iteration across all start offsets and mutation sequences (delete, insert,
// update, clear, grow), and confirms the pre-body-advance mutant is caught.
func TestFormalModelGroup8_SwissMapIterUnderMutation(t *testing.T) {
	opPool := []mapMutOp{
		{opNop, 0, 0},
		{opDelete, 1, 0},
		{opDelete, 2, 0},
		{opDelete, 3, 0},
		{opInsert, 4, 40},
		{opUpdate, 2, 222},
		{opClear, 0, 0},
	}

	checked := 0
	for startOff := range 4 {
		for _, op0 := range opPool {
			for _, op1 := range opPool {
				for _, op2 := range opPool {
					ops := []mapMutOp{op0, op1, op2}
					if err := runIterScenario(startOff, ops, false); err != nil {
						t.Fatalf("SwissMap iter invariant failed: %v", err)
					}
					checked++
				}
			}
		}
	}
	t.Logf("Group 8 SwissMap MapIter model PASSED: %d exhaustive mutation scenarios, 0 violations", checked)

	// Negative mutant: pre-advancing iterator before body catches deleted/cleared yield!
	caught := false
	for startOff := range 4 {
		if err := runIterScenario(startOff, []mapMutOp{{opClear, 0, 0}}, true); err != nil {
			t.Logf("SwissMap MapIter mutant (advance before body) rejected cleanly: %v", err)
			caught = true
			break
		}
	}
	if !caught {
		t.Fatal("SwissMap MapIter mutant (advance before body) unexpectedly passed")
	}
}
