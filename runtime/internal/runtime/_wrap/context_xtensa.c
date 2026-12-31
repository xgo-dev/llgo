/* Fiber context switch for Xtensa windowed-ABI baremetal targets (ESP32-S3).
 *
 * The Xtensa windowed ABI keeps live registers in rotating physical windows
 * rather than a flat register file, so a fiber switch has to flush every
 * occupied window to its own stack before changing the stack pointer. The
 * switch follows the sequence used by TinyGo's Xtensa task support (see
 * LICENSES/TinyGo-BSD-3-Clause.txt):
 *
 *   1. Mask interrupts (rsil a4, 3) and save the old PS in the swap frame.
 *   2. Recursively call4 a tiny helper 15 times: with 64 address registers
 *      (16 panes of 4), the hardware window-overflow mechanism then spills
 *      every other pane to its stack, leaving WindowStart == 1 << WindowBase.
 *   3. Save a0 (return address + caller window size bits) in the frame, store
 *      the outgoing sp into from->sp, load the incoming sp from to->sp and
 *      restore a0 from [sp].
 *   4. Reset WINDOWSTART to the new window, restore PS and execute retw.n.
 *      The window-underflow exception reloads a0-a3 from [sp-16..sp-4].
 *
 * A fresh fiber's frame is therefore built like the frame of a call4 into
 * llgoFiberStartTask:
 *
 *   frame+0:  a0 (bottommost, 0)
 *   frame+4:  a1 (startTask's stack pointer = frame+32)
 *   frame+8:  a2 (entry argument)
 *   frame+12: a3 (Go entry point)
 *   frame+16: locals[0] = encoded llgoFiberStartTask return address
 *             (ctx.sp points here; llgoFiberSwap loads a0 from [sp])
 *
 * llgoFiberStartTask runs after the underflow with a1 = top, a2 = arg and
 * a3 = entry, and enters the Go entry with callx4 after moving the argument
 * into a6 (call4 shifts the window by four, so caller a6 becomes callee a2).
 *
 * Stack-overflow guard
 *
 * The Go side stores stackLo/stackHi in baremetalFiberContext (sp@0,
 * stackLo@4, stackHi@8) and plants fiberStackCanary at the floor word. Before
 * touching the stack, llgoFiberSwap checks the canary and requires the live
 * sp to leave llgoFiberGuardMargin bytes above stackLo: that margin covers
 * the 32-byte swap frame, the 15-level call4 spill (240 bytes), the 16-byte
 * ABI spill area below sp and the 4-byte canary word. A failure runs
 * llgoFiberStackOverflow on the target context's stack, mirroring the RV32
 * backend.
 */

#include <stdint.h>

#define llgoFiberStr2(x) #x
#define llgoFiberStr(x) llgoFiberStr2(x)
#define llgoFiberStackCanary 0x5afec0de

#define llgoFiberFrameSize 32
#define llgoFiberGuardMargin 304

_Static_assert(llgoFiberGuardMargin == 304, "swap guard margin must cover the Xtensa window spill");
_Static_assert(llgoFiberFrameSize == 32, "swap frame must stay 32 bytes");

extern int _write(int fd, const void *buf, unsigned int len);
/* Weak: libc variants that do not export the stdout global still link. An
 * unresolved weak symbol has address 0, so llgoFlushStdout tests the symbol
 * address before loading the FILE* (testing the value alone compiles to a
 * load from address 0). */
extern void *stdout __attribute__((weak));
extern int fflush(void *streams);
extern void exit(int status) __attribute__((noreturn));

static void llgoFlushStdout(void)
{
    if (&stdout != 0 && stdout != 0)
        fflush(stdout);
}

extern void *llgoFiberGoStart(void *arg);
extern void *llgoFiberMainStart(void *arg);

void *llgoFiberGStartAddr(void)
{
    return (void *)llgoFiberGoStart;
}

void *llgoFiberMainStartAddr(void)
{
    return (void *)llgoFiberMainStart;
}

/* Park the core forever with interrupts masked. RunMain calls this after
 * main.main returns; the watchdogs were disarmed at startup, so a plain
 * masked spin is safe. */
__attribute__((noreturn)) void llgo_rt_halt(void)
{
    __asm__ volatile("rsil a2, 15\n"
                     "1: j 1b\n");
    __builtin_unreachable();
}

/* Entry stub for a fresh fiber: the underflow reloaded a0-a3 from the
 * initial frame, so a1 is the fiber's stack top, a2 is the entry argument
 * and a3 is the Go entry point. callx4 shifts the window by four: move the
 * argument to a6 (callee a2) and provide a5 (callee a1 = stack pointer). */
__attribute__((naked)) void llgoFiberStartTask(void)
{
    __asm__ volatile(
        "j .Lstart_code\n"
        ".literal_position\n"
        ".align 4\n"
        ".Lhalt_addr:\n"
        ".long llgo_rt_halt\n"
        ".Lstart_code:\n"
        "mov.n a5, a1\n"
        "mov.n a6, a2\n"
        "callx4 a3\n"
        "mov.n a5, a1\n"
        "l32r a4, .Lhalt_addr\n"
        "callx4 a4\n"
        "1: j 1b\n");
}

/* Address of llgoFiberStartTask with the caller-window size bits set as if
 * the stub had been called with call4 (the top two bits of a0 encode the
 * caller's window increment). */
unsigned int llgoFiberStartAddr(void)
{
    uintptr_t a = (uintptr_t)&llgoFiberStartTask;
    return (unsigned int)((a & ~(uintptr_t)(3u << 30)) | (uintptr_t)(1u << 30));
}

__attribute__((naked)) void llgoFiberSwap(unsigned int *from, unsigned int *to)
{
    __asm__ volatile(
        "j .Lswap_code\n"
        ".literal_position\n"
        ".align 4\n"
        ".Loverflow_handler:\n"
        ".long llgoFiberStackOverflow\n"
        ".Lcanary:\n"
        ".long " llgoFiberStr(llgoFiberStackCanary) "\n"
        ".Lswap_code:\n"
        // Before `entry` the window has not rotated yet (Xtensa rotates the
        // window in ENTRY, using PS.CALLINC), so the call8 arguments are
        // still in the caller's a10/a11 and the return address in a8.
        // Use only registers in the call8 clobbered a8-a15 set as scratch;
        // a2-a7 belong to the caller and must survive the guard.
        "l32i a12, a10, 4\n"         // a12 = from->stackLo
        "beqz a12, .Lguard_ok\n"
        "l32i a13, a12, 0\n"         // floor word
        "beqz a13, .Lcanary_ok\n"    // zero means no canary was planted
        "l32r a14, .Lcanary\n"
        "bne a13, a14, .Loverflow\n"
        ".Lcanary_ok:\n"
        "addmi a13, a12, 256\n"
        "addi a13, a13, " llgoFiberStr(llgoFiberGuardMargin - 256) "\n"
        "bltu a1, a13, .Loverflow\n"
        ".Lguard_ok:\n"
        "entry a1, 32\n"
        "rsil a4, 3\n"
        "s32i a4, a1, 4\n"
        // Flush all other register windows to the stack.
        "mov.n a5, a1\n"           // callee a1 = our sp
        "movi a6, 15\n"
        "call4 .Lspill_windows\n"
        "l32i a4, a1, 4\n"           // saved PS
        "s32i.n a0, a1, 0\n"         // save a0 (return addr + window bits)
        "s32i.n a1, a2, 0\n"         // from->sp = current sp
        "l32i.n a6, a3, 0\n"         // a6 = to->sp
        "mov.n a1, a6\n"             // switch to the incoming stack
        "l32i.n a0, a1, 0\n"         // a0 = incoming frame's return address
        "rsr a6, windowbase\n"
        "movi a5, 1\n"
        "ssl a6\n"
        "sll a5, a5\n"               // a5 = 1 << WindowBase
        "wsr a5, windowstart\n"
        "rsync\n"
        "wsr.ps a4\n"
        "rsync\n"
        "retw.n\n"
        ".Loverflow:\n"
        // Pre-entry window: to is in a11, from in a10. Run the report on
        // the target context's stack with a call4 into the C handler.
        "l32i a1, a11, 0\n"
        "mov.n a5, a1\n"
        "mov.n a6, a10\n"
        "l32r a3, .Loverflow_handler\n"
        "callx4 a3\n"
        "1: j 1b\n"
        // Recursive call4 helper that forces the hardware window-overflow
        // mechanism to save every occupied pane (a2 = remaining depth).
        ".balign 4\n"
        ".Lspill_windows:\n"
        "entry a1, 16\n"
        "beqz a2, .Lspill_done\n"
        "addi a2, a2, -1\n"
        "mov a6, a2\n"
        "mov.n a5, a1\n"           // callee a1 = our sp
        "call4 .Lspill_windows\n"
        ".Lspill_done:\n"
        "retw.n\n");
}

/* Terminal path of the swap guard: report the overflow through the device
 * console and exit. There is no traceback. */
void llgoFiberStackOverflow(unsigned int *from)
{
    static const char msg[] = "fatal error: goroutine stack overflow\n";
    long sp;
    __asm__ volatile("mov %0, a1" : "=r"(sp));
    long stackLo = (long)from[1];
    long floor = *(long *)stackLo;
    char buf[220];
    int n = 0;
    const char hex[] = "0123456789abcdef";
    buf[n++] = '['; buf[n++] = 'c'; buf[n++] = ']'; buf[n++] = ' ';
    const char *labels[6] = {"from=", " w0=", " sp=", " lo=", " hi=", " can="};
    long vals[6] = {(long)from, (long)from[0], sp, stackLo, (long)from[2], floor};
    for (int k = 0; k < 6; k++) {
        const char *l = labels[k];
        while (*l)
            buf[n++] = *l++;
        long v = vals[k];
        for (int i = 7; i >= 0; i--)
            buf[n++] = hex[(v >> (i * 4)) & 0xf];
        buf[n++] = ' ';
    }
    buf[n++] = '\n';
    llgoFlushStdout();
    _write(2, buf, n);
    llgoFlushStdout();
    _write(2, msg, sizeof msg - 1);
    exit(2);
    __builtin_unreachable();
}
