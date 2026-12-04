//go:build !darwin && !linux && !wasm && !windows && !baremetal

package runtime

func newRandProcessSeed() uint64 {
	return fallbackProcessSeed()
}
