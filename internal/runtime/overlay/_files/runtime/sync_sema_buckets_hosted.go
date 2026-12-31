//go:build !embedded

package runtime

// Hosted targets keep the wider 64-bucket stripe for concurrency.
const syncTableBuckets = 64
