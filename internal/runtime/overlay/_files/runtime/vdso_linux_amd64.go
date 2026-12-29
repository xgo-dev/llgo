//go:build llgo && linux && amd64 && !freestanding

package runtime

var vdsoLinuxVersion = vdsoVersionKey{version: "LINUX_2.6", verHash: 0x3ae75f6}

var vdsoSymbolKeys = [...]vdsoSymbolKey{
	{name: "__vdso_gettimeofday", symHash: 0x315ca59, gnuHash: 0xb01bca00, ptr: &vdsoGettimeofdaySym},
	{name: "__vdso_clock_gettime", symHash: 0xd35ec75, gnuHash: 0x6e43a318, ptr: &vdsoClockgettimeSym},
	{name: "__vdso_getrandom", symHash: 0x25425d, gnuHash: 0x84a559bf, ptr: &vdsoGetrandomSym},
}
