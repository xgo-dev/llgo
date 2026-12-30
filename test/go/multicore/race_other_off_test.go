//go:build !llgo && !race

package multicore

func effIsRaceEnabled() bool { return false }
