//go:build llgo

// Package cgo provides LLGo's minimal runtime/cgo overlay (Incomplete marker
// and Handle registry) so import "C" and CGo handles compile cleanly while
// direct C calls bypass _cgo_runtime_cgocall.
package cgo

import (
	"internal/runtime/sys"
	"sync"
)

// Incomplete is used by cmd/cgo to mark incomplete C struct types.
type Incomplete struct {
	_ sys.NotInHeap
}

// Handle provides a way to pass Go values safely across C boundaries.
type Handle uintptr

var (
	handleMu   sync.Mutex
	handleSeq  uintptr = 1
	handleVals         = map[uintptr]any{}
)

// NewHandle returns a handle for a given value.
func NewHandle(v any) Handle {
	handleMu.Lock()
	h := handleSeq
	handleSeq++
	handleVals[h] = v
	handleMu.Unlock()
	return Handle(h)
}

// Value returns the associated Go value for a valid handle.
func (h Handle) Value() any {
	handleMu.Lock()
	v, ok := handleVals[uintptr(h)]
	handleMu.Unlock()
	if !ok {
		panic("runtime/cgo: misuse of an invalid Handle")
	}
	return v
}

// Delete invalidates a handle.
func (h Handle) Delete() {
	handleMu.Lock()
	_, ok := handleVals[uintptr(h)]
	if !ok {
		handleMu.Unlock()
		panic("runtime/cgo: misuse of an invalid Handle")
	}
	delete(handleVals, uintptr(h))
	handleMu.Unlock()
}
