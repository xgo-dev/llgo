//go:build llgo && ((embedded && gc_nogc) || (embedded && sched_none))

package runtime

// Minimal runtime.Pinner stub for bare-metal embedded targets built without
// mark-sweep GC or scheduler support.

type Pinner struct{}

func (p *Pinner) Pin(pointer any) { _ = pointer }
func (p *Pinner) Unpin()          {}

//go:nosplit
func gcScanPinnedRoots() {}
