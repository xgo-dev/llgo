//go:build !unix

package multicore

func ignoreSigpipeForNetRace() {}
