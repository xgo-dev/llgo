//go:build embedded

package runtime

// Embedded targets keep fewer striped semaphore buckets to reduce static .bss;
// the buckets are only lock-striping, so correctness is unaffected.
const syncTableBuckets = 16
