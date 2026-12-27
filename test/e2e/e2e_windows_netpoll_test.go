package e2e

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
)

const windowsIOCPAndMultiMSource = `package main

import (
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

//go:linkname pollServerInit internal/poll.runtime_pollServerInit
func pollServerInit()

//go:linkname pollOpen internal/poll.runtime_pollOpen
func pollOpen(fd uintptr) (uintptr, int)

//go:linkname pollClose internal/poll.runtime_pollClose
func pollClose(ctx uintptr)

//go:linkname pollReset internal/poll.runtime_pollReset
func pollReset(ctx uintptr, mode int) int

//go:linkname pollWait internal/poll.runtime_pollWait
func pollWait(ctx uintptr, mode int) int

//go:linkname pollSetDeadline internal/poll.runtime_pollSetDeadline
func pollSetDeadline(ctx uintptr, d int64, mode int)

//go:linkname pollUnblock internal/poll.runtime_pollUnblock
func pollUnblock(ctx uintptr)

//go:linkname pollIsDesc internal/poll.runtime_isPollServerDescriptor
func pollIsDesc(fd uintptr) bool

//llgo:link winLoadLibraryA stdcall.LoadLibraryA
//llgo:nonblocking
func winLoadLibraryA(name *byte) uintptr { panic("llgo:link") }

//llgo:link winGetProcAddress stdcall.GetProcAddress
//llgo:nonblocking
func winGetProcAddress(mod uintptr, name *byte) unsafe.Pointer { panic("llgo:link") }

//llgo:link winGetCurrentThreadId stdcall.GetCurrentThreadId
//llgo:nonblocking
func winGetCurrentThreadId() uint32 { panic("llgo:link") }

//llgo:link winGetLastError stdcall.GetLastError
//llgo:nonblocking
func winGetLastError() uint32 { panic("llgo:link") }

//llgo:link winCancelIoEx stdcall.CancelIoEx
//llgo:nonblocking
func winCancelIoEx(h uintptr, ov unsafe.Pointer) int32 { panic("llgo:link") }

//llgo:link winSleepMs stdcall.Sleep
//llgo:nonblocking
func winSleepMs(ms uint32) { panic("llgo:link") }

//llgo:stdcall
type fnWSAStartup func(ver uint16, data unsafe.Pointer) int32

//llgo:stdcall
type fnWSACleanup func() int32

//llgo:stdcall
type fnWSAGetLastError func() int32

//llgo:stdcall
type fnSocket func(af, typ, proto int32) uintptr

//llgo:stdcall
type fnBind func(s uintptr, addr unsafe.Pointer, namelen int32) int32

//llgo:stdcall
type fnListen func(s uintptr, backlog int32) int32

//llgo:stdcall
type fnGetsockname func(s uintptr, addr unsafe.Pointer, namelen *int32) int32

//llgo:stdcall
type fnAccept func(s uintptr, addr unsafe.Pointer, addrlen *int32) uintptr

//llgo:stdcall
type fnConnect func(s uintptr, addr unsafe.Pointer, namelen int32) int32

//llgo:stdcall
type fnClosesocket func(s uintptr) int32

//llgo:stdcall
type fnWSASend func(s uintptr, bufs unsafe.Pointer, cnt uint32, sent *uint32, flags uint32, ov, comp unsafe.Pointer) int32

//llgo:stdcall
type fnWSARecv func(s uintptr, bufs unsafe.Pointer, cnt uint32, recvd, flags *uint32, ov, comp unsafe.Pointer) int32

//llgo:stdcall
type fnWSAGetOverlappedResult func(s uintptr, ov unsafe.Pointer, transfer *uint32, wait int32, flags *uint32) int32

const (
	winAFInet          = 2
	winSockStream      = 1
	winIPProtoTCP      = 6
	winInvalidSocket   = ^uintptr(0)
	winWSAIOIncomplete = 996
	winWSAIOPending    = 997
	pollErrClosing     = 1
	pollErrTimeout     = 2
)

type winSockaddrIn struct {
	family uint16
	port   uint16
	addr   [4]byte
	zero   [8]byte
}

type winWSABuf struct {
	len uint32
	buf *byte
}

type winOverlapped struct {
	internal     uintptr
	internalHigh uintptr
	offset       uint32
	offsetHigh   uint32
	hEvent       uintptr
}

// wsaPollOp matches GOROOT internal/poll.operation and runtime.winPollOperation
// in its leading fields (ov, ctx, mode). Trailing fields keep the WSABUF,
// overlapped flags/qty cells, and backing slice GC-rooted across async I/O.
type wsaPollOp struct {
	ov      winOverlapped
	ctx     uintptr
	mode    int32
	flags   uint32
	qty     uint32
	buf     winWSABuf
	backing []byte
}

type ws2API struct {
	startup             fnWSAStartup
	cleanup             fnWSACleanup
	getLastError        fnWSAGetLastError
	socket              fnSocket
	bind                fnBind
	listen              fnListen
	getsockname         fnGetsockname
	accept              fnAccept
	connect             fnConnect
	closesocket         fnClosesocket
	wsaSend             fnWSASend
	wsaRecv             fnWSARecv
	getOverlappedResult fnWSAGetOverlappedResult
}

func failCode(label string, rc, wsaErr, winErr int) {
	println("fail:", label, "rc=", rc, "wsa=", wsaErr, "win=", winErr)
	panic(label)
}

func cstr(s string) *byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return &b[0]
}

func loadWS2() *ws2API {
	mod := winLoadLibraryA(cstr("ws2_32.dll"))
	if mod == 0 {
		failCode("LoadLibraryA(ws2_32.dll)", 0, 0, int(winGetLastError()))
	}
	proc := func(name string) unsafe.Pointer {
		p := winGetProcAddress(mod, cstr(name))
		if p == nil {
			failCode("GetProcAddress:"+name, 0, 0, int(winGetLastError()))
		}
		return p
	}
	var api ws2API
	p := proc("WSAStartup")
	api.startup = *(*fnWSAStartup)(unsafe.Pointer(&p))
	p = proc("WSACleanup")
	api.cleanup = *(*fnWSACleanup)(unsafe.Pointer(&p))
	p = proc("WSAGetLastError")
	api.getLastError = *(*fnWSAGetLastError)(unsafe.Pointer(&p))
	p = proc("socket")
	api.socket = *(*fnSocket)(unsafe.Pointer(&p))
	p = proc("bind")
	api.bind = *(*fnBind)(unsafe.Pointer(&p))
	p = proc("listen")
	api.listen = *(*fnListen)(unsafe.Pointer(&p))
	p = proc("getsockname")
	api.getsockname = *(*fnGetsockname)(unsafe.Pointer(&p))
	p = proc("accept")
	api.accept = *(*fnAccept)(unsafe.Pointer(&p))
	p = proc("connect")
	api.connect = *(*fnConnect)(unsafe.Pointer(&p))
	p = proc("closesocket")
	api.closesocket = *(*fnClosesocket)(unsafe.Pointer(&p))
	p = proc("WSASend")
	api.wsaSend = *(*fnWSASend)(unsafe.Pointer(&p))
	p = proc("WSARecv")
	api.wsaRecv = *(*fnWSARecv)(unsafe.Pointer(&p))
	p = proc("WSAGetOverlappedResult")
	api.getOverlappedResult = *(*fnWSAGetOverlappedResult)(unsafe.Pointer(&p))
	return &api
}

func testMultiMFutexAndThreads() {
	println("step:multim:start")
	runtime.GOMAXPROCS(4)

	const workers = 8
	const iters = 2000
	var mu sync.Mutex
	var shared int
	var wg sync.WaitGroup
	var startBarrier atomic.Int32
	tids := make([]uint32, workers*2)

	for i := range workers {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			startBarrier.Add(1)
			for startBarrier.Load() < workers {
				runtime.Gosched()
			}
			tids[idx*2] = winGetCurrentThreadId()
			// Burn brief CPU work while recording OS thread IDs across parallel Ms.
			var spin uint64 = uint64(idx + 1)
			for k := 0; k < 600000; k++ {
				spin = spin*1664525 + 1013904223
			}
			tids[idx*2+1] = winGetCurrentThreadId()
			for range iters {
				mu.Lock()
				shared++
				mu.Unlock()
			}
			if spin == 0 {
				mu.Lock()
				shared += 0
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if shared != workers*iters {
		failCode("mutex counter mismatch", shared, workers*iters, 0)
	}
	distinct := make(map[uint32]bool)
	for _, tid := range tids {
		if tid == 0 {
			failCode("zero Win32 thread id", 0, 0, int(winGetLastError()))
		}
		distinct[tid] = true
	}
	if runtime.NumCPU() >= 2 && len(distinct) < 2 {
		failCode("expected >= 2 distinct Win32 OS threads", len(distinct), runtime.NumCPU(), 0)
	}
	println("step:multim:threads-ok")

	// Verify sync.Cond + STW GC storm exercising osFutexWait/Wake.
	var condMu sync.Mutex
	cond := sync.NewCond(&condMu)
	ready := false
	var condDone atomic.Int32
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			condMu.Lock()
			for !ready {
				cond.Wait()
			}
			condMu.Unlock()
			condDone.Add(1)
		}()
	}
	winSleepMs(5)
	runtime.GC()
	condMu.Lock()
	ready = true
	cond.Broadcast()
	condMu.Unlock()
	wg.Wait()
	if condDone.Load() != 4 {
		failCode("cond broadcast wake mismatch", int(condDone.Load()), 4, 0)
	}
	println("step:multim:cond-gc-ok")
}

var (
	keptCanceledMu  sync.Mutex
	keptCanceledOps []*wsaPollOp
)

func keepCanceledOp(op *wsaPollOp) {
	keptCanceledMu.Lock()
	keptCanceledOps = append(keptCanceledOps, op)
	keptCanceledMu.Unlock()
}

// cancelAndDrainOp cancels a pending IOCP socket operation and polls
// WSAGetOverlappedResult with fWait=0 (never fWait=1 on an IOCP socket with
// hEvent==NULL), keeping op and its buffer pinned until process exit.
func cancelAndDrainOp(api *ws2API, sock uintptr, op *wsaPollOp) {
	_ = winCancelIoEx(sock, unsafe.Pointer(&op.ov))
	for range 200 {
		ok := api.getOverlappedResult(sock, unsafe.Pointer(&op.ov), &op.qty, 0, &op.flags)
		if ok != 0 || api.getLastError() != winWSAIOIncomplete {
			break
		}
		winSleepMs(1)
	}
	keepCanceledOp(op)
}

func iocpSendAll(api *ws2API, sock, ctx uintptr, data []byte) {
	off := 0
	for off < len(data) {
		if err := pollReset(ctx, 'w'); err != 0 {
			failCode("pollReset write", err, 0, 0)
		}
		op := &wsaPollOp{
			ctx:     ctx,
			mode:    'w',
			buf:     winWSABuf{len: uint32(len(data) - off), buf: &data[off]},
			backing: data,
		}
		rc := api.wsaSend(sock, unsafe.Pointer(&op.buf), 1, nil, 0, unsafe.Pointer(&op.ov), nil)
		if rc != 0 {
			if wsaErr := api.getLastError(); wsaErr != winWSAIOPending {
				failCode("WSASend", int(rc), int(wsaErr), int(winGetLastError()))
			}
		}
		if perr := pollWait(ctx, 'w'); perr != 0 {
			cancelAndDrainOp(api, sock, op)
			failCode("pollWait write", perr, int(api.getLastError()), int(winGetLastError()))
		}
		ok := api.getOverlappedResult(sock, unsafe.Pointer(&op.ov), &op.qty, 0, &op.flags)
		qty := op.qty
		runtime.KeepAlive(op)
		if ok == 0 || qty == 0 {
			failCode("WSAGetOverlappedResult write", int(ok), int(api.getLastError()), int(qty))
		}
		off += int(qty)
	}
}

func iocpRecvFull(api *ws2API, sock, ctx uintptr, buf []byte, pendingCnt *atomic.Int64) int {
	off := 0
	for off < len(buf) {
		if err := pollReset(ctx, 'r'); err != 0 {
			return err
		}
		op := &wsaPollOp{
			ctx:     ctx,
			mode:    'r',
			buf:     winWSABuf{len: uint32(len(buf) - off), buf: &buf[off]},
			backing: buf,
		}
		rc := api.wsaRecv(sock, unsafe.Pointer(&op.buf), 1, nil, &op.flags, unsafe.Pointer(&op.ov), nil)
		if rc != 0 {
			if wsaErr := api.getLastError(); wsaErr != winWSAIOPending {
				failCode("WSARecv", int(rc), int(wsaErr), int(winGetLastError()))
			}
			if pendingCnt != nil {
				pendingCnt.Add(1)
			}
		}
		if perr := pollWait(ctx, 'r'); perr != 0 {
			cancelAndDrainOp(api, sock, op)
			return perr
		}
		ok := api.getOverlappedResult(sock, unsafe.Pointer(&op.ov), &op.qty, 0, &op.flags)
		qty := op.qty
		runtime.KeepAlive(op)
		if ok == 0 || qty == 0 {
			failCode("WSAGetOverlappedResult read", int(ok), int(api.getLastError()), int(qty))
		}
		off += int(qty)
	}
	return 0
}

func testIOCPLoopbackEchoDeadlineAndUnblock() {
	api := loadWS2()
	var wsaData [512]byte
	if rc := api.startup(0x0202, unsafe.Pointer(&wsaData[0])); rc != 0 {
		failCode("WSAStartup", int(rc), int(api.getLastError()), int(winGetLastError()))
	}
	defer api.cleanup()
	println("step:iocp:ws2-ok")

	pollServerInit()

	listenSock := api.socket(winAFInet, winSockStream, winIPProtoTCP)
	if listenSock == winInvalidSocket {
		failCode("socket(listen)", -1, int(api.getLastError()), int(winGetLastError()))
	}
	defer api.closesocket(listenSock)
	if pollIsDesc(listenSock) {
		failCode("pollIsDesc(listenSock)", 1, 0, 0)
	}

	var bindAddr winSockaddrIn
	bindAddr.family = winAFInet
	bindAddr.addr = [4]byte{127, 0, 0, 1}
	if rc := api.bind(listenSock, unsafe.Pointer(&bindAddr), int32(unsafe.Sizeof(bindAddr))); rc != 0 {
		failCode("bind loopback", int(rc), int(api.getLastError()), int(winGetLastError()))
	}
	if rc := api.listen(listenSock, 16); rc != 0 {
		failCode("listen", int(rc), int(api.getLastError()), int(winGetLastError()))
	}
	var boundAddr winSockaddrIn
	addrLen := int32(unsafe.Sizeof(boundAddr))
	if rc := api.getsockname(listenSock, unsafe.Pointer(&boundAddr), &addrLen); rc != 0 {
		failCode("getsockname", int(rc), int(api.getLastError()), int(winGetLastError()))
	}
	println("step:iocp:listen-ok")

	// 1. Concurrent loopback TCP echo across 4 connections + STW GC.
	const numConns = 4
	const rounds = 8
	var pendingIO atomic.Int64
	var srvWG, cliWG sync.WaitGroup

	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		for range numConns {
			conn := api.accept(listenSock, nil, nil)
			if conn == winInvalidSocket {
				failCode("accept", -1, int(api.getLastError()), int(winGetLastError()))
			}
			srvWG.Add(1)
			go func(s uintptr) {
				defer srvWG.Done()
				ctx, errno := pollOpen(s)
				if errno != 0 || ctx == 0 {
					failCode("pollOpen(server)", errno, int(api.getLastError()), int(winGetLastError()))
				}
				defer func() {
					api.closesocket(s)
					pollClose(ctx)
				}()
				buf := make([]byte, 32)
				for range rounds {
					if perr := iocpRecvFull(api, s, ctx, buf, &pendingIO); perr != 0 {
						failCode("server recv poll error", perr, int(api.getLastError()), 0)
					}
					for j := range buf {
						buf[j] ^= 0x5A
					}
					iocpSendAll(api, s, ctx, buf)
				}
			}(conn)
		}
	}()

	for c := range numConns {
		cliWG.Add(1)
		id := c
		go func() {
			defer cliWG.Done()
			s := api.socket(winAFInet, winSockStream, winIPProtoTCP)
			if s == winInvalidSocket {
				failCode("socket(client)", -1, int(api.getLastError()), int(winGetLastError()))
			}
			if rc := api.connect(s, unsafe.Pointer(&boundAddr), int32(unsafe.Sizeof(boundAddr))); rc != 0 {
				failCode("connect(client)", int(rc), int(api.getLastError()), int(winGetLastError()))
			}
			ctx, errno := pollOpen(s)
			if errno != 0 || ctx == 0 {
				failCode("pollOpen(client)", errno, int(api.getLastError()), int(winGetLastError()))
			}
			defer func() {
				api.closesocket(s)
				pollClose(ctx)
			}()
			req := make([]byte, 32)
			resp := make([]byte, 32)
			for r := range rounds {
				for j := range req {
					req[j] = byte(id*31 + r*7 + j)
				}
				if r == 0 {
					winSleepMs(5)
				}
				iocpSendAll(api, s, ctx, req)
				if perr := iocpRecvFull(api, s, ctx, resp, &pendingIO); perr != 0 {
					failCode("client recv poll error", perr, int(api.getLastError()), 0)
				}
				for j := range resp {
					if resp[j] != (req[j] ^ 0x5A) {
						failCode("echo payload mismatch", int(resp[j]), int(req[j]^0x5A), j)
					}
				}
				if r == rounds/2 {
					runtime.GC()
				}
			}
		}()
	}
	cliWG.Wait()
	srvWG.Wait()
	if pendingIO.Load() == 0 {
		failCode("expected async WSA_IO_PENDING IOCP completion", 0, 0, 0)
	}
	println("step:iocp:echo-ok")

	// 2. Read deadline timeout test on idle connected socket.
	var deadlinePeer uintptr
	var peerWG sync.WaitGroup
	peerWG.Add(1)
	go func() {
		defer peerWG.Done()
		deadlinePeer = api.accept(listenSock, nil, nil)
	}()
	idleCli := api.socket(winAFInet, winSockStream, winIPProtoTCP)
	if idleCli == winInvalidSocket {
		failCode("socket(deadline)", -1, int(api.getLastError()), int(winGetLastError()))
	}
	if rc := api.connect(idleCli, unsafe.Pointer(&boundAddr), int32(unsafe.Sizeof(boundAddr))); rc != 0 {
		failCode("connect(deadline)", int(rc), int(api.getLastError()), int(winGetLastError()))
	}
	peerWG.Wait()
	if deadlinePeer == winInvalidSocket {
		failCode("accept(deadline)", -1, int(api.getLastError()), int(winGetLastError()))
	}
	dCtx, dErrno := pollOpen(idleCli)
	if dErrno != 0 || dCtx == 0 {
		failCode("pollOpen(deadline)", dErrno, int(api.getLastError()), int(winGetLastError()))
	}
	// Defer pollClose(dCtx) until after the unblock test so a late canceled
	// IOCP packet for dCtx cannot collide with a reused pollDesc slot.
	defer pollClose(dCtx)
	pollSetDeadline(dCtx, 30_000_000, 'r')
	idleBuf := make([]byte, 16)
	if gotErr := iocpRecvFull(api, idleCli, dCtx, idleBuf, nil); gotErr != pollErrTimeout {
		failCode("read deadline mismatch", gotErr, pollErrTimeout, 0)
	}
	api.closesocket(idleCli)
	api.closesocket(deadlinePeer)
	println("step:iocp:deadline-ok")

	// 3. Explicit pollUnblock wakeup test.
	var unblockPeer uintptr
	peerWG.Add(1)
	go func() {
		defer peerWG.Done()
		unblockPeer = api.accept(listenSock, nil, nil)
	}()
	ubCli := api.socket(winAFInet, winSockStream, winIPProtoTCP)
	if ubCli == winInvalidSocket {
		failCode("socket(unblock)", -1, int(api.getLastError()), int(winGetLastError()))
	}
	if rc := api.connect(ubCli, unsafe.Pointer(&boundAddr), int32(unsafe.Sizeof(boundAddr))); rc != 0 {
		failCode("connect(unblock)", int(rc), int(api.getLastError()), int(winGetLastError()))
	}
	peerWG.Wait()
	if unblockPeer == winInvalidSocket {
		failCode("accept(unblock)", -1, int(api.getLastError()), int(winGetLastError()))
	}
	uCtx, uErrno := pollOpen(ubCli)
	if uErrno != 0 || uCtx == 0 {
		failCode("pollOpen(unblock)", uErrno, int(api.getLastError()), int(winGetLastError()))
	}
	if uCtx == dCtx {
		failCode("pollOpen(unblock) reused active dCtx", 0, 0, 0)
	}
	unblockStarted := make(chan struct{})
	unblockRes := make(chan int, 1)
	go func() {
		buf := make([]byte, 16)
		close(unblockStarted)
		unblockRes <- iocpRecvFull(api, ubCli, uCtx, buf, nil)
	}()
	<-unblockStarted
	winSleepMs(10)
	pollUnblock(uCtx)
	if got := <-unblockRes; got != pollErrClosing {
		failCode("pollUnblock mismatch", got, pollErrClosing, 0)
	}
	api.closesocket(ubCli)
	pollClose(uCtx)
	api.closesocket(unblockPeer)
	println("step:iocp:unblock-ok")
}

func main() {
	testMultiMFutexAndThreads()
	testIOCPLoopbackEchoDeadlineAndUnblock()
	println("windows-iocp-multim-ok")
}
`

// TestE2E_WindowsNetpollAndThreadingCrossTargetIR cross-compiles the full
// Windows IOCP + multi-M threading test module via `llgo ir` for windows/amd64,
// windows/arm64, and windows/386 on any host OS, verifying native IOCP,
// SRWLOCK/CV futex, and CreateThread declarations in the emitted runtime IR.
func TestE2E_WindowsNetpollAndThreadingCrossTargetIR(t *testing.T) {
	t.Parallel()
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/winiocp\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", windowsIOCPAndMultiMSource)

	targets := []struct {
		arch     string
		triple   string
		wantRTIR []string
	}{
		{
			arch:   "amd64",
			triple: "x86_64-pc-windows-msvc",
			wantRTIR: []string{
				`declare i64 @CreateIoCompletionPort(`,
				`declare i32 @GetQueuedCompletionStatusEx(`,
				`declare i32 @PostQueuedCompletionStatus(`,
				`declare i32 @SleepConditionVariableSRW(`,
				`declare void @AcquireSRWLockExclusive(`,
				`declare void @WakeConditionVariable(`,
				`declare void @WakeAllConditionVariable(`,
				`declare i64 @CreateThread(`,
				`declare i32 @CloseHandle(`,
				`declare void @GetCurrentThreadStackLimits(`,
			},
		},
		{
			arch:   "arm64",
			triple: "aarch64-pc-windows-msvc",
			wantRTIR: []string{
				`declare i64 @CreateIoCompletionPort(`,
				`declare i32 @GetQueuedCompletionStatusEx(`,
				`declare i32 @PostQueuedCompletionStatus(`,
				`declare i32 @SleepConditionVariableSRW(`,
				`declare i64 @CreateThread(`,
			},
		},
		{
			arch:   "386",
			triple: "i686-pc-windows-msvc",
			wantRTIR: []string{
				`declare x86_stdcallcc i32 @CreateIoCompletionPort(`,
				`declare x86_stdcallcc i32 @GetQueuedCompletionStatusEx(`,
				`declare x86_stdcallcc i32 @PostQueuedCompletionStatus(`,
				`declare x86_stdcallcc i32 @SleepConditionVariableSRW(`,
			},
		},
	}

	for _, tc := range targets {
		t.Run("windows_"+tc.arch, func(t *testing.T) {
			t.Parallel()
			irDump := llgoIR(t, buildOpts{
				Dir:    modDir,
				Opt:    "-O2",
				GC:     "precise",
				Coro:   "stackless",
				Triple: tc.triple,
				Env:    []string{"GOOS=windows", "GOARCH=" + tc.arch},
			})
			rtIR := extractPackageIR(irDump, "runtime")
			if rtIR == "" {
				t.Fatalf("failed to extract runtime package IR for windows/%s", tc.arch)
			}
			for _, want := range tc.wantRTIR {
				if !strings.Contains(rtIR, want) {
					t.Fatalf("windows/%s runtime IR missing %q", tc.arch, want)
				}
			}
		})
	}
}

// TestE2E_WindowsNativeMultiMAndIOCPLoopback compiles and executes the real
// Windows binary exercising Win32 CreateThread multi-M workers, SRWLOCK+CV
// futex contention, and native IOCP loopback TCP echo, deadlines, and unblock.
func TestE2E_WindowsNativeMultiMAndIOCPLoopback(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("native Windows IOCP execution test runs on Windows hosts")
	}
	modDir := t.TempDir()
	writeTestFile(t, modDir, "go.mod", "module example.com/winiocp\n\ngo 1.24\n")
	writeTestFile(t, modDir, "main.go", windowsIOCPAndMultiMSource)

	binPath, _ := llgoBuild(t, buildOpts{
		Dir:  modDir,
		Opt:  "-O2",
		GC:   "precise",
		Coro: "stackless",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := runBuiltBinaryCombinedOutput(ctx, binPath)
	got := strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n"))
	if err != nil {
		t.Fatalf("native Windows IOCP/multi-M binary failed: %v (ctx=%v)\noutput:\n%s", err, ctx.Err(), got)
	}
	wantMarkers := []string{
		"step:multim:start",
		"step:multim:threads-ok",
		"step:multim:cond-gc-ok",
		"step:iocp:ws2-ok",
		"step:iocp:listen-ok",
		"step:iocp:echo-ok",
		"step:iocp:deadline-ok",
		"step:iocp:unblock-ok",
		"windows-iocp-multim-ok",
	}
	for _, want := range wantMarkers {
		if !strings.Contains(got, want) {
			t.Fatalf("missing Windows step marker %q in output:\n%s", want, got)
		}
	}
	if !strings.HasSuffix(got, "windows-iocp-multim-ok") {
		t.Fatalf("unexpected Windows binary output suffix:\n%s", got)
	}
}
