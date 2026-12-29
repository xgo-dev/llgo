//go:build llgo && linux && arm64 && !freestanding

package runtime

var vdsoLinuxVersion = vdsoVersionKey{version: "LINUX_2.6.39", verHash: 0x75fcb89}

var vdsoSymbolKeys = [...]vdsoSymbolKey{
	{name: "__kernel_clock_gettime", symHash: 0xb0cd725, gnuHash: 0xdfa941fd, ptr: &vdsoClockgettimeSym},
	{name: "__kernel_getrandom", symHash: 0x9800c0d, gnuHash: 0x540d4e24, ptr: &vdsoGetrandomSym},
}
