// RISC-V 32-bit startup and trap handler for QEMU virt targets.

.section .init, "ax", @progbits
.global _start
.type _start, @function
_start:
    // Park any secondary harts when QEMU is launched with -smp > 1.
    csrr t0, mhartid
    bnez t0, .Lpark

    // Load global pointer with linker relaxation disabled so GP initialization
    // cannot be relaxed into a GP-relative move.
    .option push
    .option norelax
    la gp, __global_pointer$
    .option pop

    // Initialize 16-byte aligned stack pointer as required by RV32 ILP32 ABI.
    la sp, _stack_top
    andi sp, sp, -16

    // Install a minimal machine-mode trap handler so unexpected traps terminate
    // cleanly through the QEMU test finisher instead of hanging.
    la t0, _riscv_qemu_trap
    csrw mtvec, t0

    // Copy .data from load address to RAM when distinct.
    la t0, _sidata
    la t1, _sdata
    la t2, _edata
    beq t0, t1, .Lzero_bss
.Lcopy_data:
    bgeu t1, t2, .Lzero_bss
    lw t3, 0(t0)
    sw t3, 0(t1)
    addi t0, t0, 4
    addi t1, t1, 4
    j .Lcopy_data

.Lzero_bss:
    la t0, _sbss
    la t1, _ebss
.Lbss_loop:
    bgeu t0, t1, .Lcall_main
    sw zero, 0(t0)
    addi t0, t0, 4
    j .Lbss_loop

.Lcall_main:
    li a0, 0
    li a1, 0
    call main
    call _exit

.Lpark:
    wfi
    j .Lpark
.size _start, .-_start

.section .text._riscv_qemu_trap, "ax", @progbits
.balign 4
.global _riscv_qemu_trap
.type _riscv_qemu_trap, @function
_riscv_qemu_trap:
    csrr a0, mcause
    csrr a1, mepc
    csrr a2, mtval
    call riscv_qemu_handle_trap
.size _riscv_qemu_trap, .-_riscv_qemu_trap
