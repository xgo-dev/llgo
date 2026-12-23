/-
KeepSucc.lean — LLGo NewGen Formal Verification (Group 1: Stage Boundaries, IR Ownership & SSA)

Target package/rule:
  internal/goir/func.go: (*FuncBuilder).KeepSucc(blk, succIdx) and removeIncomingEdges.

Model & assumptions:
  A CFG target block `tgt` has a predecessor list `preds : List Pred` and a list of
  Phi nodes, each with operand list `args : List Val` synchronized by predecessor slot
  index (`args.length = preds.length`). When `KeepSucc(blk, succIdx)` folds a multi-edge
  branch (including duplicate-target edges such as `CondBr(c, join, join)` with distinct
  Phi inputs `[11, 22]`), it computes a boolean mask `drop : Nat -> Bool` marking every
  removed predecessor slot of `tgt` (`drop keepPredIdx = false`), and compacts BOTH
  `preds` and every `phi.args` with the exact same index-driven filter `filterNotDrop`.

Proved theorems:
  1. `filterNotDrop_length_eq`: Compaction preserves equal lengths between `preds` and `phi.args`.
  2. `filterNotDrop_preserves_kept`: Any surviving index `k` (`drop k = false`) moves to
     exact new index `newSlot drop k` and retains its exact original element (`xs[k]`).
  3. `keepSucc_phi_exact`: For ANY kept predecessor slot `k` (whether the surviving edge
     of `blk` or an unrelated predecessor block), `preds'[k'] = preds[k]` AND
     `phiArgs'[k'] = phiArgs[k]` at the exact same shifted index `k' = newSlot drop k`.
  4. `keepSucc_wrong_index_counterexample`: Selecting index 0 instead of `succIdx = 1`
     on duplicate-target `CondBr(false, join, join)` with Phi `[11, 22]` yields `11 != 22`.

Tie to code:
  Cross-checked against real `internal/goir` via `internal/goir/verify_formal_test.go`
  and `internal/goir/goir_external_test.go:TestKeepSuccBranchFoldingPreservesExactPhiInput`.
-/

namespace LLGoNewGen.KeepSucc

/-- Index-aware list compaction keeping every element at original index `i` with `drop i = false`. -/
def filterNotDropAux {α : Type} (drop : Nat → Bool) : Nat → List α → List α
  | _, [] => []
  | i, x :: xs =>
      if drop i then
        filterNotDropAux drop (i + 1) xs
      else
        x :: filterNotDropAux drop (i + 1) xs

def filterNotDrop {α : Type} (drop : Nat → Bool) (xs : List α) : List α :=
  filterNotDropAux drop 0 xs

/-- Count of kept indices in `[start, start + offset)`. -/
def countKeptFrom (drop : Nat → Bool) (start : Nat) : Nat → Nat
  | 0 => 0
  | n + 1 =>
      (if drop start then 0 else 1) + countKeptFrom drop (start + 1) n

/-- Shifted slot index of original slot `k` after `filterNotDrop drop`. -/
def newSlot (drop : Nat → Bool) (k : Nat) : Nat :=
  countKeptFrom drop 0 k

theorem filterNotDropAux_length_eq {α β : Type} (drop : Nat → Bool) :
    ∀ (start : Nat) (xs : List α) (ys : List β),
      xs.length = ys.length →
      (filterNotDropAux drop start xs).length = (filterNotDropAux drop start ys).length
  | _, [], [], _ => rfl
  | start, _ :: xs, _ :: ys, h => by
      have hlen : xs.length = ys.length := Nat.succ.inj h
      dsimp only [filterNotDropAux]
      cases drop start with
      | true =>
          simp only [ite_true]
          exact filterNotDropAux_length_eq drop (start + 1) xs ys hlen
      | false =>
          simp only [Bool.false_eq_true, ite_false, List.length_cons]
          exact congrArg Nat.succ (filterNotDropAux_length_eq drop (start + 1) xs ys hlen)

/-- Compaction preserves synchronization between `preds` and any `phi.args`. -/
theorem filterNotDrop_length_eq {α β : Type} (drop : Nat → Bool)
    (preds : List α) (phiArgs : List β) (h : preds.length = phiArgs.length) :
    (filterNotDrop drop preds).length = (filterNotDrop drop phiArgs).length :=
  filterNotDropAux_length_eq drop 0 preds phiArgs h

theorem filterNotDropAux_getElem? {α : Type} (drop : Nat → Bool) :
    ∀ (start offset : Nat) (xs : List α),
      drop (start + offset) = false →
      (filterNotDropAux drop start xs)[countKeptFrom drop start offset]? = xs[offset]?
  | _, _, [], _ => by
      simp [filterNotDropAux]
  | start, 0, x :: xs, hkeep => by
      have h0 : drop start = false := by simpa using hkeep
      simp [filterNotDropAux, countKeptFrom, h0]
  | start, offset + 1, x :: xs, hkeep => by
      have hnext : drop ((start + 1) + offset) = false := by
        have heq : (start + 1) + offset = start + (offset + 1) := by omega
        rw [heq]
        exact hkeep
      dsimp only [filterNotDropAux, countKeptFrom]
      cases hdrop : drop start with
      | true =>
          simp only [ite_true, Nat.zero_add, List.getElem?_cons_succ]
          exact filterNotDropAux_getElem? drop (start + 1) offset xs hnext
      | false =>
          simp only [Bool.false_eq_true, ite_false]
          have hidx : 1 + countKeptFrom drop (start + 1) offset =
              countKeptFrom drop (start + 1) offset + 1 := by omega
          rw [hidx]
          simp only [List.getElem?_cons_succ]
          exact filterNotDropAux_getElem? drop (start + 1) offset xs hnext

/-- Every kept element at original index `k` lands at `newSlot drop k` unchanged. -/
theorem filterNotDrop_preserves_kept {α : Type} (drop : Nat → Bool) (xs : List α) (k : Nat)
    (hkeep : drop k = false) :
    (filterNotDrop drop xs)[newSlot drop k]? = xs[k]? := by
  have h0 : drop (0 + k) = false := by simpa using hkeep
  simpa [filterNotDrop, newSlot] using filterNotDropAux_getElem? drop 0 k xs h0

/-- Core KeepSucc theorem: compacting both `preds` and `phiArgs` with the same
    removed-slot mask preserves exact predecessor-to-Phi-operand correspondence
    for EVERY surviving incoming edge (including duplicate-target edges). -/
theorem keepSucc_phi_exact {Pred Val : Type}
    (drop : Nat → Bool)
    (preds : List Pred)
    (phiArgs : List Val)
    (hsync : preds.length = phiArgs.length)
    (k : Nat)
    (hkeep : drop k = false) :
    (filterNotDrop drop preds).length = (filterNotDrop drop phiArgs).length ∧
    (filterNotDrop drop preds)[newSlot drop k]? = preds[k]? ∧
    (filterNotDrop drop phiArgs)[newSlot drop k]? = phiArgs[k]? :=
  ⟨filterNotDrop_length_eq drop preds phiArgs hsync,
   filterNotDrop_preserves_kept drop preds k hkeep,
   filterNotDrop_preserves_kept drop phiArgs k hkeep⟩

/-- Negative counterexample: on `CondBr(false, join, join)` with Phi inputs `[11, 22]`,
    keeping edge 1 (`drop i := i != 1`) preserves `22`, whereas the buggy heuristic
    that always keeps slot 0 (`drop i := i != 0`) yields `11 != 22`. -/
theorem keepSucc_wrong_index_counterexample :
    let phiArgs : List Nat := [11, 22]
    let dropGood : Nat → Bool := fun i => decide (i ≠ 1)
    let dropBuggy : Nat → Bool := fun i => decide (i ≠ 0)
    filterNotDrop dropGood phiArgs = [22] ∧
    filterNotDrop dropBuggy phiArgs = [11] ∧
    filterNotDrop dropGood phiArgs ≠ filterNotDrop dropBuggy phiArgs := by
  decide

#print axioms filterNotDrop_length_eq
#print axioms filterNotDrop_preserves_kept
#print axioms keepSucc_phi_exact
#print axioms keepSucc_wrong_index_counterexample

end LLGoNewGen.KeepSucc
