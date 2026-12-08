//go:build arm64 && !baremetal && go1.27

package cpu

func llgoArchSIMDFeatures() uint64 {
	if ARM64.HasPMULL {
		return 1 << 19
	}
	return 0
}
