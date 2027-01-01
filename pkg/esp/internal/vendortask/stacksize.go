// Package vendortask runs long-lived vendor C tasks on their own stacks so
// their C call frames can yield back to the Go scheduler and resume later.
package vendortask

const (
	minStackSize   = 4096
	maxStackSize   = 64 << 10
	stackAlignSize = 16
)

func normalizeStackSize(depth uint32) uint32 {
	size := uint64(depth)
	if size < minStackSize {
		size = minStackSize
	}
	if size > maxStackSize {
		size = maxStackSize
	}
	size = (size + stackAlignSize - 1) &^ (stackAlignSize - 1)
	return uint32(size)
}
