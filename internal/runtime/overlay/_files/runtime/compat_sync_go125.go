//go:build llgo && !freestanding && go1.25

package runtime

// Go 1.25+ sync.runtime_SemacquireWaitGroup accepts synctestDurable.
//
//go:linkname syncSemacquireWaitGroup sync.runtime_SemacquireWaitGroup
//go:nosplit
func syncSemacquireWaitGroup(s *uint32, synctestDurable bool) {
	_ = synctestDurable
	rtSemaAcquire(s, false)
}
