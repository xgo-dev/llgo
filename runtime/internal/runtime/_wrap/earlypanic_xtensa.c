/*
 * Early panic/fault diagnostics for the ESP32-S3 (Xtensa LX7) baremetal
 * targets: a console writer and the exception-vector fault entry, both
 * usable before any runtime service exists - no stdio, no allocator, no
 * locks, no interrupt setup.
 *
 * Why the console is the device file's polled writer: the S3 console tees
 * every byte to USB-Serial/JTAG EP1 (64-byte packets, room flag EP1_CONF
 * bit 1) and to UART0, and only starts a USB packet on wr_done. The device
 * file (targets/device/esp/esp32s3.c) already implements exactly that
 * sequence in esp_usb_push, so llgo_early_write forwards to its exported
 * wrapper llgo_early_s3_console_write instead of duplicating the register
 * dance or touching stdio. Each call ends flushed, so report fragments
 * stream out line by line.
 *
 * Why an asm entry instead of a chained trap handler: Xtensa has no mtvec
 * CSR to chain. The device file's exception vectors
 * (targets/device/esp/esp32s3.S) dispatch unhandled user/kernel/double
 * exceptions to the weak symbol llgo_early_xtensa_fault; this object
 * provides the strong definition. The entry:
 *
 *   1. bails to a masked halt when a report is already running (reentry),
 *   2. snapshots EXCCAUSE, EXCVADDR, EPC1, PS and the fault-time sp from
 *      a1 into a static capture record,
 *   3. resets the windowed-ABI register file to a single valid window and
 *      clears PS.EXCM while setting PS.INTLEVEL=15, PS.UM=0, PS.WOE=1, so
 *      ordinary compiled code can run with WOE and window-overflow working
 *      while all interrupts stay masked,
 *   4. switches to a dedicated emergency stack (the faulting stack may be
 *      the corrupted thing), seeds the window-spill header at [sp-12] with
 *      that stack pointer so a later window-overflow vector can spill this
 *      synthetic window, and calls the C wrapper, which calls the Go
 *      export llgoEarlyFaultReport (earlypanic_xtensa.go) to print the
 *      fault line, the scanned call chain and the parked goroutines,
 *   5. parks the core with interrupts masked.
 *
 * Running the report with PS.UM=0 means a fault inside the report is
 * delivered to the kernel exception vector, whose early entry sees the
 * reentry flag and halts instead of looping.
 *
 * Host-side symbolization of the reported PCs:
 *
 *   llvm-symbolizer --obj=app.elf 0x4200a246
 *
 * See earlypanic_baremetal.go for the shared Go-side report formatting.
 */

#include <stdint.h>

/* Mirrored by captureRecord in earlypanic_xtensa.go. */
struct llgo_early_xtensa_capture {
    uint32_t exccause;
    uint32_t excvaddr;
    uint32_t epc1;
    uint32_t ps;
    uint32_t sp;
};

__attribute__((used)) static struct llgo_early_xtensa_capture llgo_early_capture;
__attribute__((used)) static uint32_t llgo_early_reporting;
__attribute__((used, aligned(16))) static uint8_t llgo_early_emergency_stack[4096];

/* Polled console writer implemented in targets/device/esp/esp32s3.c. */
extern void llgo_early_s3_console_write(const char *s, unsigned int n);

/* Exported by earlypanic_xtensa.go. */
extern void *llgoEarlyFaultReport(void *cap);

void llgo_early_write(const char *s, uint32_t n)
{
    if (n == 0) {
        return;
    }
    llgo_early_s3_console_write(s, n);
}

/* Normal windowed-ABI C wrapper; the asm entry calls this via callx8. */
void llgo_early_xtensa_report(void *cap)
{
    llgoEarlyFaultReport(cap);
}

__asm__(
    ".section .iram.llgo_early_xtensa_fault,\"ax\",@progbits\n"
    ".align 4\n"
    ".literal_position\n"
    ".Learly_capture_addr:\n"
    "  .long llgo_early_capture\n"
    ".Learly_reporting_addr:\n"
    "  .long llgo_early_reporting\n"
    ".Learly_stack_addr:\n"
    "  .long llgo_early_emergency_stack + 4080\n"
    ".Learly_report_addr:\n"
    "  .long llgo_early_xtensa_report\n"
    ".global llgo_early_xtensa_fault\n"
    ".type llgo_early_xtensa_fault,@function\n"
    "llgo_early_xtensa_fault:\n"
    /* Reentry guard: a fault inside the report parks instead of looping. */
    "  l32r a3, .Learly_reporting_addr\n"
    "  l32i a4, a3, 0\n"
    "  bnez a4, .Learly_halt\n"
    "  movi a4, 1\n"
    "  s32i a4, a3, 0\n"
    /* Snapshot the fault state before touching anything else. */
    "  l32r a3, .Learly_capture_addr\n"
    "  rsr a2, EXCCAUSE\n"
    "  s32i a2, a3, 0\n"
    "  rsr a2, EXCVADDR\n"
    "  s32i a2, a3, 4\n"
    "  rsr a2, EPC1\n"
    "  s32i a2, a3, 8\n"
    "  rsr a2, PS\n"
    "  s32i a2, a3, 12\n"
    "  s32i a1, a3, 16\n"
    /* Clear PS.WOE, then reset WindowStart to the current window only. */
    "  rsr.ps a2\n"
    "  movi a3, 1\n"
    "  slli a3, a3, 18\n"
    "  and a3, a2, a3\n"
    "  xor a2, a2, a3\n"
    "  wsr.ps a2\n"
    "  rsync\n"
    "  rsr.windowbase a2\n"
    "  ssl a2\n"
    "  movi a2, 1\n"
    "  sll a2, a2\n"
    "  wsr.windowstart a2\n"
    "  rsync\n"
    /* PS: INTLEVEL=15, UM=0, EXCM=0, OWB=0, WOE=1. */
    "  movi a2, 15\n"
    "  movi a3, 1\n"
    "  slli a3, a3, 18\n"
    "  or a2, a2, a3\n"
    "  wsr.ps a2\n"
    "  rsync\n"
    /* Incoming emergency stack. Xtensa's window-overflow/underflow
     * vectors reload the saved caller stack pointer from [sp-12]; this
     * synthetic frame never ran ENTRY, so seed that slot with its own sp.
     * Without it the vector uses a zero pointer and the first deep report
     * call faults while spilling a4-a7. */
    "  l32r a1, .Learly_stack_addr\n"
    "  addi a2, a1, -12\n"
    "  s32i a1, a2, 0\n"
    "  l32r a10, .Learly_capture_addr\n"
    "  l32r a8, .Learly_report_addr\n"
    "  callx8 a8\n"
    ".Learly_halt:\n"
    "  rsil a2, 15\n"
    "1:\n"
    "  waiti 0\n"
    "  j 1b\n"
    ".size llgo_early_xtensa_fault, . - llgo_early_xtensa_fault\n");
