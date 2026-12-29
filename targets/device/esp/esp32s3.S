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

#ifdef ESP32S3_XIP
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
.LCache_MMU_Init:
    .long 0x40001998
.LCache_Set_IDROM_MMU_Size:
    .long 0x40001914
.LCache_Enable_ICache:
    .long 0x40001878
.LCache_Enable_DCache:
    .long 0x40001890
.Lmmu_table_base:
    .long 0x600C5000
.Licache_ctrl1_reg:
    .long 0x600C4064
.Ldcache_ctrl1_reg:
    .long 0x600C4004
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

    // ---- 2. Enable FPU (coprocessor 0) ----
    movi a2, 1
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

#ifdef ESP32S3_XIP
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

    // ---- 6. Enter newlib's _start (it initializes windows, stack, BSS,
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
    j _trap_halt

    .org _vector_table + 0x1C0
_level3_vector:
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
    j _trap_halt

    .org _vector_table + 0x340
_user_vector:
    j _trap_halt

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
