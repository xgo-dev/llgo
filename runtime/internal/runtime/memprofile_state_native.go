//go:build llgo && !baremetal && !wasm && !llgo.noheapprofile

package runtime

// Keep the sampling countdown and random state in one native TLS access.
//
//llgointernal:tls
var memProfileState memProfileThreadState

func currentMemProfileState() *memProfileThreadState { return &memProfileState }
