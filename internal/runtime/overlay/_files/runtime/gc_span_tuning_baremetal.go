//go:build llgo && embedded && !gc_nogc

package runtime

// gcCompactSmallSpanBytes selects the compact small-object span size for
// classes 0..17 on bare-metal heaps. Native heaps retain the 16 KiB span.
const gcCompactSmallSpanBytes uintptr = 4096
