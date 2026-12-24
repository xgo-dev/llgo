//go:build llgo && unix && !darwin && !ios

package plugin

// RTLD_NOW (0x2) | RTLD_GLOBAL (0x100) for non-Darwin Unix targets
// selected by `llgo && unix && !darwin && !ios`.
const rtldNowGlobal = 0x2 | 0x100
