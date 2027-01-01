//go:build llgo && baremetal && esp32s31

// Bring up HP core 1 (the "app" core) for the BT/BLE controller.
//
// The S31 ROM keeps its BLE controller side on core 1: the emulator's radio
// model only runs its controller half while core 1 is executing, so a
// single-core bring-up stalls every HCI command in the queue (commands are
// accepted, no event ever comes back).
//
// Core 1 is booted once for the whole firmware by pkg/esp/core1, which owns
// the single HP-core-1 entry (shared with the wake-word engine) and its work
// slot. That entry keeps interrupts enabled and stays in the Go runner loop,
// so the controller's wakeups (radio events, IPIs) land on this core exactly
// as they did with the old bare park loop; this wrapper only asks the owner
// to bring the core up.

#include <stdint.h>
#include <stdio.h>

extern int32_t llgo_core1_ensure(void);

void llgo_bt_start_cpu1(void)
{
    if (llgo_core1_ensure() != 0) {
        printf("bt-raw: cpu1 bring-up failed\n");
    }
}
