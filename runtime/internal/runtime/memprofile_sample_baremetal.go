//go:build baremetal

package runtime

import "unsafe"

type memProfileSampleCounter = uintptr
type memProfileBucketHead = unsafe.Pointer

func memProfileAddN(p *memProfileSampleCounter, n uint64) {
	*p += uintptr(n)
}

func memProfileLoadObjects(p *memProfileSampleCounter) uint64 {
	return uint64(*p)
}

func memProfileLoadStackBucket(p *memProfileBucketHead) *memStackBucket {
	return (*memStackBucket)(*p)
}

func memProfileStoreStackBucket(p *memProfileBucketHead, b *memStackBucket) {
	*p = unsafe.Pointer(b)
}
