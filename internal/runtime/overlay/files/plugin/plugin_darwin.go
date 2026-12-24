//go:build llgo && (darwin || ios)

package plugin

// RTLD_NOW (0x2) | RTLD_GLOBAL (0x8) on Darwin/iOS.
const rtldNowGlobal = 0x2 | 0x8
