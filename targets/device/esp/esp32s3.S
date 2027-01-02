// Boot entry and exception vectors for the ESP32-S3 (Xtensa LX7, windowed ABI).
//
// The bare ROM bootloader loads the image's RAM segments and jumps to the
// image entry point (call_start_cpu0) without configuring the flash cache or
// MMU. This file:
//   1. initializes the windowed-ABI register file and stack pointer,
//   2. enables the single-precision FPU,
//   3. points VECBASE at our exception vector table,
//   4. disarms the ROM-armed watchdogs,
//   5. (ESP32S3_XIP) configures ICache/DCache and maps the flash segments,
//   6. enters newlib's _start.
//
// The startup/cache sequences follow the ESP-IDF bootloader and TinyGo
// targets for the ESP32-S3 (see LICENSES/TinyGo-BSD-3-Clause.txt).

// ---------------------------------------------------------------------------
// Boot entry — placed in IRAM by the linker.
// ---------------------------------------------------------------------------
.section .text.call_start_cpu0, "ax"
    .literal_position
    .align 4
.Lstack_top_addr:
    .long __stack
.Lstart_addr:
    .long _start
.Lclk_init_addr:
    .long esp_s3_clk_init
.Lvector_table_addr:
    .long _vector_table
.Lwdt_key:
    .long 0x50D83AA1
.Lrtc_wdt_protect:
    .long 0x600080B0
.Lrtc_wdt_config0:
    .long 0x60008098
.Ltimg0_wdt_protect:
    .long 0x6001F064
.Ltimg0_wdt_config0:
    .long 0x6001F048
.Ltimg1_wdt_protect:
    .long 0x60020064
.Ltimg1_wdt_config0:
    .long 0x60020048
.Lswd_protect:
    .long 0x600080B8
.Lswd_key:
    .long 0x8F1D312A
.Lswd_conf:
    .long 0x600080B4
.Lswd_disable:
    .long 0x40000000

.Lrom_config_icache:
    .long 0x40001a1c
.Lrom_config_dcache:
    .long 0x40001a28
.Lrom_suspend_dcache:
    .long 0x400018b4
.LCache_Resume_DCache:
    .long 0x400018c0
.LCache_Disable_ICache:
    .long 0x4000186c
.LCache_Disable_DCache:
    .long 0x40001884
.LCache_Set_IDROM_MMU_Size:
    .long 0x40001914
.LCache_Enable_ICache:
    .long 0x40001878
.LCache_Enable_DCache:
    .long 0x40001890
.Licache_ctrl1_reg:
    .long 0x600C4064
.Ldcache_ctrl1_reg:
    .long 0x600C4004

#if defined(ESP32S3_XIP) && !defined(ESP32S3_BOOTLOADER)
.LCache_MMU_Init:
    .long 0x40001998
.Lmmu_table_base:
    .long 0x600C5000
.Lirom_flash_addr:
    .long _irom_flash_addr
.Ldrom_flash_addr:
    .long _drom_flash_addr
.Lirom_mmu_pages:
    .long _irom_mmu_pages
.Ldrom_mmu_index:
    .long _drom_mmu_index
.Ldrom_mmu_pages:
    .long _drom_mmu_pages
#endif

.global call_start_cpu0
call_start_cpu0:
    // ---- 1. Windowed-ABI register file setup ----
    // Disable WOE (PS bit 18), mark only the current window valid, switch to
    // our stack, then re-enable WOE.
    rsr.ps a2
    movi a3, 1
    slli a3, a3, 18
    and a3, a2, a3
    xor a2, a2, a3
    wsr.ps a2
    rsync

    rsr.windowbase a2
    ssl a2
    movi a2, 1
    sll a2, a2
    wsr.windowstart a2
    rsync

    l32r a1, .Lstack_top_addr

    rsr.ps a2
    movi a3, 1
    slli a3, a3, 18
    or a2, a2, a3
    wsr.ps a2
    rsync

    // ---- 2. Enable FPU (coprocessor 0) and cop_ai (coprocessor 3) ----
    // The TIE728 vector instructions (ee.*, used by esp-dl/esp-sr kernels on
    // ESP32-S3) are coprocessor 3; leaving its CPENABLE bit clear raises a
    // CP3-disabled exception on the first vector instruction.
    movi a2, 0x9
    wsr.cpenable a2
    rsync

    // ---- 3. Point VECBASE at our window/exception vector table ----
    l32r a8, .Lvector_table_addr
    wsr.vecbase a8
    rsync

    // Clear PS.EXCM and PS.INTLEVEL, set PS.UM.
    rsr.ps a2
    movi a3, ~0x1F
    and a2, a2, a3
    movi a3, 0x20
    or a2, a2, a3
    wsr.ps a2
    rsync

    // ---- 4. Disarm the watchdogs armed by the ROM bootloader ----
    l32r a3, .Lwdt_key
    movi a4, 0

    // RTC WDT
    l32r a2, .Lrtc_wdt_protect
    memw
    s32i a3, a2, 0
    l32r a5, .Lrtc_wdt_config0
    memw
    s32i a4, a5, 0
    memw
    s32i a4, a2, 0

    // TIMG0 WDT
    l32r a2, .Ltimg0_wdt_protect
    memw
    s32i a3, a2, 0
    l32r a5, .Ltimg0_wdt_config0
    memw
    s32i a4, a5, 0
    memw
    s32i a4, a2, 0

    // TIMG1 WDT
    l32r a2, .Ltimg1_wdt_protect
    memw
    s32i a3, a2, 0
    l32r a5, .Ltimg1_wdt_config0
    memw
    s32i a4, a5, 0
    memw
    s32i a4, a2, 0

    // Super watchdog
    l32r a2, .Lswd_protect
    l32r a3, .Lswd_key
    memw
    s32i a3, a2, 0
    l32r a5, .Lswd_conf
    l32r a6, .Lswd_disable
    memw
    s32i a6, a5, 0
    memw
    s32i a4, a2, 0

#if defined(ESP32S3_XIP) && !defined(ESP32S3_BOOTLOADER)
    // ---- 5. Configure flash cache and map IROM/DROM ----
    // Phase A: cache geometry (ICache 16 KiB/8-way/32B, DCache 32 KiB/8-way/32B).
    movi a6, 1
    slli a6, a6, 14
    movi a7, 8
    movi a8, 32
    mov a5, a1
    l32r a4, .Lrom_config_icache
    callx4 a4

    mov a5, a1
    l32r a4, .Lrom_suspend_dcache
    callx4 a4

    movi a6, 1
    slli a6, a6, 15
    movi a7, 8
    movi a8, 32
    mov a5, a1
    l32r a4, .Lrom_config_dcache
    callx4 a4

    movi a6, 0
    mov a5, a1
    l32r a4, .LCache_Resume_DCache
    callx4 a4

    // Phase B: disable caches, reset the MMU table, map flash pages.
    mov a5, a1
    l32r a4, .LCache_Disable_ICache
    callx4 a4

    mov a5, a1
    l32r a4, .LCache_Disable_DCache
    callx4 a4

    mov a5, a1
    l32r a4, .LCache_MMU_Init
    callx4 a4

    // Shared table: IROM entries [0, irom_pages), DROM entries after them.
    l32r a6, .Ldrom_mmu_index
    slli a6, a6, 2                  // IROM table bytes
    movi a7, 0x7FF
    addi a7, a7, 1
    sub a7, a7, a6                  // DROM table bytes (512 entries total)
    mov a5, a1
    l32r a4, .LCache_Set_IDROM_MMU_Size
    callx4 a4

    l32r a8, .Lmmu_table_base

    // Map IROM.
    mov a10, a8
    l32r a9, .Lirom_flash_addr
    l32i a9, a9, 0
    extui a9, a9, 16, 16
    l32r a2, .Lirom_mmu_pages
.Lirom_map_loop:
    beqz a2, .Lirom_map_done
    s32i a9, a10, 0
    addi a9, a9, 1
    addi a10, a10, 4
    addi a2, a2, -1
    j .Lirom_map_loop
.Lirom_map_done:

    // Map DROM.
    l32r a10, .Ldrom_mmu_index
    addx4 a10, a10, a8
    l32r a9, .Ldrom_flash_addr
    l32i a9, a9, 0
    extui a9, a9, 16, 16
    l32r a2, .Ldrom_mmu_pages
.Ldrom_map_loop:
    beqz a2, .Ldrom_map_done
    s32i a9, a10, 0
    addi a9, a9, 1
    addi a10, a10, 4
    addi a2, a2, -1
    j .Ldrom_map_loop
.Ldrom_map_done:
    memw

    // Clear bus-shut bits so core 0 can reach both caches.
    l32r a8, .Licache_ctrl1_reg
    movi a9, 0
    s32i a9, a8, 0
    l32r a8, .Ldcache_ctrl1_reg
    s32i a9, a8, 0
    memw

    // Enable both caches (autoload = 0).
    movi a6, 0
    mov a5, a1
    l32r a4, .LCache_Enable_ICache
    callx4 a4

    movi a6, 0
    mov a5, a1
    l32r a4, .LCache_Enable_DCache
    callx4 a4

    isync
#endif

    // Re-clear PS.EXCM/INTLEVEL in case ROM calls changed processor state.
    rsr.ps a2
    movi a3, ~0x1F
    and a2, a2, a3
    movi a3, 0x20
    or a2, a2, a3
    wsr.ps a2
    rsync

    // ---- 6. Bring up the 480 MHz BBPLL and switch the CPU to 240 MHz.
    //         The ROM boot loader leaves the CPU on the XTAL; the WiFi PHY
    //         calibration polls a modem register that never updates without
    //         the PLL running, so the clock tree must be up before the Go
    //         runtime starts (and the runtime assumes 240 MHz from then on). ----
#ifdef ESP32S3_BOOTLOADER
    /* The second-stage bootloader maps the app's DROM/IROM pages, but the
       ROM cache geometry and IDROM MMU split are still at their reset values.
       Configure them before fetching any code from IROM (the XIP path below
       does the same before mapping). */
    movi a6, 1
    slli a6, a6, 14
    movi a7, 8
    movi a8, 32
    mov a5, a1
    l32r a4, .Lrom_config_icache
    callx4 a4

    mov a5, a1
    l32r a4, .Lrom_suspend_dcache
    callx4 a4

    movi a6, 1
    slli a6, a6, 15
    movi a7, 8
    movi a8, 32
    mov a5, a1
    l32r a4, .Lrom_config_dcache
    callx4 a4

    movi a6, 0
    mov a5, a1
    l32r a4, .LCache_Resume_DCache
    callx4 a4

    mov a5, a1
    l32r a4, .LCache_Disable_ICache
    callx4 a4
    mov a5, a1
    l32r a4, .LCache_Disable_DCache
    callx4 a4

    /* Reserve IROM entries [0, 64); DROM starts at entry 64 to match
       _drom_mmu_index in the flash linker script. */
    movi a6, 64 * 4
    movi a7, 0x800 - 64 * 4
    mov a5, a1
    l32r a4, .LCache_Set_IDROM_MMU_Size
    callx4 a4

    /* Clear bus-shut bits so core 0 can reach both caches. */
    l32r a8, .Licache_ctrl1_reg
    movi a9, 0
    s32i a9, a8, 0
    l32r a8, .Ldcache_ctrl1_reg
    s32i a9, a8, 0
    memw

    movi a6, 0
    mov a5, a1
    l32r a4, .LCache_Enable_ICache
    callx4 a4
    movi a6, 0
    mov a5, a1
    l32r a4, .LCache_Enable_DCache
    callx4 a4
    isync
#endif
    mov a5, a1
    l32r a4, .Lclk_init_addr
    callx4 a4

    // ---- 7. Enter newlib's _start (it initializes windows, stack, BSS,
    //         runs constructors, and calls main). ----
    mov a5, a1
    l32r a4, .Lstart_addr
    callx4 a4

1:  j 1b

// ---------------------------------------------------------------------------
// Exception vector table (must be 0x400-aligned).
// Vector offsets (Xtensa LX7):
//   0x000 WindowOverflow4    0x040 WindowUnderflow4
//   0x080 WindowOverflow8    0x0C0 WindowUnderflow8
//   0x100 WindowOverflow12   0x140 WindowUnderflow12
//   0x180..0x2C0 level-2..7 interrupts / debug / NMI
//   0x300 Kernel exception   0x340 User exception / level-1 interrupt
//   0x3C0 Double exception
// ---------------------------------------------------------------------------
.section .text.exception_vectors, "ax"
    .balign 0x400
    .global _vector_table
_vector_table:

    .org _vector_table + 0x000
_window_overflow4:
    s32e a0, a5, -16
    s32e a1, a5, -12
    s32e a2, a5, -8
    s32e a3, a5, -4
    rfwo

    .org _vector_table + 0x040
_window_underflow4:
    l32e a0, a5, -16
    l32e a1, a5, -12
    l32e a2, a5, -8
    l32e a3, a5, -4
    rfwu

    .org _vector_table + 0x080
_window_overflow8:
    s32e a0, a9, -16
    l32e a0, a1, -12
    s32e a1, a9, -12
    s32e a2, a9, -8
    s32e a3, a9, -4
    s32e a4, a0, -32
    s32e a5, a0, -28
    s32e a6, a0, -24
    s32e a7, a0, -20
    rfwo

    .org _vector_table + 0x0C0
_window_underflow8:
    l32e a0, a9, -16
    l32e a1, a9, -12
    l32e a2, a9, -8
    l32e a7, a1, -12
    l32e a3, a9, -4
    l32e a4, a7, -32
    l32e a5, a7, -28
    l32e a6, a7, -24
    l32e a7, a7, -20
    rfwu

    .org _vector_table + 0x100
_window_overflow12:
    s32e a0, a13, -16
    l32e a0, a1, -12
    s32e a1, a13, -12
    s32e a2, a13, -8
    s32e a3, a13, -4
    s32e a4, a0, -48
    s32e a5, a0, -44
    s32e a6, a0, -40
    s32e a7, a0, -36
    s32e a8, a0, -32
    s32e a9, a0, -28
    s32e a10, a0, -24
    s32e a11, a0, -20
    rfwo

    .org _vector_table + 0x140
_window_underflow12:
    l32e a0, a13, -16
    l32e a1, a13, -12
    l32e a2, a13, -8
    l32e a11, a1, -12
    l32e a3, a13, -4
    l32e a4, a11, -48
    l32e a5, a11, -44
    l32e a6, a11, -40
    l32e a7, a11, -36
    l32e a8, a11, -32
    l32e a9, a11, -28
    l32e a10, a11, -24
    l32e a11, a11, -20
    rfwu

    .org _vector_table + 0x180
_level2_vector:
    j llgo_s3_level2_vector

// Default level-2 target: the radio package overrides it with the hardware
// BT ISR entry when it is linked in.
    .weak llgo_s3_level2_vector
    .type llgo_s3_level2_vector,@function
llgo_s3_level2_vector:
    j _trap_halt

    .org _vector_table + 0x1C0
_level3_vector:
    j llgo_s3_level3_vector

// Default level-3 target: pkg/esp/core1 overrides it with its cross-core
// wakeup (IPI) handler when it is linked in.
    .weak llgo_s3_level3_vector
    .type llgo_s3_level3_vector,@function
llgo_s3_level3_vector:
    j _trap_halt

    .org _vector_table + 0x200
_level4_vector:
    j _trap_halt

    .org _vector_table + 0x240
_level5_vector:
    j _trap_halt

    .org _vector_table + 0x280
_debug_vector:
    j _trap_halt

    .org _vector_table + 0x2C0
_nmi_vector:
    j _trap_halt

    .org _vector_table + 0x300
_kernel_vector:
    // Kernel-mode exception (fault while PS.EXCM=1 or PS.UM=0): report it
    // through the same early-fault entry (a reentry there halts safely).
    rsr a0, EXCCAUSE
    rsr a2, EPC1
    j _early_fault_dispatch

    .org _vector_table + 0x340
_user_vector:
    wsr a0, EXCSAVE1
    j _handle_user_exc

    .org _vector_table + 0x3C0
_double_vector:
    j _trap_halt

// Unhandled trap: freeze with interrupts masked. If debugging with the
// emulator trace, the PC lands on the vector slot of the taken exception.
    .balign 4
_trap_halt:
    rsil a2, 15
1:  waiti 0
    j 1b

// User exception vector (0x340). With PS.UM set, the MOVSP "alloca" exception
// (EXCCAUSE 5) is delivered here: the windowed ABI relies on a handler that
// rotates back to the MOVSP window, fixes PS.OWB and re-enters the matching
// window-underflow vector. Level-1 interrupts (EXCCAUSE 4) are routed to
// llgo_s3_level1_vector: the runtime's idle park installs one there (Xtensa
// timer 0); without it the default target halts. Other exceptions are fatal.
_handle_user_exc:
    rsr a0, EXCCAUSE
    bnei a0, 5, 1f
    j _xt_alloca_exc
1:
    bnei a0, 1, 2f
    j _xt_syscall_exc
2:
    bnei a0, 4, 3f
    j llgo_s3_level1_vector
3:
    // Unhandled exception: route to the early fault diagnostics when the
    // runtime links them in (the weak llgo_early_xtensa_fault fallback
    // prints the minimal TRAP line below). a0 still holds EXCCAUSE here.
    rsr a2, EPC1
    j _early_fault_dispatch

// Default level-1 interrupt target: the runtime's idle park overrides it with
// its timer-0 handler when it is linked in.
    .weak llgo_s3_level1_vector
    .type llgo_s3_level1_vector,@function
llgo_s3_level1_vector:
    j _trap_halt

// Print "TRAP <cause> <epc>\n" without using the stack or rotating the
// register window (call0 only), so it is safe with PS.EXCM set. Uses the
// USB-Serial/JTAG EP1 FIFO directly: 0x60038000 EP1, 0x60038004 EP1_CONF.
    .balign 4
_trap_report:
    mov a8, a0
    mov a9, a2
    // Build 0x60038000 (USB-Serial/JTAG EP1) without a literal load: the
    // vector section lives in IRAM while literal pools live in flash.
    movi a3, 0x600
    slli a3, a3, 20
    movi a4, 0x38
    slli a4, a4, 12
    or a3, a3, a4
    addi a4, a3, 4
    movi a5, 'T'
    s32i a5, a3, 0
    movi a5, 'R'
    s32i a5, a3, 0
    movi a5, 'A'
    s32i a5, a3, 0
    movi a5, 'P'
    s32i a5, a3, 0
    movi a5, ' '
    s32i a5, a3, 0
    mov a5, a8
    call0 _trap_emit_hex
    movi a5, ' '
    s32i a5, a3, 0
    mov a5, a9
    call0 _trap_emit_hex
    movi a5, '\n'
    s32i a5, a3, 0
    movi a5, 1
    s32i a5, a4, 0
    movi a6, 1
    slli a6, a6, 20
1:  addi a6, a6, -1
    bnez a6, 1b
    rsil a2, 15
2:  waiti 0
    j 2b

// a5 = 32-bit value; clobbers a5, a6, a7.
    .balign 4
_trap_emit_hex:
    movi a6, 8
1:  extui a7, a5, 28, 4
    slli a5, a5, 4
    blti a7, 10, 2f
    addi a7, a7, 0x57
    j 3f
2:  addi a7, a7, 0x30
3:  s32i a7, a3, 0
    addi a6, a6, -1
    bnez a6, 1b
    ret

// Common entry for fatal exceptions: a0 = EXCCAUSE, a2 = EPC1, a1 = the
// fault-time sp. Jump through a literal to the runtime's early-fault entry
// (it lives out of j-range in the flash text window); builds without the
// early reporter resolve the weak definition below instead.
    .literal_position
    .balign 4
.Learly_fault_addr:
    .long llgo_early_xtensa_fault
    .balign 4
_early_fault_dispatch:
    l32r a3, .Learly_fault_addr
    jx a3

// Weak fallback used when the runtime early-fault reporter is not linked
// (for example nogc builds): preserve the old behavior of the TRAP line and
// parked core, with a0/a2 still holding EXCCAUSE/EPC1 from the dispatch.
    .weak llgo_early_xtensa_fault
    .type llgo_early_xtensa_fault,@function
llgo_early_xtensa_fault:
    j _trap_report

// MOVSP alloca exception (ported from ESP-IDF _xt_alloca_exc). On entry the
// interruptee's a0 is in EXCSAVE1, and the registers of the window being
// extended have been spilled to its stack frame, so a0-a3 are scratch.
    .balign 4
_xt_alloca_exc:
    rsr a0, WINDOWBASE
    rotw -1
    rsr a2, PS
    extui a3, a2, 8, 4
    xor a3, a3, a4
    rsr a4, EXCSAVE1
    slli a3, a3, 8
    xor a2, a2, a3
    wsr a2, PS
    rsync
    bbsi a4, 31, 2f
    j _window_underflow4
2:
    rotw -1
    bbsi a8, 30, 3f
    j _window_underflow8
3:
    rotw -1
    j _window_underflow12

// Syscall exception (EXCCAUSE 1). newlib's Xtensa setjmp issues `syscall 0`
// to flush all caller register windows to their stack spill areas before it
// copies them into the jmp_buf. Spilling needs the hardware window-overflow
// trap, which requires PS.EXCM=0 and PS.WOE=1, so this handler saves the
// interrupted state, temporarily enables window overflow at INTLEVEL 15,
// runs SPILL_ALL_WINDOWS (the IDF/Zephyr `and a12,a12,a12; rotw ...` idiom),
// restores PS, advances EPC1 past the 3-byte syscall instruction and returns
// via rfe. Only syscall 0 is meaningful; other numbers return -1 in a2.
_xt_syscall_exc:
    // Leave the 16-byte base save area the hardware spilled at [sp-16, sp)
    // untouched: newlib's setjmp copies it into jmp_buf right after syscall.
    addi a1, a1, -80
    s32i a2, a1, 0
    s32i a3, a1, 4
    s32i a4, a1, 8
    s32i a5, a1, 12
    s32i a6, a1, 16
    s32i a7, a1, 20
    s32i a8, a1, 24
    s32i a9, a1, 28
    s32i a10, a1, 32
    s32i a11, a1, 36
    s32i a12, a1, 40
    s32i a13, a1, 44
    s32i a14, a1, 48
    s32i a15, a1, 52
    rsr a2, PS
    s32i a2, a1, 56
    rsr a2, EPC1
    s32i a2, a1, 60

    // PS: INTLEVEL 15, UM, WOE, EXCM cleared
    movi a2, 1
    slli a2, a2, 18
    addi a2, a2, 0x2f
    wsr a2, PS
    rsync

    addi a1, a1, 80           // original interrupted sp
    // SPILL_ALL_WINDOWS for 64 address registers (16 rotating panes)
    and a12, a12, a12
    rotw 3
    and a12, a12, a12
    rotw 3
    and a12, a12, a12
    rotw 3
    and a12, a12, a12
    rotw 3
    and a12, a12, a12
    rotw 4
    addi a1, a1, -80

    l32i a2, a1, 56
    wsr a2, PS
    rsync

    l32i a2, a1, 60
    addi a2, a2, 3
    wsr a2, EPC1
    rsync

    l32i a2, a1, 0
    movi a3, -1
    movnez a2, a3, a2         // syscall 0 keeps a2 == 0, others get -1
    l32i a3, a1, 4
    l32i a4, a1, 8
    l32i a5, a1, 12
    l32i a6, a1, 16
    l32i a7, a1, 20
    l32i a8, a1, 24
    l32i a9, a1, 28
    l32i a10, a1, 32
    l32i a11, a1, 36
    l32i a12, a1, 40
    l32i a13, a1, 44
    l32i a14, a1, 48
    l32i a15, a1, 52
    addi a1, a1, 80
    rsr a0, EXCSAVE1
    rfe
