package gc

// Canonical 64-bit Per-G LIFO data side-stack (dstack) ABI constants shared
// across compiler lowering (internal/coro, internal/lower, gcshadow inline
// hooks) and runtime/overlay (_files/runtime/dstack.go & sched.go).
const (
	DStackFrameHeaderSize    int64 = 32
	DStackMaxPayloadBytes    int64 = 512
	DStackMaxExtPayloadBytes int64 = 1024

	// dstackFrame header offsets (32 B, followed by 16B-aligned payload):
	DStackFramePrevOffset      int64 = 0
	DStackFrameBitmapOffset    int64 = 8
	DStackFrameNWordsOffset    int64 = 16
	DStackFrameChunkMarkOffset int64 = 20
	DStackFrameOwnerOffset     int64 = 24

	// dstackChunk header offsets (64 B, followed by 64B-aligned payload):
	DStackChunkHeaderSize    int64 = 64
	DStackChunkPrevOffset    int64 = 0
	DStackChunkNextOffset    int64 = 8
	DStackChunkBaseOffset    int64 = 16
	DStackChunkEndOffset     int64 = 24
	DStackChunkSPOffset      int64 = 32
	DStackChunkTopOffset     int64 = 40
	DStackChunkOSBytesOffset int64 = 48
	DStackChunkIsStdOffset   int64 = 56

	// runtime.g and rtGAlloc offsets on 64-bit targets (verified by
	// TestDStackLayoutMatchesSchedGo in internal/runtime/overlay):
	DStackGRoleOffset      int64 = 92  // g.role (0=Normal, 1=Main, 2=ForeignExt)
	DStackGIsCoroOffset    int64 = 94  // g.isCoro (bool)
	DStackGAllocNormalSlot int64 = 248 // rtGAlloc.coroOwner reused when !isCoro
	DStackGAllocCoroSlot   int64 = 232 // rtGAlloc.creatorPC reused when isCoro
)
