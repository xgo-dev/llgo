// Package osal defines the target-neutral semantics of the OS abstraction
// layer shared by the bare-metal WiFi/Bluetooth stacks.
//
// The target packages provide Hooks (clock, cooperative yield, task identity)
// and keep their hardware handles, C-side mirrors and IRQ-safe storage in
// their adapters. This package owns the object state transitions, timeout
// rules, return values and delete/reuse contracts so C3/S3 and S31 cannot
// drift apart again.
package osal

// TaskID is the opaque identity of the currently running task. C3/S3 use the
// C task pointer value; S31 uses the handle stored in its per-fiber slot.
type TaskID uintptr

// Hooks are the target primitives a blocking semantic may call. Yield must be
// safe from a normal fiber context and return false when yielding is forbidden
// (hardware ISR or an interrupts-disabled critical section), matching
// espradio's safeGosched rule.
type Hooks interface {
	NowUs() uint64
	Yield() bool
	CurrentTask() TaskID
}

// TaskIdentity is the save/restore discipline around a park: a goroutine's
// identity is stored per fiber and restored after another task has run.
type TaskIdentity interface {
	Current() TaskID
	Set(TaskID) TaskID
}

// PreserveTask snapshots the current task identity and returns a restore
// function. The returned function is a no-op for a nil identity.
func PreserveTask(id TaskIdentity) func() {
	if id == nil {
		return func() {}
	}
	prev := id.Current()
	return func() { id.Set(prev) }
}
