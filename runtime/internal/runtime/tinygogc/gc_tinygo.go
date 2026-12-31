//go:build (baremetal && !nogc) || (wasm && llgo.wasm.gc.linear)

/*
 * Portions of this file are derived from TinyGo and remain subject to the
 * BSD 3-Clause License in ../../../LICENSES/TinyGo-BSD-3-Clause.txt.
 *
 * Copyright (c) 2018-2025 The TinyGo Authors. All rights reserved.
 * Copyright (c) 2024 The XGo Authors (xgo.dev). All rights reserved.
 *
 * LLGo modifications are licensed under the Apache License, Version 2.0.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Package tinygogc implements a conservative mark-and-sweep garbage collector
// for targets where the standard Go runtime and bdwgc are unavailable.
//
// This implementation is based on TinyGo's GC and is designed for resource-constrained
// embedded systems. It uses a block-based allocator with conservative pointer scanning.
//
// Memory Layout:
// The heap is divided into fixed-size blocks (32 bytes on 64-bit). Metadata is stored
// at the end of the heap, using 2 bits per block to track state (free/head/tail/mark).
package tinygogc

import (
	"unsafe"

	c "github.com/xgo-dev/llgo/runtime/internal/clite"
)

const gcDebug = false

// blockState stores the four states in which a block can be. It is two bits in
// size.
const (
	blockStateFree uint8 = 0 // 00
	blockStateHead uint8 = 1 // 01
	blockStateTail uint8 = 2 // 10
	blockStateMark uint8 = 3 // 11
	blockStateMask uint8 = 3 // 11
)

// The byte value of a block where every block is a 'tail' block.
const blockStateByteAllTails = 0 |
	uint8(blockStateTail<<(stateBits*3)) |
	uint8(blockStateTail<<(stateBits*2)) |
	uint8(blockStateTail<<(stateBits*1)) |
	uint8(blockStateTail<<(stateBits*0))

// A bounded, aligned word read handles 16 blocks at once. Byte decoding
// remains the fallback for mixed states and partial segment boundaries.
const (
	blocksPerStateWord     = blocksPerStateByte * 4
	blockStateWordAllTails = uint32(blockStateByteAllTails) * 0x01010101
)

var (
	heapStart     uintptr        // start address of heap area
	heapEnd       uintptr        // end address of heap area
	globalsStart  uintptr        // start address of global variable area
	globalsEnd    uintptr        // end address of global variable area
	stackTop      uintptr        // the top of stack
	endBlock      uintptr        // GC end block index
	metadataStart unsafe.Pointer // start address of GC metadata

	nextAlloc     uintptr // the next block that should be tried by the allocator
	gcTotalAlloc  uint64  // total number of bytes allocated
	gcTotalBlocks uint64  // total number of allocated blocks
	gcMallocs     uint64  // total number of allocations
	gcFrees       uint64  // total number of objects freed
	gcFreedBlocks uint64  // total number of freed blocks
	gcNumGC       uint32  // total number of completed collection cycles

	// stackOverflow is a flag which is set when the GC scans too deep while marking.
	// After it is set, all marked allocations must be re-scanned.
	markStackOverflow bool
	markHeads         markHeadCache

	// zeroSizedAlloc is just a sentinel that gets returned when allocating 0 bytes.
	zeroSizedAlloc uint8

	gcMutex  mutex // gcMutex protects GC related variables
	isGCInit bool  // isGCInit indicates GC initialization state

	// Set by the first successful registration under gcMutex. With no
	// registrar reachable, LTO can discard the finalizer worker and its hooks.
	finalizerHooks *gcFinalizerHooks
)

type gcFinalizerHooks struct {
	preserve func()
	schedule func()
}

// Some globals + constants for the entire GC.

const (
	wordsPerBlock      = 4 // number of pointers in an allocated block
	bytesPerBlock      = wordsPerBlock * unsafe.Sizeof(heapStart)
	stateBits          = 2 // how many bits a block state takes (see blockState type)
	blocksPerStateByte = 8 / stateBits
	markStackSize      = 8 * unsafe.Sizeof((*int)(nil)) // number of to-be-marked blocks to queue before forcing a rescan
)

// this function MUST be initalized first, which means it's required to be initalized before runtime
func initGC() {
	heapStart, heapEnd, globalsStart, globalsEnd, stackTop = gcMemoryLayout()
	if heapStart >= heapEnd {
		gcPanic(c.Str("gc: invalid heap range"))
	}
	if !addHeapSegment(heapStart, heapEnd) {
		gcPanic(c.Str("gc: invalid heap segment"))
	}
	metadataStart = unsafe.Pointer(heapSegments[0].metadata)
}

// Contiguous (browser/bare-metal) growth moves existing metadata; unlike
// addHeapSegment it must not zero the old allocation state.
func configureHeap() {
	segment := &heapSegments[0]
	if !segment.configure(heapEnd) {
		gcPanic(c.Str("gc: invalid grown heap segment"))
	}
	metadataStart = unsafe.Pointer(segment.metadata)
	endBlock = segment.last
}

func lazyInit() {
	if !isGCInit {
		initGC()
		isGCInit = true
	}
}

func gcPanic(s *c.Char) {
	c.Fputs(s, c.Stdout)
	c.Exit(2)
}

// size-class histogram counters (see Alloc)
var oomHist [7]uint64
var oomHistBytes [7]uint64

// gcOOMDiag prints the failing request and the fixed-window heap state.
// Baremetal heaps cannot grow, so an exhaustion here is a budget problem:
// the console line answers "who asked, and how full was the window" without
// a debugger. Plain console writes (no Go allocations) - this runs inside
// the allocator with the world stopped.
//
//go:linkname arenaUsedGet C.llgo_osal_arena_used_get
func arenaUsedGet() uint32

func gcOOMDiag(neededBytes uintptr) {
	var buf [256]byte
	// manual formatting: request, window, live blocks, total allocs
	p := buf[:0]
	p = append(p, "\n[gc] oom need="...)
	p = appendUint(p, uint64(neededBytes))
	p = append(p, " window="...)
	p = appendUint(p, uint64(heapEnd-heapStart))
	if au := arenaUsedGet(); au != 0xffffffff {
		p = append(p, " arenaUsed="...)
		p = appendUint(p, uint64(au))
	}
	p = append(p, " liveBlocks="...)
	p = appendUint(p, uint64(gcTotalBlocks-gcFreedBlocks))
	p = append(p, " mallocs="...)
	p = appendUint(p, gcMallocs)
	p = append(p, ']')
	// per-bucket: <count>x<bytes> for >64B classes
	for i := 2; i < len(oomHist); i++ {
		if oomHist[i] == 0 {
			continue
		}
		p = append(p, ' ', 'b')
		p = append(p, '0'+byte(i-2))
		p = append(p, '=')
		p = appendUint(p, oomHist[i])
		p = append(p, '/')
		p = appendUint(p, oomHistBytes[i])
	}
	p = append(p, '\n')
	c.Fputs((*c.Char)(unsafe.Pointer(&buf[0])), c.Stdout)
}

func appendUint(p []byte, v uint64) []byte {
	var tmp [20]byte
	i := len(tmp)
	for {
		i--
		tmp[i] = byte('0' + v%10)
		v /= 10
		if v == 0 {
			break
		}
	}
	return append(p, tmp[i:]...)
}

// blockFromAddr returns a block given an address somewhere in the heap (which
// might not be heap-aligned).
func blockFromAddr(addr uintptr) uintptr {
	segment := segmentForAddress(addr)
	if segment == nil {
		gcPanic(c.Str("gc: trying to get block from invalid address"))
	}
	return segment.first + (addr-segment.start)/bytesPerBlock
}

// Return a pointer to the start of the allocated object.
func gcPointerOf(blockAddr uintptr) unsafe.Pointer {
	return unsafe.Pointer(gcAddressOf(blockAddr))
}

// Return the address of the start of the allocated object.
func gcAddressOf(blockAddr uintptr) uintptr {
	return gcAddressOfIn(segmentForBlock(blockAddr), blockAddr)
}

func gcAddressOfIn(segment *heapSegment, blockAddr uintptr) uintptr {
	addr := segment.start + (blockAddr-segment.first)*bytesPerBlock
	if addr > segment.metadata {
		gcPanic(c.Str("gc: block pointing inside metadata"))
	}
	return addr
}

// findHead returns the head (first block) of an object, assuming the block
// points to an allocated object. It returns the same block if this block
// already points to the head.
func gcFindHead(blockAddr uintptr) uintptr {
	return gcFindHeadIn(segmentForBlock(blockAddr), blockAddr)
}

func gcFindHeadIn(segment *heapSegment, blockAddr uintptr) uintptr {
	for {
		// Walk a complete, aligned metadata word backwards when all 16
		// represented blocks are tails. Keep the read inside this segment.
		offset := blockAddr - segment.first
		metadata := segment.metadata + offset/blocksPerStateByte
		if offset >= blocksPerStateWord && metadata&3 == 3 &&
			*(*uint32)(unsafe.Pointer(metadata - 3)) == blockStateWordAllTails {
			blockAddr -= offset%blocksPerStateByte + blocksPerStateWord - blocksPerStateByte + 1
			continue
		}
		// Optimization: check whether the current block state byte (which
		// contains the state of multiple blocks) is composed entirely of tail
		// blocks. If so, we can skip back to the last block in the previous
		// state byte.
		// This optimization speeds up findHead for pointers that point into a
		// large allocation.
		stateByte := gcStateByteOfIn(segment, blockAddr)
		if stateByte == blockStateByteAllTails {
			blockAddr -= ((blockAddr - segment.first) % blocksPerStateByte) + 1
			continue
		}

		// Check whether we've found a non-tail block, which means we found the
		// head.
		state := gcStateFromByteIn(segment, blockAddr, stateByte)
		if state != blockStateTail {
			break
		}
		blockAddr--
	}
	if gcStateOfIn(segment, blockAddr) != blockStateHead && gcStateOfIn(segment, blockAddr) != blockStateMark {
		gcPanic(c.Str("gc: found tail without head"))
	}
	return blockAddr
}

// gcFindHeadForMark is valid only while object boundaries cannot change.
// The collector clears this memoization before and after its complete mark
// phase, including finalizer preservation. Free and Realloc use gcFindHead.
func gcFindHeadForMark(block uintptr) uintptr {
	if state := gcStateOf(block); state == blockStateHead || state == blockStateMark {
		return block
	}
	if head, ok := markHeads.lookup(block); ok {
		return head
	}
	head := gcFindHead(block)
	markHeads.remember(head, block+1)
	return head
}

// findNext returns the first block just past the end of the tail. This may or
// may not be the head of an object.
func gcFindNext(blockAddr uintptr) uintptr {
	return gcFindNextIn(segmentForBlock(blockAddr), blockAddr)
}

func gcFindNextIn(segment *heapSegment, blockAddr uintptr) uintptr {
	if gcStateOfIn(segment, blockAddr) == blockStateHead || gcStateOfIn(segment, blockAddr) == blockStateMark {
		blockAddr++
	}
	for blockAddr < segment.last {
		if (blockAddr-segment.first)%blocksPerStateByte == 0 && segment.last-blockAddr >= blocksPerStateWord {
			metadata := segment.metadata + (blockAddr-segment.first)/blocksPerStateByte
			if metadata&3 == 0 && *(*uint32)(unsafe.Pointer(metadata)) == blockStateWordAllTails {
				blockAddr += blocksPerStateWord
				continue
			}
		}
		// A full metadata byte containing only tails has no object boundary.
		if (blockAddr-segment.first)%blocksPerStateByte == 0 &&
			segment.last-blockAddr >= blocksPerStateByte && gcStateByteOfIn(segment, blockAddr) == blockStateByteAllTails {
			blockAddr += blocksPerStateByte
			continue
		}
		if gcStateOfIn(segment, blockAddr) != blockStateTail {
			break
		}
		blockAddr++
	}
	return blockAddr
}

func gcStateByteOf(blockAddr uintptr) byte {
	return gcStateByteOfIn(segmentForBlock(blockAddr), blockAddr)
}

func gcStateByteOfIn(segment *heapSegment, blockAddr uintptr) byte {
	return *(*uint8)(unsafe.Pointer(segment.metadata + (blockAddr-segment.first)/blocksPerStateByte))
}

// Return the block state given a state byte. The state byte must have been
// obtained using b.stateByte(), otherwise the result is incorrect.
func gcStateFromByte(blockAddr uintptr, stateByte byte) uint8 {
	return gcStateFromByteIn(segmentForBlock(blockAddr), blockAddr, stateByte)
}

func gcStateFromByteIn(segment *heapSegment, blockAddr uintptr, stateByte byte) uint8 {
	return uint8(stateByte>>(((blockAddr-segment.first)%blocksPerStateByte)*stateBits)) & blockStateMask
}

// State returns the current block state.
func gcStateOf(blockAddr uintptr) uint8 {
	return gcStateOfIn(segmentForBlock(blockAddr), blockAddr)
}

func gcStateOfIn(segment *heapSegment, blockAddr uintptr) uint8 {
	return gcStateFromByteIn(segment, blockAddr, gcStateByteOfIn(segment, blockAddr))
}

// setState sets the current block to the given state, which must contain more
// bits than the current state. Allowed transitions: from free to any state and
// from head to mark.
func gcSetState(blockAddr uintptr, newState uint8) {
	gcSetStateIn(segmentForBlock(blockAddr), blockAddr, newState)
}

func gcSetStateIn(segment *heapSegment, blockAddr uintptr, newState uint8) {
	stateBytePtr := (*uint8)(unsafe.Pointer(segment.metadata + (blockAddr-segment.first)/blocksPerStateByte))
	*stateBytePtr |= uint8(newState << (((blockAddr - segment.first) % blocksPerStateByte) * stateBits))
	if gcStateOfIn(segment, blockAddr) != newState {
		byteAddr := segment.metadata + (blockAddr-segment.first)/blocksPerStateByte
		var r [6]byte
		for i := 0; i < 6; i++ {
			r[i] = *(*uint8)(unsafe.Pointer(byteAddr))
			for d := 0; d < 200; d++ {
			}
		}
		println("gc: setState failed block=", blockAddr, "new=", newState,
			"bytes=", r[0], r[1], r[2], r[3], r[4], r[5],
			"isrNest=", gcIsrNest())
		gcPanic(c.Str("gc: setState() was not successful"))
	}
}

// markFree sets the block state to free, no matter what state it was in before.
func gcMarkFree(blockAddr uintptr) {
	gcMarkFreeIn(segmentForBlock(blockAddr), blockAddr)
}

func gcMarkFreeIn(segment *heapSegment, blockAddr uintptr) {
	stateBytePtr := (*uint8)(unsafe.Pointer(segment.metadata + (blockAddr-segment.first)/blocksPerStateByte))
	*stateBytePtr &^= uint8(blockStateMask << (((blockAddr - segment.first) % blocksPerStateByte) * stateBits))
	if gcStateOfIn(segment, blockAddr) != blockStateFree {
		gcPanic(c.Str("gc: markFree() was not successful"))
	}
	*(*[wordsPerBlock]uintptr)(unsafe.Pointer(gcAddressOfIn(segment, blockAddr))) = [wordsPerBlock]uintptr{}
}

// unmark changes the state of the block from mark to head. It must be marked
// before calling this function.
func gcUnmark(blockAddr uintptr) {
	gcUnmarkIn(segmentForBlock(blockAddr), blockAddr)
}

func gcUnmarkIn(segment *heapSegment, blockAddr uintptr) {
	if gcStateOfIn(segment, blockAddr) != blockStateMark {
		gcPanic(c.Str("gc: unmark() on a block that is not marked"))
	}
	clearMask := blockStateMask ^ blockStateHead // the bits to clear from the state
	stateBytePtr := (*uint8)(unsafe.Pointer(segment.metadata + (blockAddr-segment.first)/blocksPerStateByte))
	*stateBytePtr &^= uint8(clearMask << (((blockAddr - segment.first) % blocksPerStateByte) * stateBits))
	if gcStateOfIn(segment, blockAddr) != blockStateHead {
		gcPanic(c.Str("gc: unmark() was not successful"))
	}
}

func isOnHeap(ptr uintptr) bool {
	return segmentForAddress(ptr) != nil
}

func isPointer(ptr uintptr) bool {
	// TODO: implement precise GC
	return isOnHeap(ptr)
}

// alloc tries to find some free space on the heap, possibly doing a garbage
// collection cycle if needed. If no space is free, it panics.
//
// growTrace prints one grow/alloc-path breadcrumb; the panic-park freezes
// the machine, so the last lines name the failing branch.
//
// GCDisabled turns collections off for the whole session: baremetal
// BT sessions run with the radio holding Go-heap references from C
// contexts the conservative stack scan cannot see, so a mid-session
// collection frees live objects (heap torn, map iterators spinning).
// The heap window (SRAM + the whole PSRAM chip) is sized for the
// session's allocations; exhaustion still reports OOM honestly.
var GCDisabled bool

func SetDisabled(v bool) {
	GCDisabled = v
}

//go:noinline
func growTrace(tag string, a, b, cc uintptr) {
	// println takes ints directly and allocates nothing.
	println("[gt]", tag, int(a), int(b), int(cc))
}

func Alloc(size uintptr) unsafe.Pointer {
	if size == 0 {
		return unsafe.Pointer(&zeroSizedAlloc)
	}
	lock(&gcMutex)
	lazyInit()

	gcTotalAlloc += uint64(size)
	gcMallocs++
	// size-class histogram for the OOM diagnostic (bucket boundaries in
	// bytes; last bucket is open-ended)
	{
		b := 0
		switch {
		case size > 16384:
			b = 6
		case size > 4096:
			b = 5
		case size > 1024:
			b = 4
		case size > 256:
			b = 3
		case size > 64:
			b = 2
		case size > 16:
			b = 1
		}
		oomHist[b]++
		oomHistBytes[b] += uint64(size)
	}

	neededBlocks := (size + (bytesPerBlock - 1)) / bytesPerBlock
	gcTotalBlocks += uint64(neededBlocks)

	// Continue looping until a run of free blocks has been found that fits the
	// requested size.
	index := nextAlloc
	segment := segmentForBlock(index)
	numFreeBlocks := uintptr(0)
	heapScanCount := uint8(0)
	for {
		if index == nextAlloc {
			if heapScanCount == 0 {
				heapScanCount = 1
			} else if heapScanCount == 1 {
				// The entire heap has been searched for free memory, but none
				// could be found. Run a garbage collection cycle to reclaim
				// free memory and try again.
				heapScanCount = 2
				var freeBytes uintptr
				if !GCDisabled {
					freeBytes = gc()
				}
				heapSize := heapUsableSize()
				if freeBytes < heapSize/3 {
					// Ensure there is at least 33% headroom.
					// This percentage was arbitrarily chosen, and may need to
					// be tuned in the future.
					if growHeapWithWorldStopped(neededBlocks * bytesPerBlock) {
						heapScanCount = 0
					}
				}
			} else {
				// Even after garbage collection, no free memory could be found.
				// Try to increase heap size.
				if growHeapWithWorldStopped(neededBlocks * bytesPerBlock) {
					// Success, the heap was increased in size. Try again with a
					// larger heap.
					heapScanCount = 0
				} else {
					// Unfortunately the heap could not be increased. This
					// happens on baremetal systems for example (where all
					// available RAM has already been dedicated to the heap).
					// Diagnostic: report the request and the fixed-window heap
					// state so an exhaustion root cause is visible on the
					// console (baremetal has no other heap-growth source).
					gcOOMDiag(neededBlocks * bytesPerBlock)
					gcPanic(c.Str("out of memory"))
				}
			}
		}

		// Wrap around the end of the heap.
		if index == segment.last {
			if index == endBlock {
				index = 0
			} else {
				index++
			}
			segment = segmentForBlock(index)
			// Reset numFreeBlocks as allocations cannot wrap.
			numFreeBlocks = 0
			// In rare cases, the initial heap might be so small that there are
			// no blocks at all. In this case, it's better to jump back to the
			// start of the loop and try again, until the GC realizes there is
			// no memory and grows the heap.
			// This can sometimes happen on WebAssembly, where the initial heap
			// is created by whatever is left on the last memory page.
			continue
		}

		// Is the block we're looking at free?
		if gcStateOfIn(segment, index) != blockStateFree {
			// This block is in use. Try again from this point.
			numFreeBlocks = 0
			step := uintptr(1)
			offset := index - segment.first
			states := gcStateByteOfIn(segment, index)
			if occupiedStates(uint64(states), 0x55) {
				step = blocksPerStateByte - offset%blocksPerStateByte
				// Read whole metadata words only at aligned addresses and
				// when all represented blocks belong to this segment.
				metadata := segment.metadata + offset/blocksPerStateByte
				if offset%blocksPerStateByte == 0 && metadata%8 == 0 && segment.last-index >= 32 &&
					occupiedStates(*(*uint64)(unsafe.Pointer(metadata)), 0x5555555555555555) {
					step = 32
				}
			}
			index = advanceAllocScan(index, segment.last, nextAlloc, step)
			continue
		}
		numFreeBlocks++
		index++

		// Are we finished?
		if numFreeBlocks == neededBlocks {
			// Found a big enough range of free blocks!
			nextAlloc = index
			thisAlloc := index - neededBlocks

			// Set the following blocks as being allocated.
			gcSetStateIn(segment, thisAlloc, blockStateHead)
			for i := thisAlloc + 1; i != nextAlloc; i++ {
				gcSetStateIn(segment, i, blockStateTail)
			}
			ret := c.Memset(unsafe.Pointer(gcAddressOfIn(segment, thisAlloc)), 0, size)
			hooks := finalizerHooks
			unlock(&gcMutex)
			if hooks != nil {
				hooks.schedule()
			}
			// Return a pointer to this allocation.
			return ret
		}
	}
}

func Realloc(ptr unsafe.Pointer, size uintptr) unsafe.Pointer {
	if ptr == nil || ptr == unsafe.Pointer(&zeroSizedAlloc) {
		return Alloc(size)
	}
	lock(&gcMutex)
	lazyInit()
	// Keep the metadata read within the allocator lock. A threaded collector
	// must also coordinate the subsequent copy and release with sweeping.
	ptrAddress := uintptr(ptr)
	endOfTailAddress := gcAddressOf(gcFindNext(blockFromAddr(ptrAddress)))
	unlock(&gcMutex)

	// this might be a few bytes longer than the original size of
	// ptr, because we align to full blocks of size bytesPerBlock
	oldSize := endOfTailAddress - ptrAddress
	if size <= oldSize {
		return ptr
	}

	newAlloc := Alloc(size)
	// newAlloc is a fresh allocation and cannot overlap ptr, so the
	// word-block memcpy is safe here.
	llgoMemcpy(newAlloc, ptr, oldSize)
	freeObject(ptr)

	return newAlloc
}

// Free releases an allocation owned by the runtime. Ordinary Go heap objects
// remain sweep-managed; this explicit path is used for scheduler roots such as
// retired Fiber and Asyncify stacks whose stale words would otherwise remain
// conservative roots until an arbitrary later collection.
func Free(ptr unsafe.Pointer) {
	if ptr == nil || ptr == unsafe.Pointer(&zeroSizedAlloc) {
		return
	}
	lock(&gcMutex)
	lazyInit()
	address := uintptr(ptr)
	if !isOnHeap(address) {
		unlock(&gcMutex)
		gcPanic(c.Str("gc: freeing pointer outside heap"))
		return
	}
	block := blockFromAddr(address)
	if gcStateOf(block) == blockStateFree {
		unlock(&gcMutex)
		return
	}
	head := gcFindHead(block)
	end := gcFindNext(head)
	for block = head; block < end; block++ {
		gcMarkFree(block)
	}
	gcFrees++
	gcFreedBlocks += uint64(end - head)
	if head < nextAlloc {
		nextAlloc = head
	}
	unlock(&gcMutex)
}

func freeObject(ptr unsafe.Pointer) {
	Free(ptr)
}

func GC() uintptr {
	lock(&gcMutex)
	freeBytes := gc()
	hooks := finalizerHooks
	unlockForGC(&gcMutex)
	if hooks != nil {
		hooks.schedule()
	}
	return freeBytes
}

// CollectBlocked, when set, reports that another hart owns the heap right now
// (HP core 1 running a posted job). The collector cannot stop that hart, so no
// cycle may start while it reports true. Nil means never blocked; only targets
// that run Go code on a second hart install it.
var CollectBlocked func() bool

// runGC performs a garbage collection cycle. It is the internal implementation
// of the runtime.GC() function. The difference is that it returns the number of
// free bytes in the heap after the GC is finished.
func gc() (freeBytes uintptr) {
	if gcDeferred {
		return 0
	}
	if CollectBlocked != nil && CollectBlocked() {
		return 0
	}
	lazyInit()
	if !gcStopWorld() {
		// In WASI threads, a pthread may be blocked in uninstrumented C code.
		// Leave all heap objects intact; allocation can continue in a new
		// libc arena until the host's shared-memory limit is reached.
		return 0
	}

	gcWorldSuspend()

	if gcDebug {
		println("running collection cycle...")
	}

	// Mark phase: mark all reachable objects, recursively.
	markHeads.reset()
	gcMarkReachable()

	finishMark()
	if hooks := finalizerHooks; hooks != nil {
		hooks.preserve()
	}
	markHeads.reset()

	// Sweep phase: free all non-marked objects and unmark marked objects for
	// the next collection cycle.
	freeBytes = sweep()
	gcNumGC++
	gcWorldResume()
	gcResumeWorld()

	return
}

// markRoots reads all pointers from start to end (exclusive) and if they look
// like a heap pointer and are unmarked, marks them and scans that object as
// well (recursively). The start and end parameters must be valid pointers and
// must be aligned.
func markRoots(start, end uintptr) {
	if start >= end {
		gcPanic(c.Str("gc: unexpected range to mark"))
	}
	if end-start < gcScanWordSize {
		return
	}
	for addr := start; addr <= end-gcScanWordSize; addr += gcScanWordSize {
		root := loadGCScanWord(addr)
		markRoot(root)
	}
}

// startMark starts the marking process on a root and all of its children.
func startMark(root uintptr) {
	var stack [markStackSize]uintptr
	stack[0] = root
	gcSetState(root, blockStateMark)
	stackLen := 1
	for stackLen > 0 {
		// Pop a block off of the stack.
		stackLen--
		block := stack[stackLen]

		segment := segmentForBlock(block)
		endBlock := gcFindNextIn(segment, block)
		markHeads.remember(block, endBlock)
		start, end := gcAddressOfIn(segment, block), gcAddressOfIn(segment, endBlock)

		for addr := start; addr != end; addr += gcScanWordSize {
			// Fiber buffers contain large zero-filled spans. On Memory32, skip
			// four null pointer words at once without skipping either half of
			// a nonzero Go/C pointer. Bound and align both loads inside the object.
			if gcScanZeroSpans && addr&7 == 0 && end-addr >= 16 &&
				*(*uint64)(unsafe.Pointer(addr)) == 0 &&
				*(*uint64)(unsafe.Pointer(addr + 8)) == 0 {
				addr += 16 - gcScanWordSize
				continue
			}
			// Load the word.
			word := loadGCScanWord(addr)
			if word == 0 {
				continue
			}

			referencedSegment := segmentForAddress(word)
			if referencedSegment == nil {
				// Not a heap pointer.
				continue
			}

			// Find the corresponding memory block.
			referencedBlock := referencedSegment.first + (word-referencedSegment.start)/bytesPerBlock

			if gcStateOfIn(referencedSegment, referencedBlock) == blockStateFree {
				// The to-be-marked object doesn't actually exist.
				// This is probably a false positive.
				continue
			}

			// Move to the block's head.
			referencedBlock = gcFindHeadForMark(referencedBlock)
			noteFinalizerReference(referencedBlock)

			if gcStateOfIn(referencedSegment, referencedBlock) == blockStateMark {
				// The block has already been marked by something else.
				continue
			}

			// Mark block.
			gcSetStateIn(referencedSegment, referencedBlock, blockStateMark)

			if stackLen == len(stack) {
				// The stack is full.
				// It is necessary to rescan all marked blocks once we are done.
				markStackOverflow = true
				if gcDebug {
					println("gc stack overflowed")
				}
				continue
			}

			// Push the pointer onto the stack to be scanned later.
			stack[stackLen] = referencedBlock
			stackLen++
		}
	}
}

// finishMark finishes the marking process by processing all stack overflows.
func finishMark() {
	for markStackOverflow {
		// Re-mark all blocks.
		markStackOverflow = false
		for segmentIndex := 0; segmentIndex < heapSegmentCount; segmentIndex++ {
			segment := &heapSegments[segmentIndex]
			for block := segment.first; block < segment.last; block++ {
				if (block-segment.first)%blocksPerStateByte == 0 && segment.last-block >= blocksPerStateByte {
					metadata := segment.metadata + (block-segment.first)/blocksPerStateByte
					if metadata&3 == 0 && segment.last-block >= blocksPerStateWord {
						states := *(*uint32)(unsafe.Pointer(metadata))
						if states&(states>>1)&(blockStateWordAllTails>>1) == 0 {
							block += blocksPerStateWord - 1
							continue
						}
					}
					stateByte := gcStateByteOfIn(segment, block)
					// A mark has both state bits set. Skip complete bytes with
					// no marked heads, including free space and object tails.
					if stateByte&(stateByte>>1)&(blockStateByteAllTails>>1) == 0 {
						block += blocksPerStateByte - 1
						continue
					}
				}
				if gcStateOfIn(segment, block) != blockStateMark {
					continue
				}
				startMark(block)
			}
		}
	}
}

// markRoot traces a pointer from a GC root.
func markRoot(root uintptr) {
	if isOnHeap(root) {
		block := blockFromAddr(root)
		if gcStateOf(block) == blockStateFree {
			// The to-be-marked object doesn't actually exist.
			// This could either be a dangling pointer (oops!) but most likely
			// just a false positive.
			return
		}
		head := gcFindHeadForMark(block)

		if gcStateOf(head) != blockStateMark {
			startMark(head)
		}
	}
}

// Sweep goes through all memory and frees unmarked
// It returns how many bytes are free in the heap after the sweep.
func sweep() (freeBytes uintptr) {
	freeCurrentObject := false
	var freed uint64

	for segmentIndex := 0; segmentIndex < heapSegmentCount; segmentIndex++ {
		segment := &heapSegments[segmentIndex]
		for block := segment.first; block < segment.last; block++ {
			// Free space and long object tails dominate grown heaps. Process
			// complete metadata bytes without decoding each two-bit state.
			if (block-segment.first)%blocksPerStateByte == 0 && segment.last-block >= blocksPerStateByte {
				metadata := segment.metadata + (block-segment.first)/blocksPerStateByte
				if metadata&3 == 0 && segment.last-block >= blocksPerStateWord {
					states := *(*uint32)(unsafe.Pointer(metadata))
					if states == 0 {
						freeBytes += blocksPerStateWord * bytesPerBlock
						block += blocksPerStateWord - 1
						continue
					}
					if states == blockStateWordAllTails {
						if freeCurrentObject {
							*(*uint32)(unsafe.Pointer(metadata)) = 0
							c.Memset(unsafe.Pointer(gcAddressOfIn(segment, block)), 0, blocksPerStateWord*bytesPerBlock)
							freed += blocksPerStateWord
						}
						block += blocksPerStateWord - 1
						continue
					}
				}
				stateByte := gcStateByteOfIn(segment, block)
				if stateByte == 0 {
					freeBytes += blocksPerStateByte * bytesPerBlock
					block += blocksPerStateByte - 1
					continue
				}
				if stateByte == blockStateByteAllTails {
					if freeCurrentObject {
						*(*byte)(unsafe.Pointer(segment.metadata + (block-segment.first)/blocksPerStateByte)) = 0
						c.Memset(unsafe.Pointer(gcAddressOfIn(segment, block)), 0, blocksPerStateByte*bytesPerBlock)
						freed += blocksPerStateByte
					}
					block += blocksPerStateByte - 1
					continue
				}
			}
			switch gcStateOfIn(segment, block) {
			case blockStateHead:
				// Unmarked head. Free it, including all tail blocks following it.
				gcMarkFreeIn(segment, block)
				freeCurrentObject = true
				gcFrees++
				freed++
			case blockStateTail:
				if freeCurrentObject {
					// This is a tail object following an unmarked head.
					// Free it now.
					gcMarkFreeIn(segment, block)
					freed++
				}
			case blockStateMark:
				// This is a marked object. The next tail blocks must not be freed,
				// but the mark bit must be removed so the next GC cycle will
				// collect this object if it is unreferenced then.
				gcUnmarkIn(segment, block)
				freeCurrentObject = false
			case blockStateFree:
				freeBytes += bytesPerBlock
			}
		}
	}
	gcFreedBlocks += freed
	freeBytes += uintptr(freed) * bytesPerBlock
	return
}

// growHeap tries to grow the heap size. It returns true if it succeeds, false
// otherwise.
func growHeap(minimum uintptr) bool {
	if segmentedHeap {
		if heapSegmentCount == maxHeapSegments {
			return false
		}
		start, end := newHeapSegment(minimum)
		return start != 0 && addHeapSegment(start, end)
	}
	oldHeapEnd := heapEnd
	oldMetadataStart := metadataStart
	oldMetadataSize := oldHeapEnd - uintptr(oldMetadataStart)
	newHeapEnd := gcGrowMemory(oldHeapEnd)
	if newHeapEnd <= oldHeapEnd {
		return false
	}

	heapEnd = newHeapEnd
	configureHeap()
	newMetadataSize := heapEnd - uintptr(metadataStart)
	if newMetadataSize < oldMetadataSize {
		gcPanic(c.Str("gc: metadata shrank while growing heap"))
	}
	// The old and new metadata ranges can overlap when the heap grows in
	// place, so this must stay a memmove. The word-block memmove allocates
	// nothing and never yields, which the heap-growth path requires.
	llgoMemmove(metadataStart, oldMetadataStart, oldMetadataSize)
	c.Memset(unsafe.Add(metadataStart, oldMetadataSize), 0, newMetadataSize-oldMetadataSize)
	return true
}

// growHeapWithWorldStopped prevents another worker from entering host code
// with an Emscripten heap view while WebAssembly.Memory grows. Emscripten
// refreshes JS typed-array views after a grow, but a view already in use by a
// different worker can otherwise observe the old buffer midway through a
// syscall/js operation. The world hooks are no-ops on single-worker and
// bare-metal targets.
func growHeapWithWorldStopped(minimum uintptr) bool {
	if segmentedHeap {
		// A new libc arena neither moves existing objects nor invalidates
		// Emscripten views. gcMutex already protects its metadata. Avoid a
		// second STW timeout after a collection blocked by a C call.
		return growHeap(minimum)
	}
	if !gcStopWorld() {
		return growHeap(minimum)
	}
	grew := growHeap(minimum)
	gcResumeWorld()
	return grew
}

//go:linkname gcIsrNest C.llgo_osal_isr_nest_get
func gcIsrNest() uintptr

//go:linkname getsp llgo.stackSave
func getsp() unsafe.Pointer
