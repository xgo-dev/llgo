//go:build !baremetal

package runtime

import (
	"unsafe"

	"github.com/xgo-dev/llgo/runtime/internal/sync/atomic"
)

type memProfileSampleCounter struct {
	_     memProfileAlignment
	value uint64
}

type memProfileBucketHead = unsafe.Pointer

func memProfileAddN(p *memProfileSampleCounter, n uint64) {
	atomic.Add(&p.value, n)
}

func memProfileLoadObjects(p *memProfileSampleCounter) uint64 {
	return atomic.Load(&p.value)
}

func memProfileLoadStackBucket(p *memProfileBucketHead) *memStackBucket {
	return (*memStackBucket)(atomic.Load(p))
}

func memProfileStoreStackBucket(p *memProfileBucketHead, b *memStackBucket) {
	atomic.Store(p, unsafe.Pointer(b))
}
