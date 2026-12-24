//go:build llgo && unix && !darwin && !ios

package plugin

// RTLD_NOW (0x2) | RTLD_GLOBAL (0x100) on Linux and BSD Unix targets.
const rtldNowGlobal = 0x2 | 0x100
