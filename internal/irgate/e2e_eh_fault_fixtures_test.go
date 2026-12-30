package irgate_test

const ehFaultNativeFixturesC = `#include <stdint.h>

unsigned char llgo_test_frameless_leaf(const unsigned char *p) { return *p; }
uintptr_t llgo_test_frameless_leaf_addr(void) { return (uintptr_t)&llgo_test_frameless_leaf; }

extern void llgo_test_go_catch_cb(int mode);

#if defined(__aarch64__)
#if defined(__APPLE__)
#define LLGO_ASM_SYM(x) "_" #x
#define LLGO_ASM_TYPE(x) ""
#define LLGO_ASM_SIZE(x) ""
#else
#define LLGO_ASM_SYM(x) #x
#define LLGO_ASM_TYPE(x) ".type " #x ",@function\n"
#define LLGO_ASM_SIZE(x) ".size " #x ", . - " #x "\n"
#endif

// Stack-allocating, callee-saved-spilling arm64 leaf WITHOUT spilling x30:
// adjusts SP by 64B, spills and clobbers x19/x21/d8/d9, keeps return address in x30.
__asm__(
	".text\n"
	".p2align 2\n"
	".globl " LLGO_ASM_SYM(llgo_test_stack_alloc_leaf) "\n"
	LLGO_ASM_TYPE(llgo_test_stack_alloc_leaf)
	LLGO_ASM_SYM(llgo_test_stack_alloc_leaf) ":\n"
	".cfi_startproc\n"
	"sub sp, sp, #64\n"
	".cfi_def_cfa_offset 64\n"
	"stp x19, x21, [sp, #48]\n"
	".cfi_offset 19, -16\n"
	".cfi_offset 21, -8\n"
	"stp d8, d9, [sp, #32]\n"
	".cfi_offset 72, -32\n"
	".cfi_offset 73, -24\n"
	"mov x19, #0xdead\n"
	"mov x21, #0xbeef\n"
	"fmov d8, xzr\n"
	"fmov d9, xzr\n"
	"ldrb w0, [x0]\n"
	"ldp d8, d9, [sp, #32]\n"
	"ldp x19, x21, [sp, #48]\n"
	"add sp, sp, #64\n"
	"ret\n"
	".cfi_endproc\n"
	LLGO_ASM_SIZE(llgo_test_stack_alloc_leaf)
);

// SP-relative native caller (-fomit-frame-pointer style: does NOT set up x29,
// saves x30 strictly relative to SP, and calls fn(p) indirectly).
__asm__(
	".text\n"
	".p2align 2\n"
	".globl " LLGO_ASM_SYM(llgo_test_sp_rel_caller) "\n"
	LLGO_ASM_TYPE(llgo_test_sp_rel_caller)
	LLGO_ASM_SYM(llgo_test_sp_rel_caller) ":\n"
	".cfi_startproc\n"
	"sub sp, sp, #32\n"
	".cfi_def_cfa_offset 32\n"
	"str x30, [sp, #24]\n"
	".cfi_offset 30, -8\n"
	"mov x9, x0\n"
	"mov x0, x1\n"
	"blr x9\n"
	"ldr x30, [sp, #24]\n"
	"add sp, sp, #32\n"
	"ret\n"
	".cfi_endproc\n"
	LLGO_ASM_SIZE(llgo_test_sp_rel_caller)
);

#if defined(__APPLE__)
// Darwin arm64 128-byte red-zone leaf (does NOT adjust SP; spills x19/x21/d8/d9
// into [sp-32, sp) inside the ABI red zone, clobbers them, and faults on [x0]).
__asm__(
	".text\n"
	".p2align 2\n"
	".globl " LLGO_ASM_SYM(llgo_test_redzone_leaf) "\n"
	LLGO_ASM_SYM(llgo_test_redzone_leaf) ":\n"
	".cfi_startproc\n"
	"stp x19, x21, [sp, #-16]\n"
	".cfi_offset 19, -16\n"
	".cfi_offset 21, -8\n"
	"stp d8, d9, [sp, #-32]\n"
	".cfi_offset 72, -32\n"
	".cfi_offset 73, -24\n"
	"mov x19, #0xdead\n"
	"mov x21, #0xbeef\n"
	"fmov d8, xzr\n"
	"fmov d9, xzr\n"
	"ldrb w0, [x0]\n"
	"ldp d8, d9, [sp, #-32]\n"
	"ldp x19, x21, [sp, #-16]\n"
	"ret\n"
	".cfi_endproc\n"
);
extern unsigned char llgo_test_redzone_leaf(const unsigned char *p);
#endif

// Hardware callee-saved register sentinel harness: loads independent compile-time
// constants into x19, x21, d8, d9, calls llgo_test_go_catch_cb(mode), and checks
// live x19, x21, d8, d9 against independent constants upon return. Returns 0 on
// exact restoration or a non-zero corruption bitmask (bit0=x19, bit1=x21, bit2=d8, bit3=d9).
__asm__(
	".text\n"
	".p2align 2\n"
	".globl " LLGO_ASM_SYM(llgo_test_run_with_sentinels) "\n"
	LLGO_ASM_TYPE(llgo_test_run_with_sentinels)
	LLGO_ASM_SYM(llgo_test_run_with_sentinels) ":\n"
	".cfi_startproc\n"
	"sub sp, sp, #64\n"
	".cfi_def_cfa_offset 64\n"
	"stp x29, x30, [sp, #48]\n"
	".cfi_offset 29, -16\n"
	".cfi_offset 30, -8\n"
	"add x29, sp, #48\n"
	".cfi_def_cfa 29, 16\n"
	"stp x19, x21, [sp, #32]\n"
	".cfi_offset 19, -32\n"
	".cfi_offset 21, -24\n"
	"stp d8, d9, [sp, #16]\n"
	".cfi_offset 72, -48\n"
	".cfi_offset 73, -40\n"
	// Load sentinel constants into x19, x21, d8, d9.
	"movz x19, #0x7788\n"
	"movk x19, #0x5566, lsl #16\n"
	"movk x19, #0x3344, lsl #32\n"
	"movk x19, #0x1122, lsl #48\n"
	"movz x21, #0xff01\n"
	"movk x21, #0xddee, lsl #16\n"
	"movk x21, #0xbbcc, lsl #32\n"
	"movk x21, #0x99aa, lsl #48\n"
	"movz x9, #0x400a, lsl #48\n"
	"fmov d8, x9\n"
	"movz x10, #0x401f, lsl #48\n"
	"fmov d9, x10\n"
	"bl " LLGO_ASM_SYM(llgo_test_go_catch_cb) "\n"
	// Reconstruct independent expected constants and verify live hardware regs.
	"mov x0, #0\n"
	"movz x9, #0x7788\n"
	"movk x9, #0x5566, lsl #16\n"
	"movk x9, #0x3344, lsl #32\n"
	"movk x9, #0x1122, lsl #48\n"
	"cmp x19, x9\n"
	"b.eq 1f\n"
	"orr x0, x0, #1\n"
	"1:\n"
	"movz x9, #0xff01\n"
	"movk x9, #0xddee, lsl #16\n"
	"movk x9, #0xbbcc, lsl #32\n"
	"movk x9, #0x99aa, lsl #48\n"
	"cmp x21, x9\n"
	"b.eq 2f\n"
	"orr x0, x0, #2\n"
	"2:\n"
	"fmov x11, d8\n"
	"movz x9, #0x400a, lsl #48\n"
	"cmp x11, x9\n"
	"b.eq 3f\n"
	"orr x0, x0, #4\n"
	"3:\n"
	"fmov x11, d9\n"
	"movz x9, #0x401f, lsl #48\n"
	"cmp x11, x9\n"
	"b.eq 4f\n"
	"orr x0, x0, #8\n"
	"4:\n"
	"ldp d8, d9, [sp, #16]\n"
	"ldp x19, x21, [sp, #32]\n"
	"ldp x29, x30, [sp, #48]\n"
	"add sp, sp, #64\n"
	"ret\n"
	".cfi_endproc\n"
	LLGO_ASM_SIZE(llgo_test_run_with_sentinels)
);

extern unsigned char llgo_test_stack_alloc_leaf(const unsigned char *p);
extern unsigned char llgo_test_sp_rel_caller(unsigned char (*fn)(const unsigned char *), const unsigned char *p);
extern uint64_t llgo_test_run_with_sentinels(int mode);
#else
__attribute__((noinline)) unsigned char llgo_test_stack_alloc_leaf(const unsigned char *p) {
	volatile unsigned char buf[64];
	buf[0] = 0x5a;
	return buf[0] ^ *p;
}
__attribute__((noinline)) unsigned char llgo_test_sp_rel_caller(unsigned char (*fn)(const unsigned char *), const unsigned char *p) {
	unsigned char r = fn(p);
	__asm__ volatile("" : "+r"(r) : : "memory");
	return (unsigned char)(r ^ 0x55);
}
uint64_t llgo_test_run_with_sentinels(int mode) {
	llgo_test_go_catch_cb(mode);
	return 0;
}
#endif

unsigned char llgo_test_call_stack_alloc_leaf(const unsigned char *p) {
	return llgo_test_sp_rel_caller(&llgo_test_stack_alloc_leaf, p);
}
uintptr_t llgo_test_stack_alloc_leaf_addr(void) { return (uintptr_t)&llgo_test_stack_alloc_leaf; }
uintptr_t llgo_test_sp_rel_caller_addr(void) { return (uintptr_t)&llgo_test_sp_rel_caller; }

#if defined(__aarch64__) && defined(__APPLE__)
unsigned char llgo_test_call_redzone_leaf(const unsigned char *p) {
	return llgo_test_sp_rel_caller(&llgo_test_redzone_leaf, p);
}
uintptr_t llgo_test_redzone_leaf_addr(void) { return (uintptr_t)&llgo_test_redzone_leaf; }
#else
unsigned char llgo_test_call_redzone_leaf(const unsigned char *p) {
	return llgo_test_call_stack_alloc_leaf(p);
}
uintptr_t llgo_test_redzone_leaf_addr(void) { return 0; }
#endif
`

const ehFaultDeferCallersFixtureGo = `package main

import (
	"fmt"
	"iter"
	"runtime"
	"runtime/debug"
	"strings"
	"unsafe"
)

var (
	faultHelperSink byte
	faultSink       byte
)

//go:noinline
func faultNoopHelper(v byte) byte {
	faultHelperSink ^= v
	return v
}

//go:noinline
func hardwareFaultNonLeafSite(addr uintptr) byte {
	// Side-effecting noinline call AFTER the load keeps a real frame live
	// across the faulting instruction at both -O0 and -O2 on arm64 and amd64.
	v := *(*byte)(unsafe.Pointer(addr))
	return faultNoopHelper(v)
}

//go:noinline
func triggerHardwareFaultLeaf(addr uintptr) byte {
	// Leaf load deliberately exercises x86_64 -O2 shrink-wrapping (rsp%16==8
	// entering runtime.rtPanicFault) and arm64 leaf fault handling.
	return *(*byte)(unsafe.Pointer(addr))
}

// Hardware fault defer-before-recover traces inside iter.Pull must drop
// runtime.rtPanicFault identically across default PCLN, unstripped
// -pclntab=none, and stripped -s -w, while keeping the faulting user frame
// intact (proving skip=4 never over-skips) and realigning misaligned SP on
// shrink-wrapped x86_64 -O2 leaf faults.
func testHardwareFaultDeferCallers() (int, int) {
	if !supportsHardwareFault() {
		return 0, 0
	}
	runFaultCase := func(label string, wantSiteName string, doFault func(uintptr) byte) int {
		var n int
		var recovered any
		var sawSite bool
		var hasSyms bool
		next, stop := iter.Pull(func(yield func(int) bool) {
			old := debug.SetPanicOnFault(true)
			defer debug.SetPanicOnFault(old)
			defer func() {
				var pcs [64]uintptr
				n = runtime.Callers(1, pcs[:])
				frames := runtime.CallersFrames(pcs[:n])
				for {
					fr, more := frames.Next()
					if fr.Function != "" {
						hasSyms = true
					}
					if strings.Contains(fr.Function, "rtPanicFault") || strings.Contains(fr.Function, "ehRaiseFaultVal") {
						panic(fmt.Sprintf("8 %s fault trace leaked internal trampoline %q", label, fr.Function))
					}
					if wantSiteName != "" && strings.Contains(fr.Function, wantSiteName) {
						sawSite = true
					}
					if !more {
						break
					}
				}
				recovered = recover()
			}()
			if !yield(1) {
				return
			}
			badAddr := uintptr(0x1000)
			faultSink = doFault(badAddr)
		})
		if v, ok := next(); !ok || v != 1 {
			panic(fmt.Sprintf("8 %s iter.Pull first yield got (%d,%v)", label, v, ok))
		}
		if _, ok := next(); ok {
			panic(fmt.Sprintf("8 %s iter.Pull unexpectedly continued after recovered fault", label))
		}
		stop()
		if recovered == nil || n < 3 {
			panic(fmt.Sprintf("8 %s hardware fault defer got recovered=%v n=%d", label, recovered, n))
		}
		if wantSiteName != "" && hasSyms && !sawSite {
			panic(fmt.Sprintf("8 %s fault trace over-skipped faulting frame %q (n=%d)", label, wantSiteName, n))
		}
		return n
	}

	nonLeafN := runFaultCase("nonleaf", "hardwareFaultNonLeafSite", hardwareFaultNonLeafSite)
	leafN := runFaultCase("leaf", "", triggerHardwareFaultLeaf)
	return nonLeafN, leafN
}
`
