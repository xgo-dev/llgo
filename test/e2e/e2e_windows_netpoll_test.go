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
	winAFInet        = 2
	winSockStream    = 1
	winIPProtoTCP    = 6
	winInvalidSocket = ^uintptr(0)
	winWSAIOPending  = 997
	pollErrClosing   = 1
	pollErrTimeout   = 2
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

// wsaPollOp matches GOROOT internal/poll.operation and runtime.winPollOperation.
type wsaPollOp struct {
	ov   winOverlapped
	ctx  uintptr
	mode int32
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

func cstr(s string) *byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return &b[0]
}

func loadWS2() *ws2API {
	mod := winLoadLibraryA(cstr("ws2_32.dll"))
	if mod == 0 {
		panic("LoadLibraryA(ws2_32.dll) failed")
	}
	proc := func(name string) unsafe.Pointer {
		p := winGetProcAddress(mod, cstr(name))
		if p == nil {
			panic("GetProcAddress failed: " + name)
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
	runtime.GOMAXPROCS(4)

	const workers = 8
	const iters = 2000
	var mu sync.Mutex
	var shared int
	var wg sync.WaitGroup
	var startBarrier atomic.Int32
	tids := make([]uint32, workers)

	for i := range workers {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			startBarrier.Add(1)
			for startBarrier.Load() < workers {
				runtime.Gosched()
			}
			// Burn brief CPU work while recording OS thread ID so parallel Ms run concurrently.
			var spin uint64 = uint64(idx + 1)
			for k := 0; k < 200000; k++ {
				spin = spin*1664525 + 1013904223
			}
			tids[idx] = winGetCurrentThreadId()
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
		panic("mutex contention counter mismatch")
	}
	distinct := make(map[uint32]bool)
	for _, tid := range tids {
		if tid == 0 {
			panic("zero Win32 thread id")
		}
		distinct[tid] = true
	}
	if runtime.NumCPU() >= 2 && len(distinct) < 2 {
		panic("expected >= 2 distinct Win32 worker OS threads")
	}

	// Verify sync.Cond + channel + STW GC storm exercising osFutexWait/Wake.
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
		panic("cond broadcast wake mismatch")
	}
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

func iocpSendAll(api *ws2API, sock, ctx uintptr, data []byte) {
	off := 0
	for off < len(data) {
		if err := pollReset(ctx, 'w'); err != 0 {
			panic("pollReset write failed")
		}
		op := &wsaPollOp{ctx: ctx, mode: 'w'}
		wb := &winWSABuf{len: uint32(len(data) - off), buf: &data[off]}
		var sent uint32
		rc := api.wsaSend(sock, unsafe.Pointer(wb), 1, &sent, 0, unsafe.Pointer(&op.ov), nil)
		if rc != 0 && api.getLastError() != winWSAIOPending {
			panic("WSASend failed")
		}
		if perr := pollWait(ctx, 'w'); perr != 0 {
			winCancelIoEx(sock, unsafe.Pointer(&op.ov))
			var qty, flags uint32
			api.getOverlappedResult(sock, unsafe.Pointer(&op.ov), &qty, 1, &flags)
			keepCanceledOp(op)
			panic("pollWait write unexpected error")
		}
		var qty, flags uint32
		ok := api.getOverlappedResult(sock, unsafe.Pointer(&op.ov), &qty, 0, &flags)
		runtime.KeepAlive(op)
		runtime.KeepAlive(wb)
		runtime.KeepAlive(data)
		if ok == 0 || qty == 0 {
			panic("WSAGetOverlappedResult write failed")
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
		op := &wsaPollOp{ctx: ctx, mode: 'r'}
		wb := &winWSABuf{len: uint32(len(buf) - off), buf: &buf[off]}
		var recvd, flags uint32
		rc := api.wsaRecv(sock, unsafe.Pointer(wb), 1, &recvd, &flags, unsafe.Pointer(&op.ov), nil)
		if rc != 0 {
			if api.getLastError() != winWSAIOPending {
				panic("WSARecv failed")
			}
			if pendingCnt != nil {
				pendingCnt.Add(1)
			}
		}
		if perr := pollWait(ctx, 'r'); perr != 0 {
			winCancelIoEx(sock, unsafe.Pointer(&op.ov))
			var qty, rflags uint32
			api.getOverlappedResult(sock, unsafe.Pointer(&op.ov), &qty, 1, &rflags)
			keepCanceledOp(op)
			runtime.KeepAlive(wb)
			runtime.KeepAlive(buf)
			return perr
		}
		var qty, rflags uint32
		ok := api.getOverlappedResult(sock, unsafe.Pointer(&op.ov), &qty, 0, &rflags)
		runtime.KeepAlive(op)
		runtime.KeepAlive(wb)
		runtime.KeepAlive(buf)
		if ok == 0 || qty == 0 {
			panic("WSAGetOverlappedResult read failed")
		}
		off += int(qty)
	}
	return 0
}

func testIOCPLoopbackEchoDeadlineAndUnblock() {
	api := loadWS2()
	var wsaData [512]byte
	if api.startup(0x0202, unsafe.Pointer(&wsaData[0])) != 0 {
		panic("WSAStartup failed")
	}
	defer api.cleanup()

	pollServerInit()

	listenSock := api.socket(winAFInet, winSockStream, winIPProtoTCP)
	if listenSock == winInvalidSocket {
		panic("socket(listen) failed")
	}
	defer api.closesocket(listenSock)
	if pollIsDesc(listenSock) {
		panic("socket handle misidentified as poll descriptor")
	}

	var bindAddr winSockaddrIn
	bindAddr.family = winAFInet
	bindAddr.addr = [4]byte{127, 0, 0, 1}
	if api.bind(listenSock, unsafe.Pointer(&bindAddr), int32(unsafe.Sizeof(bindAddr))) != 0 {
		panic("bind loopback failed")
	}
	if api.listen(listenSock, 16) != 0 {
		panic("listen failed")
	}
	var boundAddr winSockaddrIn
	addrLen := int32(unsafe.Sizeof(boundAddr))
	if api.getsockname(listenSock, unsafe.Pointer(&boundAddr), &addrLen) != 0 {
		panic("getsockname failed")
	}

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
				panic("accept failed")
			}
			srvWG.Add(1)
			go func(s uintptr) {
				defer srvWG.Done()
				ctx, errno := pollOpen(s)
				if errno != 0 || ctx == 0 {
					panic("pollOpen(server) failed")
				}
				defer func() {
					api.closesocket(s)
					pollClose(ctx)
				}()
				buf := make([]byte, 32)
				for range rounds {
					if perr := iocpRecvFull(api, s, ctx, buf, &pendingIO); perr != 0 {
						panic("server recv unexpected poll error")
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
				panic("socket(client) failed")
			}
			if api.connect(s, unsafe.Pointer(&boundAddr), int32(unsafe.Sizeof(boundAddr))) != 0 {
				panic("connect failed")
			}
			ctx, errno := pollOpen(s)
			if errno != 0 || ctx == 0 {
				panic("pollOpen(client) failed")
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
					// Brief pause lets server WSARecv park in WSA_IO_PENDING on IOCP.
					winSleepMs(5)
				}
				iocpSendAll(api, s, ctx, req)
				if perr := iocpRecvFull(api, s, ctx, resp, &pendingIO); perr != 0 {
					panic("client recv unexpected poll error")
				}
				for j := range resp {
					if resp[j] != (req[j] ^ 0x5A) {
						panic("echo payload mismatch")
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
		panic("expected >= 1 asynchronous WSA_IO_PENDING IOCP completion")
	}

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
		panic("socket(deadline) failed")
	}
	if api.connect(idleCli, unsafe.Pointer(&boundAddr), int32(unsafe.Sizeof(boundAddr))) != 0 {
		panic("connect(deadline) failed")
	}
	peerWG.Wait()
	if deadlinePeer == winInvalidSocket {
		panic("accept(deadline) failed")
	}
	dCtx, dErrno := pollOpen(idleCli)
	if dErrno != 0 || dCtx == 0 {
		panic("pollOpen(deadline) failed")
	}
	pollSetDeadline(dCtx, 30_000_000, 'r')
	idleBuf := make([]byte, 16)
	if gotErr := iocpRecvFull(api, idleCli, dCtx, idleBuf, nil); gotErr != pollErrTimeout {
		panic("expected pollErrTimeout from read deadline")
	}
	api.closesocket(idleCli)
	pollClose(dCtx)
	api.closesocket(deadlinePeer)

	// 3. Explicit pollUnblock wakeup test.
	var unblockPeer uintptr
	peerWG.Add(1)
	go func() {
		defer peerWG.Done()
		unblockPeer = api.accept(listenSock, nil, nil)
	}()
	ubCli := api.socket(winAFInet, winSockStream, winIPProtoTCP)
	if ubCli == winInvalidSocket {
		panic("socket(unblock) failed")
	}
	if api.connect(ubCli, unsafe.Pointer(&boundAddr), int32(unsafe.Sizeof(boundAddr))) != 0 {
		panic("connect(unblock) failed")
	}
	peerWG.Wait()
	if unblockPeer == winInvalidSocket {
		panic("accept(unblock) failed")
	}
	uCtx, uErrno := pollOpen(ubCli)
	if uErrno != 0 || uCtx == 0 {
		panic("pollOpen(unblock) failed")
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
		panic("expected pollErrClosing from pollUnblock")
	}
	api.closesocket(ubCli)
	pollClose(uCtx)
	api.closesocket(unblockPeer)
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
	if err != nil {
		t.Fatalf("native Windows IOCP/multi-M binary failed: %v\noutput:\n%s", err, string(out))
	}
	got := strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n"))
	if got != "windows-iocp-multim-ok" {
		t.Fatalf("unexpected Windows binary output: got %q, want %q", got, "windows-iocp-multim-ok")
	}
}
