//go:build !llgo && !race

package concurrency_test

func isRaceEnabled() bool { return false }
