/-
CoroRootChain.lean -- LLGo NewGen Formal Verification (Stage 5/6 Stackless Coroutine
Root Chain, Unmanaged Pointer Elision, and Transient retOut Handoff)

Target packages/files:
  - internal/lower/funcs.go, internal/lower/lower_ops.go (Stage 6 $resume /
    $resumeUnwind unmanaged-pointer GC root elision)
  - internal/lower/entry_slots.go (collectTransientResumeRetSlots)
  - internal/coro/resume.go, internal/coro/suspend_site.go (Holder-Unlinks-Before-Free
    and retOut write-before-return epilogue)
  - internal/runtime/overlay/_files/runtime/gc_mark.go, alloc.go (gcShade /
    gcFindObject / gcScanCoroFrameChain / coroFreeFrame)

Model & assumptions:
  1. Disjoint address spaces (`Ptr`): Go GC heap objects (`gcHeap id`) are
     disjoint from unmanaged runtime spaces: per-M TLS (`tls`), unmanaged
     coroutine frames allocated by `coroAllocFrame` / `coroPoolAlloc` (`cframe`),
     native OS stack slots (`nativeStack`), and `nilPtr`.
  2. Exact GC root marking (`gcMarkRoot`): mirrors `runtime.gcShade` ->
     `runtime.gcFindObject`, which returns `ok = false` (no-op) for every
     pointer outside the Go GC heap.
  3. Coroutine frame chain scanning (`scanCoroChain`): mirrors
     `runtime.gcScanCoroFrameChain(gp.rootFrame)`, walking `frame.child` links
     at `frameHeaderChildOffset = 0` and collecting every spilled pointer in
     each active frame, while `coroFreeFrame` performs zero GC allocations /
     zero safepoints.
  4. Transient `retOut` / `retSlot` handoff: `$resume` writes `*retOut = obj`
     in its return epilogue with zero post-write safepoints before returning
     `CoroDone`, followed by caller's `frame.Child = nil`, non-safepoint
     `coroFreeFrame(child)`, and immediate load from `retSlot` into a rooted
     register before any subsequent safepoint.

Proved manifest theorems:
  1. `unmanaged_ptrs_irrelevant_to_gc_mark`: omitting any proven-unmanaged
     pointers (`tls`, `frame`, `retOut`, `frame.Child`) from a `$resume` /
     `$resumeUnwind` shadow frame preserves exact GC reachable-set equivalence.
  2. `retOut_no_postwrite_safepoint_sound`: if `$resume` writes `*retOut` with
     zero post-write safepoints before returning `CoroDone` and caller unlinks
     and calls non-safepoint `coroFreeFrame` before reading `retSlot`, the
     returned GC-heap object remains reachable at every GC safepoint (and the
     freed child frame is never dereferenced after unlink).
  3. `counterexample_gc_object_omitted_unsafe`: negative counterexample proving
     that omitting a genuine GC-heap pointer from a shadow frame loses
     reachability.
  4. `counterexample_postwrite_safepoint_unsafe`: negative counterexample
     proving that a safepoint between `*retOut` write and caller read (without
     `retSlot` rooted) loses reachability.
-/

namespace LLGoNewGen.CoroRootChain

/-- Spec-sync constants matching internal/runtime/gc/gc.go and internal/lower/funcs.go. -/
def frameHeaderChildOffset : Nat := 0
def resumeUnmanagedParamMaxIdx : Nat := 2        -- p0 (tls), p1 (frame), p2 (retOut)
def resumeUnwindUnmanagedParamMaxIdx : Nat := 1  -- p0 (tls), p1 (frame)

abbrev HeapObj := Nat
abbrev FrameId := Nat

/-- Disjoint pointer address spaces. Only `gcHeap` addresses live in Go GC spans. -/
inductive Ptr where
  | nilPtr
  | gcHeap (id : HeapObj)
  | tls (id : Nat)
  | cframe (id : FrameId)
  | nativeStack (id : Nat)
  deriving Repr, DecidableEq

/-- Unmanaged pointers are disjoint from Go GC heap spans (`gcFindObject == false`). -/
def isUnmanaged : Ptr → Bool
  | .gcHeap _ => false
  | .nilPtr => true
  | .tls _ => true
  | .cframe _ => true
  | .nativeStack _ => true

/-- Single-root GC shade (`runtime.gcShade` -> `gcFindObject`). -/
def shadePtr : Ptr → Option HeapObj
  | .gcHeap id => some id
  | _ => none

theorem shadePtr_unmanaged_none (p : Ptr) (hu : isUnmanaged p = true) :
    shadePtr p = none := by
  cases p <;> simp [isUnmanaged, shadePtr] at hu ⊢

/-- A single coroutine frame in unmanaged cframe memory. -/
structure CoroFrame where
  child : Option FrameId
  spills : List Ptr
  deriving Repr, DecidableEq

abbrev FrameStore := FrameId → Option CoroFrame

/-- Bounded coroutine chain scan matching `runtime.gcScanCoroFrameChain(root)`. -/
def scanCoroChain (frames : FrameStore) : Nat → Option FrameId → List Ptr
  | 0, _ => []
  | _, none => []
  | fuel + 1, some fid =>
      match frames fid with
      | none => []
      | some f => f.spills ++ scanCoroChain frames fuel f.child

/-- Convert a list of raw pointer slots into the Go GC heap root object IDs
    shaded by `gcShade`. -/
def shadeList : List Ptr → List HeapObj
  | [] => []
  | p :: ps =>
      match shadePtr p with
      | some id => id :: shadeList ps
      | none => shadeList ps

/-- Go GC heap pointer graph (`edges src` lists direct GC-heap targets of `src`). -/
abbrev HeapGraph := HeapObj → List HeapObj

/-- Reflexive-transitive reachability in the Go GC heap graph. -/
inductive HeapReach (g : HeapGraph) : HeapObj → HeapObj → Prop where
  | refl (x : HeapObj) : HeapReach g x x
  | step {x y z : HeapObj} (hxy : y ∈ g x) (hyz : HeapReach g y z) : HeapReach g x z

/-- Combined GC mark roots from the active shadow stack and `gp.rootFrame` chain. -/
def rootObjs (frames : FrameStore) (fuel : Nat) (rootFrame : Option FrameId)
    (shadow : List Ptr) : List HeapObj :=
  shadeList shadow ++ shadeList (scanCoroChain frames fuel rootFrame)

/-- An object `obj` is GC-reachable iff some shaded root reaches `obj` in `g`. -/
def gcReachable (g : HeapGraph) (frames : FrameStore) (fuel : Nat)
    (rootFrame : Option FrameId) (shadow : List Ptr) (obj : HeapObj) : Prop :=
  ∃ r ∈ rootObjs frames fuel rootFrame shadow, HeapReach g r obj

/-- Filter that removes all proven-unmanaged pointers from a shadow frame. -/
def dropUnmanaged : List Ptr → List Ptr
  | [] => []
  | p :: ps => if isUnmanaged p then dropUnmanaged ps else p :: dropUnmanaged ps

theorem shadeList_dropUnmanaged (shadow : List Ptr) :
    shadeList (dropUnmanaged shadow) = shadeList shadow := by
  induction shadow with
  | nil => rfl
  | cons p ps ih =>
      cases p <;> simp [dropUnmanaged, isUnmanaged, shadeList, shadePtr, ih]

/-- Theorem 1: Omitting proven-unmanaged pointers (`tls`, `frame`, `retOut`,
    `frame.Child`, `nilPtr`) from a `$resume` or `$resumeUnwind` shadow frame
    preserves exact GC reachable-set equivalence for every Go heap object. -/
theorem unmanaged_ptrs_irrelevant_to_gc_mark
    (g : HeapGraph) (frames : FrameStore) (fuel : Nat)
    (rootFrame : Option FrameId) (shadow : List Ptr) (obj : HeapObj) :
    gcReachable g frames fuel rootFrame (dropUnmanaged shadow) obj ↔
    gcReachable g frames fuel rootFrame shadow obj := by
  unfold gcReachable rootObjs
  rw [shadeList_dropUnmanaged]

/-- Corollary: adding specific `$resume` unmanaged pointers (`tls`, `frame`,
    `retOut`, `frame.Child`) to the shadow frame does not change reachability. -/
theorem resume_unmanaged_quad_irrelevant
    (g : HeapGraph) (frames : FrameStore) (fuel : Nat)
    (rootFrame : Option FrameId) (tlsId frameId retSlotId childId : Nat)
    (rest : List Ptr) (obj : HeapObj) :
    gcReachable g frames fuel rootFrame
      (Ptr.tls tlsId :: Ptr.cframe frameId :: Ptr.nativeStack retSlotId ::
       Ptr.cframe childId :: rest) obj ↔
    gcReachable g frames fuel rootFrame rest obj := by
  unfold gcReachable rootObjs
  simp [shadeList, shadePtr]

/-- Theorem 3 (Negative Counterexample): Omitting a genuine Go GC-heap pointer
    (`Ptr.gcHeap 42`) from a shadow frame loses reachability when no other root
    reaches object 42. -/
theorem counterexample_gc_object_omitted_unsafe :
    let g : HeapGraph := fun _ => []
    let frames : FrameStore := fun _ => none
    gcReachable g frames 4 none [Ptr.gcHeap 42] 42 ∧
    ¬ gcReachable g frames 4 none [] 42 := by
  constructor
  · exact ⟨42, by simp [rootObjs, shadeList, shadePtr], HeapReach.refl 42⟩
  · intro ⟨r, hr, _⟩
    simp [rootObjs, scanCoroChain, shadeList] at hr

/-! ### Transient `retOut` Write-Before-Return & Holder-Unlinks-Before-Free Model -/

/-- Execution state during the `$resume` return -> parent unlink -> `coroFreeFrame`
    -> parent `retSlot` load handoff window. -/
structure HandoffState where
  frames        : FrameStore
  rootFrame     : Option FrameId
  shadow        : List Ptr        -- Active shadow stack slots (retSlot is NOT in shadow!)
  retSlot       : Option Ptr      -- Unrooted caller stack retSlot buffer
  parentReg     : Option Ptr      -- Caller register populated upon loading retSlot
  freedFrames   : List FrameId

/-- Atomic steps in the `$resume` -> parent handoff trace. -/
inductive HandoffStep where
  | writeRetOut (val : Ptr)         -- Child `$resume` stores `*retOut = val` and drops child shadow slot
  | postWriteNoSafepoint            -- Pure ALU / branch / `ret CoroDone` (no GC possible)
  | postWriteSafepoint              -- Forbidden GC safepoint between `*retOut` store and caller read
  | unlinkChild (parentId : FrameId)-- Parent stores `frame.Child = nil`
  | coroFreeFrame (childId : FrameId)-- Non-safepoint `runtime.coroFreeFrame(child)` (no GC allocation)
  | loadRetSlotToRoot               -- Parent loads `*retSlot` immediately into a GC-rooted register/slot
  deriving Repr, DecidableEq

def updateFrame (frames : FrameStore) (fid : FrameId) (f : Option CoroFrame) : FrameStore :=
  fun x => if x = fid then f else frames x

def stepHandoff (st : HandoffState) : HandoffStep → HandoffState
  | .writeRetOut val =>
      -- Child writes `*retOut = val` and finishes using `val` in its own shadow frame.
      { st with retSlot := some val, shadow := [] }
  | .postWriteNoSafepoint => st
  | .postWriteSafepoint => st
  | .unlinkChild parentId =>
      let frames' :=
        match st.frames parentId with
        | some pf => updateFrame st.frames parentId (some { pf with child := none })
        | none => st.frames
      { st with frames := frames' }
  | .coroFreeFrame childId =>
      { st with
        frames := updateFrame st.frames childId none
        freedFrames := childId :: st.freedFrames }
  | .loadRetSlotToRoot =>
      match st.retSlot with
      | some p => { st with shadow := p :: st.shadow, parentReg := some p }
      | none => st

def isSafepointStep : HandoffStep → Bool
  | .postWriteSafepoint => true
  | _ => false

/-- `obj` survives a handoff trace iff at every safepoint step in the trace,
    `obj` is GC-reachable from the active shadow stack + `gp.rootFrame` chain. -/
def survivesTrace (g : HeapGraph) (fuel : Nat) (obj : HeapObj) :
    HandoffState → List HandoffStep → Prop
  | _, [] => True
  | st, s :: rest =>
      let st' := stepHandoff st s
      (isSafepointStep s = true → gcReachable g st'.frames fuel st'.rootFrame st'.shadow obj) ∧
      survivesTrace g fuel obj st' rest

def runHandoff (st : HandoffState) : List HandoffStep → HandoffState
  | [] => st
  | s :: rest => runHandoff (stepHandoff st s) rest

/-- A step sequence contains zero safepoint steps. -/
def noSafepoints (steps : List HandoffStep) : Prop :=
  ∀ s ∈ steps, isSafepointStep s = false

/-- Helper: any trace with zero safepoint steps vacuously preserves every object. -/
theorem survives_of_noSafepoints (g : HeapGraph) (fuel : Nat) (obj : HeapObj)
    (st : HandoffState) (steps : List HandoffStep)
    (hno : noSafepoints steps) :
    survivesTrace g fuel obj st steps := by
  induction steps generalizing st with
  | nil => trivial
  | cons s rest ih =>
      constructor
      · intro hsp
        have hfalse := hno s List.mem_cons_self
        rw [hsp] at hfalse
        cases hfalse
      · exact ih (stepHandoff st s) (fun x hx => hno x (List.mem_cons_of_mem s hx))

/-- Helper: `postWriteNoSafepoint` steps do not alter `retSlot` or `frames`. -/
def allNonSafepointBody : List HandoffStep → Prop
  | [] => True
  | .postWriteNoSafepoint :: rest => allNonSafepointBody rest
  | _ :: _ => False

theorem runHandoff_noSafepointBody (st : HandoffState) (body : List HandoffStep)
    (hb : allNonSafepointBody body) :
    runHandoff st body = st := by
  induction body with
  | nil => rfl
  | cons s rest ih =>
      cases s with
      | postWriteNoSafepoint => exact ih hb
      | _ => cases hb

theorem noSafepoints_body (body : List HandoffStep) (hb : allNonSafepointBody body) :
    noSafepoints body := by
  induction body with
  | nil => intro s hs; cases hs
  | cons s rest ih =>
      cases s with
      | postWriteNoSafepoint =>
          intro x hx
          rcases List.mem_cons.mp hx with rfl | hmem
          · rfl
          · exact ih hb x hmem
      | _ => cases hb

theorem survivesTrace_append (g : HeapGraph) (fuel : Nat) (obj : HeapObj)
    (st : HandoffState) (xs ys : List HandoffStep) :
    survivesTrace g fuel obj st (xs ++ ys) ↔
    survivesTrace g fuel obj st xs ∧ survivesTrace g fuel obj (runHandoff st xs) ys := by
  induction xs generalizing st with
  | nil => simp [survivesTrace, runHandoff]
  | cons s rest ih =>
      simp only [List.cons_append, survivesTrace, runHandoff]
      rw [ih (stepHandoff st s)]
      exact and_assoc.symm

/-- Theorem 2: If `$resume` writes `*retOut := Ptr.gcHeap obj` and executes only
    non-safepoint instructions before returning `CoroDone`, and the caller unlinks
    `frame.Child = nil`, calls non-safepoint `coroFreeFrame(child)`, and immediately
    loads `retSlot` into a GC-rooted location, then:
      (a) `obj` survives every GC safepoint along the entire handoff trace;
      (b) at handoff completion, `obj` is GC-reachable from the caller's shadow
          stack (even though `retSlot` was unrooted during the handoff window); and
      (c) `parent.child` is `none` before `coroFreeFrame(child)` runs, so the
          final `gp.rootFrame` scan never references the freed child frame. -/
theorem retOut_no_postwrite_safepoint_sound
    (g : HeapGraph) (fuel : Nat) (obj : HeapObj)
    (parentId childId : FrameId) (hneq : parentId ≠ childId)
    (pf : CoroFrame) (st0 : HandoffState)
    (hpf : st0.frames parentId = some pf)
    (postWrite : List HandoffStep)
    (hpost : allNonSafepointBody postWrite) :
    let trace : List HandoffStep :=
      [HandoffStep.writeRetOut (Ptr.gcHeap obj)] ++
      postWrite ++
      [HandoffStep.unlinkChild parentId,
       HandoffStep.coroFreeFrame childId,
       HandoffStep.loadRetSlotToRoot]
    let stEnd := runHandoff st0 trace
    survivesTrace g fuel obj st0 trace ∧
    gcReachable g stEnd.frames fuel stEnd.rootFrame stEnd.shadow obj ∧
    (stEnd.frames parentId = some { pf with child := none } ∧
     stEnd.frames childId = none) := by
  intro trace stEnd
  have hnoPost : noSafepoints postWrite := noSafepoints_body postWrite hpost
  have hnoTrace : noSafepoints trace := by
    intro s hs
    simp only [trace, List.mem_append, List.mem_cons, List.not_mem_nil, or_false] at hs
    rcases hs with (rfl | hmem) | (rfl | rfl | rfl)
    · rfl
    · exact hnoPost s hmem
    · rfl
    · rfl
    · rfl
  have hRunBody :
      runHandoff (stepHandoff st0 (.writeRetOut (.gcHeap obj))) postWrite =
      stepHandoff st0 (.writeRetOut (.gcHeap obj)) :=
    runHandoff_noSafepointBody _ postWrite hpost
  have hRunEnd :
      stEnd =
      stepHandoff
        (stepHandoff
          (stepHandoff
            (stepHandoff st0 (.writeRetOut (.gcHeap obj)))
            (.unlinkChild parentId))
          (.coroFreeFrame childId))
        (.loadRetSlotToRoot) := by
    have hrunAppend : ∀ (s : HandoffState) (a b : List HandoffStep),
        runHandoff s (a ++ b) = runHandoff (runHandoff s a) b := by
      intro s a b
      induction a generalizing s with
      | nil => rfl
      | cons x xs ih => exact ih (stepHandoff s x)
    dsimp only [stEnd, trace]
    rw [hrunAppend, hrunAppend]
    simp only [runHandoff, hRunBody]
  refine ⟨survives_of_noSafepoints g fuel obj st0 trace hnoTrace, ?_, ?_⟩
  · rw [hRunEnd]
    refine ⟨obj, ?_, HeapReach.refl obj⟩
    simp [stepHandoff, rootObjs, shadeList, shadePtr]
  · rw [hRunEnd]
    constructor
    · simp [stepHandoff, hpf, updateFrame, hneq]
    · simp [stepHandoff, updateFrame]

/-- Theorem 4 (Negative Counterexample): Inserting a GC safepoint between
    `*retOut := Ptr.gcHeap 42` store (once child drops its own root) and the
    caller's read of unrooted `retSlot` DOES lose reachability of object 42! -/
theorem counterexample_postwrite_safepoint_unsafe :
    let g : HeapGraph := fun _ => []
    let st0 : HandoffState :=
      { frames := fun _ => none
      , rootFrame := none
      , shadow := [Ptr.gcHeap 42]
      , retSlot := none
      , parentReg := none
      , freedFrames := [] }
    let badTrace : List HandoffStep :=
      [HandoffStep.writeRetOut (Ptr.gcHeap 42),
       HandoffStep.postWriteSafepoint,
       HandoffStep.loadRetSlotToRoot]
    ¬ survivesTrace g 4 42 st0 badTrace := by
  intro g st0 badTrace hsurv
  rcases hsurv with ⟨_, hsp, _⟩
  have hreach := hsp rfl
  rcases hreach with ⟨r, hr, _⟩
  simp [st0, stepHandoff, rootObjs, scanCoroChain, shadeList] at hr

#print axioms LLGoNewGen.CoroRootChain.unmanaged_ptrs_irrelevant_to_gc_mark
#print axioms LLGoNewGen.CoroRootChain.retOut_no_postwrite_safepoint_sound
#print axioms LLGoNewGen.CoroRootChain.counterexample_gc_object_omitted_unsafe
#print axioms LLGoNewGen.CoroRootChain.counterexample_postwrite_safepoint_unsafe

end LLGoNewGen.CoroRootChain
