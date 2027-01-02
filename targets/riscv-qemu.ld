/* Memory map:
 * https://github.com/qemu/qemu/blob/master/hw/riscv/virt.c
 * Looks like we can use any address starting from 0x80000000 (so 2GB of space).
 * However, using a large space slows down tests.
 *
 * _stack_size is intentionally omitted here so the linker synthesizes
 * --defsym=_stack_size=<default-stack-size> from the resolved target Spec
 * (16 KiB by default for riscv-qemu, or any inherited child override).
 */
ENTRY(_start)

MEMORY
{
    RAM (rwx) : ORIGIN = 0x80000000, LENGTH = 100M
}

REGION_ALIAS("FLASH_TEXT", RAM)

INCLUDE "targets/riscv.ld"
