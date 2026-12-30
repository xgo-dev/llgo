//go:build !llgo && !race

package sched_test

func isRaceEnabled() bool { return false }
