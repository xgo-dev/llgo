/* Weak default for the GC OOM diagnostic: when a target's blob arena defines
 * the strong symbol, the OOM line can show how much of that off-GC pool is
 * in use (a blob allocation wave that migrated off the heap leaves this at 0
 * in builds without an arena). */
__attribute__((weak)) unsigned int llgo_osal_arena_used_get(void) {
    return 0xffffffffu; /* sentinel: no arena in this link */
}

/* Weak ISR-nest depth probe for the GC failure diagnostics. Targets whose
 * interrupt dispatch tracks a nest counter (the ESP bluedroid OSAL) provide
 * the strong definition; elsewhere 0 is the honest answer - no ISR layer to
 * report. */
__attribute__((weak)) unsigned int llgo_osal_isr_nest_get(void) {
    return 0;
}
