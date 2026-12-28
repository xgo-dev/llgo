package ipa_test

import (
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/directive"
)

func TestUserCodeParametricInterfaces(t *testing.T) {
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
	} {
		suite.assertMaySuspend(t, lowered, sym, false)
	}
	for _, sym := range []string{
		"example.com/userapp.UseChanSink",
		"example.com/userapp.UseOptChanSink",
	} {
		suite.assertMaySuspend(t, lowered, sym, true)
	}
}

func TestUserCodeShortMutexOptimisticRetryAndOnceDo(t *testing.T) {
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
func CacheBlock(c *Cache, ch chan int) int {
	c.mu.Lock()
	v := <-ch
	c.val = v
	c.mu.Unlock()
	return v
}

//go:noinline
func OptimisticRetryInsert(c *Cache, want uint32) int {
	for {
		c.mu.Lock()
		if c.ver.Load() != want {
			c.mu.Unlock()
			continue
		}
		break
	}
	c.val++
	c.mu.Unlock()
	return c.val
}

//go:noinline
func MutexSpinPoll(c *Cache, want uint32) int {
	for {
		c.mu.Lock()
		ready := c.ver.Load() == want
		c.mu.Unlock()
		if ready {
			return c.val
		}
	}
}

//go:noinline
func UseOncePure(c *Cache) int {
	c.once.Do(func() { c.val = 99 })
	return c.val
}

//go:noinline
func UseOnceBlock(c *Cache, ch chan int) int {
	c.once.Do(func() { c.val = <-ch })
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
	_ = userapp.CacheBlock(c, ch)
	_ = userapp.OptimisticRetryInsert(c, 0)
	var neverRun bool
	if neverRun {
		_ = userapp.MutexSpinPoll(c, 1)
	}
	_ = userapp.UseOncePure(c)
	_ = userapp.UseOnceBlock(c, ch)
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

	for _, sym := range []string{
		"example.com/userapp.CacheGet",
		"example.com/userapp.CacheRGet",
		"example.com/userapp.OptimisticRetryInsert",
		"example.com/userapp.UseOncePure",
	} {
		suite.assertMaySuspend(t, lowered, sym, false)
	}
	for _, sym := range []string{
		"example.com/userapp.CacheBlock",
		"example.com/userapp.MutexSpinPoll",
		"example.com/userapp.UseOnceBlock",
	} {
		suite.assertMaySuspend(t, lowered, sym, true)
	}

	for _, sym := range []string{
		"example.com/userapp.CacheGet",
		"example.com/userapp.CacheRGet",
		"example.com/userapp.OptimisticRetryInsert",
	} {
		if !suite.pf.Func(sym).ShortMutexNoSuspend() {
			t.Errorf("%s: expected ShortMutexNoSuspend() == true", sym)
		}
		fn := lowered.Func(sym)
		ir := fn.String()
		if !strings.Contains(ir, "runtime.rtNoSuspendEnter") || !strings.Contains(ir, "runtime.rtNoSuspendExit") {
			t.Errorf("%s: expected rtNoSuspendEnter/Exit wrapper in lowered GoIR:\n%s", sym, ir)
		}
	}

	loweredSync := suite.lowerPkg(t, "sync")
	if !suite.pf.Func("(*sync.Once).Do").ShortMutexParamWrap() || !suite.pf.Func("(*sync.Once).doSlow").ShortMutexParamWrap() {
		t.Errorf("(*sync.Once).Do/doSlow: expected ShortMutexParamWrap() == true")
	}
	if !loweredSync.Func("(*sync.Once).Do$nosuspend").Valid() || !loweredSync.Func("(*sync.Once).doSlow$nosuspend").Valid() {
		t.Errorf("sync: expected (*sync.Once).Do$nosuspend and doSlow$nosuspend clones")
	}
	if !strings.Contains(lowered.Func("example.com/userapp.UseOncePure").String(), "(*sync.Once).Do$nosuspend") {
		t.Errorf("UseOncePure: expected call rewritten to (*sync.Once).Do$nosuspend:\n%s",
			lowered.Func("example.com/userapp.UseOncePure").String())
	}
}
