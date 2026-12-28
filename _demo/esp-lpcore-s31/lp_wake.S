	# ESP32-S31 LP core program: drops the HP trigger status, bumps a
	# counter in LP RAM, lets the HP core enter deep sleep, wakes the HP
	# core through the PMU, saves the HP wakeup cause, then requests sleep.
	#
	#   LP RAM 0x2E000000  vector table (32 entries x 4 bytes, 0x80 bytes)
	#   LP RAM 0x2E000080  reset vector (LP_SYS.lp_core_boot_addr)
	#   LP RAM 0x2E001000  counter word
	#   PMU   0x20704000   PMU base
	#   The PMU keeps the HP software trigger latched in
	#   PMU_LP_INT_RAW.hp_sw_trigger; the program clears it first so the
	#   sleep request at the end is not immediately woken again by it.
	#   0x20704000+0x1a8   PMU_LP_INT_CLR      hp_sw_trigger (bit 31, WT)
	#   0x20704000+0x1b8   PMU_HP_LP_CPU_COMM  lp_trigger_hp (bit 30, WT)
	#   0x20704000+0x170   PMU_SLP_WAKEUP_STATUS0
	#   0x20704000+0x1b0   PMU_LP_CPU_PWR1    sleep_req      (bit 31)
	#   LP_SYS 0x20700000 + 0x50  LP_SYSTEM_REG_LP_STORE9

	.section .text
	.option norvc
	.globl _vectors

_vectors:
	.rept 32
	j	_hang
	.endr
_reset:
	lui	t3, 0x20704        # PMU base 0x20704000
	lui	t4, 0x80000        # bit 31: hp_sw_trigger
	sw	t4, 0x1a8(t3)      # PMU_LP_INT_CLR: clear the HP trigger status
	lui	t0, 0x2E001        # t0 = 0x2E001000 (counter word)
	lw	t1, 0(t0)
	addi	t1, t1, 1
	sw	t1, 0(t0)
	lui	t2, 0x200          # 0x200000 iterations, ~2 cycles each
1:	addi	t2, t2, -1
	bnez	t2, 1b
	lui	t4, 0x40000        # bit 30: lp_trigger_hp
	sw	t4, 0x1b8(t3)      # PMU_HP_LP_CPU_COMM: wake the HP core
	lw	t5, 0x170(t3)      # PMU_SLP_WAKEUP_STATUS0
	lui	t6, 0x20700        # LP_SYS base 0x20700000
	sw	t5, 0x50(t6)       # LP_STORE9: save the cause before the clear
	lui	t4, 0x80000        # bit 31: sleep_req
	sw	t4, 0x1b0(t3)      # PMU_LP_CPU_PWR1: request LP core sleep
_hang:
	j	_hang
