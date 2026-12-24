//go:build llgo && !freestanding && !go1.25

package runtime

// Go 1.24 sync.runtime_SemacquireWaitGroup takes a single *uint32 parameter.
//
//go:linkname syncSemacquireWaitGroup sync.runtime_SemacquireWaitGroup
func syncSemacquireWaitGroup(s *uint32) {
	sysSemaAcquire(s, false)
}
