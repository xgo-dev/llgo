//go:build llgo && baremetal && esp32s31 && esp32s31.f

package wakenet

import "github.com/xgo-dev/llgo/pkg/esp/core1"

// The esp32s31 runs the engine on HP core 1: the PIE kernels and the AI
// state live there, and core1.Run hands each job body over.
func ensureCore() bool { return core1.Ensure() }
func runCreate() bool  { return core1.Run(wnCreateJob) }
func runDetect() bool  { return core1.Run(wnDetectJob) }
func runDestroy() bool { return core1.Run(wnDestroyJob) }

func wnCreateJob()  { cJobCreate() }
func wnDetectJob()  { cJobDetect() }
func wnDestroyJob() { cJobDestroy() }
