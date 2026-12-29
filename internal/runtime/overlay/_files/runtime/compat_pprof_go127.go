//go:build llgo && !freestanding && !llgo_mprof_pruned && go1.27

package runtime

import "internal/profilerecord"

// Go 1.27+ internal/profilerecord.MemProfileRecord stores ObjectSize instead
// of AllocBytes and FreeBytes.
func rtMakePprofMemProfileRecord(objSize, allocObjects, freeObjects int64, stack []uintptr) profilerecord.MemProfileRecord {
	return profilerecord.MemProfileRecord{
		ObjectSize:   objSize,
		AllocObjects: allocObjects,
		FreeObjects:  freeObjects,
		Stack:        stack,
	}
}
