package net

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestConcurrentReadWriteSerialized guards the lwIP socket-call serialization
// contract: Go callers may Read and Write the same TCPConn concurrently, but
// lwIP's netconn has a single op_completed semaphore per connection, so two
// socket API calls must never be in flight at once.
func TestConcurrentReadWriteSerialized(t *testing.T) {
	c := &TCPConn{fd: 5}
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var inFlight int32

	fakeCall := func() {
		if n := atomic.AddInt32(&inFlight, 1); n != 1 {
			t.Errorf("concurrent lwIP socket calls in flight: %d", n)
		}
		entered <- struct{}{}
		<-release
		atomic.AddInt32(&inFlight, -1)
	}
	override(t, &netRecv, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		fakeCall()
		*buf = 'r'
		*n = 1
		return 0
	})
	override(t, &netSend, func(fd int32, buf *uint8, length int32, n *int32) int32 {
		fakeCall()
		*n = length
		return 0
	})

	readDone := make(chan error, 1)
	go func() {
		var buf [1]byte
		_, err := c.Read(buf[:])
		readDone <- err
	}()
	<-entered

	writeDone := make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("w"))
		writeDone <- err
	}()
	select {
	case <-entered:
		t.Fatal("Read and Write entered lwIP concurrently")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-readDone; err != nil {
		t.Fatalf("Read: %v", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("Write: %v", err)
	}
}
