//go:build !llgo || !baremetal || !llgo.baremetal.fiber || nogc

package runtime

// Hosted and other baremetal targets compile no fiber helper objects.
const fiberLLGoFiles = ""
