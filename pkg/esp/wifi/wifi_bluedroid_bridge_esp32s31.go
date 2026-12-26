//go:build llgo && baremetal && esp32s31

package wifi

// Bridges to the bluedroid OSAL counters that only exist where the BT
// stack links (see the S31 bluedroid package).

import "github.com/xgo-dev/llgo/pkg/esp/internal/bluedroid"

func bluedroidTimerStats()   { bluedroid.TimerStats() }
func bluedroidPoolMark() uint32 { return bluedroid.PoolMark() }
func bluedroidPoolReset(off uint32) { bluedroid.PoolReset(off) }
func bluedroidSramHistReset() { bluedroid.SramHistReset() }
