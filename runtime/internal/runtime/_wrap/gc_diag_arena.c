/* Weak default for the GC OOM diagnostic: when a target's blob arena defines
 * the strong symbol, the OOM line can show how much of that off-GC pool is
 * in use (a blob allocation wave that migrated off the heap leaves this at 0
 * in builds without an arena). */
__attribute__((weak)) unsigned int llgo_osal_arena_used_get(void) {
    return 0xffffffffu; /* sentinel: no arena in this link */
}
