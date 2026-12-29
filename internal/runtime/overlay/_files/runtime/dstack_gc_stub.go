//go:build llgo && embedded && gc_nogc && !sched_none

package runtime

//go:nosplit
//go:nowritebarrierrec
func gcScanDStackFrames(top *dstackFrame) { _ = top }

//go:nosplit
//go:nowritebarrierrec
func gcScanDStackMain() {}
