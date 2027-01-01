package main

/*
#include <stdint.h>
extern intptr_t llgo_debug_inline_opaque(intptr_t value);
*/
import "C"

// A volatile host side effect keeps the leaf's call alive even under full
// LTO. A write-only Go global can legally disappear with its entire call.
// Keep CGo in its own file so inline.go preserves exact pure-Go DWARF lines.
func inlineOpaque(value int) int {
	return int(C.llgo_debug_inline_opaque(C.intptr_t(value)))
}
