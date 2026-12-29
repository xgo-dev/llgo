//go:build llgo && !freestanding && !llgo_mprof_pruned && !go1.27

package runtime

import "internal/profilerecord"

// Go 1.24-1.26 internal/profilerecord.MemProfileRecord stores AllocBytes and
// FreeBytes instead of ObjectSize.
func rtMakePprofMemProfileRecord(objSize, allocObjects, freeObjects int64, stack []uintptr) profilerecord.MemProfileRecord {
	return profilerecord.MemProfileRecord{
		AllocBytes:   allocObjects * objSize,
		FreeBytes:    freeObjects * objSize,
		AllocObjects: allocObjects,
		FreeObjects:  freeObjects,
		Stack:        stack,
	}
}
