//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package radio

// Shared scheduler-pump contract. The C3/S3 target implements it with the
// 2 ms ticker + kick + schedOnce pass (ISR ring, C event loop and C/esp
// timers); S31 keeps Bluedroid's timer service/OSAL scheduler as its driver
// and the hooks are no-ops. ISRs only stage into C rings and never call Go
// code, so the pump can safely drain them from the cooperative scheduler.
func startScheduler() { targetStartScheduler() }

// pumpSched advances one scheduler pass on the calling task.
func pumpSched() { targetPumpSched() }

// drainISR drains the target's ISR staging ring into its C queue. C3/S3 call
// this from schedOnce while the scheduler interrupt mask is held; the C ring
// counts drops on overflow (espradio_isr_ring_drops) instead of blocking the
// ISR. S31 has no radio-side ISR ring to drain here; its Bluedroid/OSAL C
// rings are drained by the existing timer service and queue adapters.
func drainISR() { targetDrainISR() }
