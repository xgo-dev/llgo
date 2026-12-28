package ipa_test

import (
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

func TestUserCodeParametricInterfacesAndUnexportedIfaceGlobals(t *testing.T) {
	const userSrc = `package userapp

type Sink interface {
	Put([]byte) int
}

type ByteSink interface {
	PutByte(byte) int
}

type RichSink interface {
	Put([]byte) int
	Flush() int
}

type MemSink struct{ n int }

//go:noinline
func (m *MemSink) Put(b []byte) int {
	m.n += len(b)
	return len(b)
}

type ChanSink struct{ ch chan int }

//go:noinline
func (c *ChanSink) Put(b []byte) int {
	c.ch <- len(b)
	return len(b)
}

//go:noinline
func (c *ChanSink) PutByte(b byte) int {
	c.ch <- int(b)
	return 1
}

type RichMemSink struct{ n int }

//go:noinline
func (r *RichMemSink) Put(b []byte) int {
	r.n += len(b)
	return len(b)
}

//go:noinline
func (r *RichMemSink) Flush() int { return r.n }

type WrappedRich struct{ RichSink }

//go:noinline
func WriteAll(s Sink, b []byte) int { return s.Put(b) }

//go:noinline
func ForwardWrite(s Sink, b []byte) int { return WriteAll(s, b) }

//go:noinline
func WriteOpt(s Sink, b byte) int {
	if bs, ok := s.(ByteSink); ok {
		return bs.PutByte(b)
	}
	return s.Put([]byte{b})
}

//go:noinline
func UseMemSink(b []byte) int {
	m := &MemSink{}
	return ForwardWrite(m, b)
}

//go:noinline
func UseChanSink(ch chan int, b []byte) int {
	c := &ChanSink{ch: ch}
	return ForwardWrite(c, b) + 1
}

//go:noinline
func UseOptMemSink(b byte) int {
	m := &MemSink{}
	return WriteOpt(m, b)
}

//go:noinline
func UseOptChanSink(ch chan int, b byte) int {
	c := &ChanSink{ch: ch}
	return WriteOpt(c, b) + 1
}

//go:noinline
func UseRichSink(r RichSink, b []byte) int {
	n := WriteAll(r, b)
	return n + r.Flush()
}

//go:noinline
func UseEmbeddedRich(w *WrappedRich, b []byte) int {
	return w.Put(b)
}

// Unexported interface globals: deadTestSink has an UNREACHABLE setter (always
// nil across the whole program); liveTestSink has a REACHABLE setter (must stay
// suspending via ChanSink).
var (
	deadTestSink Sink
	liveTestSink Sink
)

func SetDeadTestSink(s Sink) { deadTestSink = s }
func SetLiveTestSink(s Sink) { liveTestSink = s }

//go:noinline
func UseDeadTestSink(b []byte) int {
	if deadTestSink != nil {
		return deadTestSink.Put(b)
	}
	return len(b)
}

//go:noinline
func UseLiveTestSink(b []byte) int {
	if liveTestSink != nil {
		return liveTestSink.Put(b) + 1
	}
	return len(b)
}
`
	const mainSrc = `package main

import "example.com/userapp"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	_ = <-ch
	b := []byte("hi")
	_ = userapp.UseMemSink(b)
	_ = userapp.UseChanSink(ch, b)
	_ = userapp.UseOptMemSink('a')
	_ = userapp.UseOptChanSink(ch, 'b')
	var rs userapp.RichSink = &userapp.RichMemSink{}
	_ = userapp.UseRichSink(rs, b)
	wr := &userapp.WrappedRich{RichSink: rs}
	_ = userapp.UseEmbeddedRich(wr, b)
	_ = userapp.UseDeadTestSink(b)
	userapp.SetLiveTestSink(&userapp.MemSink{})
	_ = userapp.UseLiveTestSink(b)
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "example.com/userapp", scope: directive.ScopeUser, src: userSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	lowered := suite.lowerPkg(t, "example.com/userapp")

	for _, sym := range []string{
		"example.com/userapp.UseMemSink",
		"example.com/userapp.UseOptMemSink",
		"example.com/userapp.UseRichSink",
		"example.com/userapp.UseEmbeddedRich",
		"example.com/userapp.UseDeadTestSink",
	} {
		suite.assertMaySuspend(t, lowered, sym, false)
	}
	for _, sym := range []string{
		"example.com/userapp.UseChanSink",
		"example.com/userapp.UseOptChanSink",
		"example.com/userapp.UseLiveTestSink",
	} {
		suite.assertMaySuspend(t, lowered, sym, true)
	}
}

func TestUserCodeMutexRemainsSuspendingForSoundness(t *testing.T) {
	const userSrc = `package userapp

import (
	"sync"
	"sync/atomic"
)

type Cache struct {
	mu   sync.Mutex
	val  int
	ver  atomic.Uint32
	once sync.Once
}

type RWCache struct {
	rw  sync.RWMutex
	val int
}

//go:noinline
func CacheGet(c *Cache) int {
	c.mu.Lock()
	v := c.val
	c.mu.Unlock()
	return v
}

//go:noinline
func CacheRGet(c *RWCache) int {
	c.rw.RLock()
	v := c.val
	c.rw.RUnlock()
	return v
}

//go:noinline
func UseOncePure(c *Cache) int {
	c.once.Do(func() { c.val = 99 })
	return c.val
}
`
	const mainSrc = `package main

import "example.com/userapp"

func bg(ch chan int) { ch <- 1 }

func main() {
	ch := make(chan int, 2)
	go bg(ch)
	_ = <-ch
	c := &userapp.Cache{}
	rw := &userapp.RWCache{}
	_ = userapp.CacheGet(c)
	_ = userapp.CacheRGet(rw)
	_ = userapp.UseOncePure(c)
}
`
	suite := buildPrecisionSuite(t, []precisionPkgSpec{
		{path: "runtime", scope: directive.ScopeRuntime, src: stubRuntimeSrc},
		{path: "sync/atomic", scope: directive.ScopeStdPatch, src: stubAtomicSrc},
		{path: "sync", scope: directive.ScopeStdPatch, src: stubSyncSrc},
		{path: "example.com/userapp", scope: directive.ScopeUser, src: userSrc},
		{path: "main", scope: directive.ScopeUser, src: mainSrc},
	})
	lowered := suite.lowerPkg(t, "example.com/userapp")

	// Mutex, RWMutex, and sync.Once must stay genuinely MaySuspend == true
	// so contended locks yield cleanly without OS-thread spawning or C-stack recursion.
	for _, sym := range []string{
		"example.com/userapp.CacheGet",
		"example.com/userapp.CacheRGet",
		"example.com/userapp.UseOncePure",
	} {
		suite.assertMaySuspend(t, lowered, sym, true)
	}
}
