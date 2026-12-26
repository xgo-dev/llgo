package diskcache

import "sync"

type refMutex struct {
	mu   sync.Mutex
	refs int
}

var (
	procLockMu  sync.Mutex
	procLockMap = make(map[string]*refMutex)
)

func acquireProcLock(cleanPath string) func() {
	procLockMu.Lock()
	rm := procLockMap[cleanPath]
	if rm == nil {
		rm = &refMutex{}
		procLockMap[cleanPath] = rm
	}
	rm.refs++
	procLockMu.Unlock()

	rm.mu.Lock()
	return func() {
		rm.mu.Unlock()
		procLockMu.Lock()
		rm.refs--
		if rm.refs == 0 {
			delete(procLockMap, cleanPath)
		}
		procLockMu.Unlock()
	}
}
