package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

func TestMaySuspendPrecisionLocalBufferedChan(t *testing.T) {
	const mainSrc = `package main

func nonBlockRoundTrip(n int) int {
	c := make(chan int, 1)
	c <- n
	return <-c
}

func nonBlockCaller(n int) int {
	return nonBlockRoundTrip(n) + 1
}

func nonBlockBalancedLoop(n int) int {
	c := make(chan int, 1)
	sum := 0
	for i := 0; i < n; i++ {
		c <- i
		sum += <-c
	}
	return sum
}

func blockingOverflow(n int) int {
	c := make(chan int, 1)
	c <- n
	c <- n + 1
	return <-c
}

func blockingConditionalRecv(cond bool, n int) int {
	c := make(chan int, 1)
	if cond {
		c <- n
	}
	return <-c
}

func blockingEscapedChan(n int) int {
	c := make(chan int, 1)
	go func() {
		c <- n
	}()
	return <-c
}

func blockingUnbuffered(n int) int {
	c := make(chan int)
	c <- n
	return <-c
}

func main() {
	done := make(chan int, 1)
	go func() {
		done <- nonBlockCaller(41) + nonBlockBalancedLoop(4)
	}()
	v := <-done
	if v < 0 {
		_ = blockingOverflow(v) + blockingConditionalRecv(v > 0, v) + blockingEscapedChan(v) + blockingUnbuffered(v)
	}
}
`

	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	lowered := suite.lowerPkg(t, "main")

	// Non-blocking local buffered channel functions and their pure callers must
	// not suspend and must not emit $resume / $sb$resume companions.
	suite.assertMaySuspend(t, lowered, "main.nonBlockRoundTrip", false)
	suite.assertMaySuspend(t, lowered, "main.nonBlockCaller", false)
	suite.assertMaySuspend(t, lowered, "main.nonBlockBalancedLoop", false)

	// Potentially blocking or escaping channel functions must keep MaySuspend == true.
	suite.assertMaySuspend(t, lowered, "main.blockingOverflow", true)
	suite.assertMaySuspend(t, lowered, "main.blockingConditionalRecv", true)
	suite.assertMaySuspend(t, lowered, "main.blockingEscapedChan", true)
	suite.assertMaySuspend(t, lowered, "main.blockingUnbuffered", true)
}
