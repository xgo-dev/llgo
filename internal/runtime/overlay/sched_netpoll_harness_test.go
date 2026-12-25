package overlay_test

// C test harness for TestNativeSchedChanTimerNetpollExecution exercising the
// pure-Go stackless coroutine scheduler, channels, randomized selectgo,
// min-heap timers, real kqueue/epoll netpoll on OS pipes, cframe pool, Goexit,
// semaphores, and notifyList directly at native machine-code level.
const schedNetpollHarnessC = `
#include <fcntl.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

typedef struct {
	uintptr_t size;
	uintptr_t ptrBytes;
	uint32_t  hash;
	uint8_t   tflag;
	uint8_t   align;
	uint8_t   fieldAlign;
	uint8_t   kind;
	void     *equal;
	void     *gcData;
	int32_t   str;
	int32_t   ptrToThis;
} abiType;

typedef struct {
	void     *child;
	uintptr_t resume;
	int32_t   state;
	uint32_t  flags;
} coroFrameHeader;

typedef struct {
	void *gcFrame;
	void *suspFrame;
	void *m;
	void *curG;
	void *closureCtx;
} tlsState;

typedef int32_t (*resumeFn)(void *tls, void *frame, void *retOut);

// LLVM multi-return {i1, i1} returns in (x0, x1) on arm64 / (rax, rdx) on amd64.
typedef struct {
	uintptr_t selected;
	uintptr_t received;
} recvCallRes;

// Packed memory layout written into retOut by leafChanRecvResume (Go struct{bool; bool}).
typedef struct {
	int8_t selected;
	int8_t received;
} recvSlotRes;

typedef struct {
	intptr_t chosen;
	int8_t   recvOK;
} selectRes;

typedef struct {
	intptr_t dir;
	void    *typ;
	void    *ch;
	void    *val;
} rtSelectCase;

typedef struct {
	uintptr_t ctx;
	intptr_t  err;
} pollOpenRes;

typedef struct {
	uint32_t wait;
	uint32_t notify;
} rtNotifyList;

extern tlsState *rt_tlsPtr(void) __asm__("__SYM__runtime.tlsPtr");
extern void *rt_coroPoolAlloc(uintptr_t sz) __asm__("__SYM__runtime.coroPoolAlloc");
extern void rt_coroPoolFree(void *p) __asm__("__SYM__runtime.coroPoolFree");
extern void rt_coroPoolStats(uint64_t *a, uint64_t *f, uint64_t *r, uint64_t *c) __asm__("__SYM__runtime.coroPoolStats");
extern void rt_coroSuspend(int32_t state, void *frame) __asm__("__SYM__runtime.coroSuspend");
extern void rt_newproc(void *fn, void *arg) __asm__("__SYM__runtime.newproc");
extern void rt_scheduleLoop(void) __asm__("__SYM__runtime.rtScheduleLoop");
extern uint8_t rt_scheduleStep(uint8_t allowBlock) __asm__("__SYM__runtime.rtScheduleStep");
static void wait_parked(int *p) { while (!__atomic_load_n(p, __ATOMIC_ACQUIRE)) rt_scheduleStep(0); }
extern void rt_Gosched(void) __asm__("__SYM__runtime.Gosched");
extern void rt_Goexit(void) __asm__("__SYM__runtime.Goexit");
extern intptr_t rt_NumGoroutine(void) __asm__("__SYM__runtime.NumGoroutine");
extern int64_t rt_osNanotime(void) __asm__("__SYM__runtime.osNanotime");

extern void *rt_makechan(void *elemRTTI, intptr_t size) __asm__("__SYM__runtime.makechan");
extern int8_t rt_chansend(void *ch, void *val, int8_t block) __asm__("__SYM__runtime.chansend");
extern recvCallRes rt_chanrecv(void *ch, void *val, int8_t block) __asm__("__SYM__runtime.chanrecv");
extern void rt_closechan(void *ch) __asm__("__SYM__runtime.closechan");
extern intptr_t rt_chanlen(void *ch) __asm__("__SYM__runtime.chanlen");
extern selectRes rt_selectgo(void *cas0, intptr_t ncases) __asm__("__SYM__runtime.selectgo");

extern void rt_semaAcquire(uint32_t *s, int8_t lifo) __asm__("__SYM__runtime.rtSemaAcquire");
extern void rt_semaRelease(uint32_t *s, int8_t handoff) __asm__("__SYM__runtime.rtSemaRelease");
extern uint32_t rt_notifyAdd(void *l) __asm__("__SYM__runtime.rtNotifyAdd");
extern void rt_notifyWait(void *l, uint32_t t) __asm__("__SYM__runtime.rtNotifyWait");
extern void rt_notifyAll(void *l) __asm__("__SYM__runtime.rtNotifyAll");

extern void *rt_timerNewRaw(int64_t when, int64_t period, void *cb, void *arg) __asm__("__SYM__runtime.rtTimerNewRaw");
extern int8_t rt_timerStop(void *tm) __asm__("__SYM__runtime.rtTimerStop");
extern int8_t rt_timerReset(void *tm, int64_t when, int64_t period) __asm__("__SYM__runtime.rtTimerReset");

extern pollOpenRes rt_pollOpen(uintptr_t fd) __asm__("__SYM__runtime.rtPollOpen");
extern void rt_pollClose(uintptr_t ctx) __asm__("__SYM__runtime.rtPollClose");
extern intptr_t rt_pollWait(uintptr_t ctx, intptr_t mode) __asm__("__SYM__runtime.rtPollWait");
extern void rt_pollSetDeadline(uintptr_t ctx, int64_t d, intptr_t mode) __asm__("__SYM__runtime.rtPollSetDeadline");
extern void rt_pollUnblock(uintptr_t ctx) __asm__("__SYM__runtime.rtPollUnblock");

static void die(const char *msg) {
	fprintf(stderr, "FAIL: %s\n", msg);
	exit(1);
}

static abiType i64Type = {.size = 8, .kind = 6};

static int32_t drive_child(tlsState *tls, coroFrameHeader *parent, void *retOut) {
	coroFrameHeader *child = (coroFrameHeader *)parent->child;
	resumeFn fn = (resumeFn)child->resume;
	int32_t st = fn(tls, child, retOut);
	if (st != 0) return 1;
	parent->child = NULL;
	rt_coroPoolFree(child);
	return 0;
}

// --- Test 1: Unbuffered Ping-Pong Rendezvous across 2 Coroutines ---

typedef struct {
	void   *chPing;
	void   *chPong;
	int64_t sendBuf;
	int64_t recvBuf;
	int64_t sum;
	int     rounds;
} pingCtx;

typedef struct {
	coroFrameHeader hdr;
	pingCtx        *ctx;
	int             i;
} pingFrame;

static int32_t ping_resume(void *tlsRaw, void *frameRaw, void *retOut) {
	(void)retOut;
	tlsState *tls = (tlsState *)tlsRaw;
	pingFrame *f = (pingFrame *)frameRaw;
	if (f->hdr.state == 1) {
		int8_t ok = 0;
		if (drive_child(tls, &f->hdr, &ok) != 0) return 1;
		goto after_send;
	}
	if (f->hdr.state == 2) {
		recvSlotRes r = {0, 0};
		if (drive_child(tls, &f->hdr, &r) != 0) return 1;
		if (!r.selected || !r.received) die("ping recv failed");
		goto after_recv;
	}
	die("ping bad state");
	return 0;

loop_top:
	if (f->i >= f->ctx->rounds) return 0;
	f->ctx->sendBuf = (int64_t)(f->i + 1);
	(void)rt_chansend(f->ctx->chPing, &f->ctx->sendBuf, 1);
	if (tls->suspFrame != NULL) {
		f->hdr.child = tls->suspFrame;
		tls->suspFrame = NULL;
		f->hdr.state = 1;
		return 1;
	}
after_send:
	(void)rt_chanrecv(f->ctx->chPong, &f->ctx->recvBuf, 1);
	if (tls->suspFrame != NULL) {
		f->hdr.child = tls->suspFrame;
		tls->suspFrame = NULL;
		f->hdr.state = 2;
		return 1;
	}
after_recv:
	f->ctx->sum += f->ctx->recvBuf;
	f->i++;
	goto loop_top;
}

static void ping_entry(void *arg) {
	pingCtx *ctx = (pingCtx *)arg;
	tlsState *tls = rt_tlsPtr();
	for (int i = 0; i < ctx->rounds; i++) {
		ctx->sendBuf = (int64_t)(i + 1);
		(void)rt_chansend(ctx->chPing, &ctx->sendBuf, 1);
		if (tls->suspFrame != NULL) {
			pingFrame *f = (pingFrame *)rt_coroPoolAlloc(sizeof(pingFrame));
			f->hdr.child = tls->suspFrame;
			f->hdr.resume = (uintptr_t)&ping_resume;
			f->hdr.state = 1;
			f->ctx = ctx;
			f->i = i;
			tls->suspFrame = f;
			rt_coroSuspend(1, f);
			return;
		}
		(void)rt_chanrecv(ctx->chPong, &ctx->recvBuf, 1);
		if (tls->suspFrame != NULL) {
			pingFrame *f = (pingFrame *)rt_coroPoolAlloc(sizeof(pingFrame));
			f->hdr.child = tls->suspFrame;
			f->hdr.resume = (uintptr_t)&ping_resume;
			f->hdr.state = 2;
			f->ctx = ctx;
			f->i = i;
			tls->suspFrame = f;
			rt_coroSuspend(2, f);
			return;
		}
		ctx->sum += ctx->recvBuf;
	}
}

static int32_t pong_resume(void *tlsRaw, void *frameRaw, void *retOut) {
	(void)retOut;
	tlsState *tls = (tlsState *)tlsRaw;
	pingFrame *f = (pingFrame *)frameRaw;
	if (f->hdr.state == 1) {
		recvSlotRes r = {0, 0};
		if (drive_child(tls, &f->hdr, &r) != 0) return 1;
		if (!r.selected || !r.received) die("pong recv not ok");
		goto after_recv;
	}
	if (f->hdr.state == 2) {
		int8_t ok = 0;
		if (drive_child(tls, &f->hdr, &ok) != 0) return 1;
		goto after_send;
	}
	die("pong bad state");
	return 0;

loop_top:
	if (f->i >= f->ctx->rounds) return 0;
	(void)rt_chanrecv(f->ctx->chPing, &f->ctx->recvBuf, 1);
	if (tls->suspFrame != NULL) {
		f->hdr.child = tls->suspFrame;
		tls->suspFrame = NULL;
		f->hdr.state = 1;
		return 1;
	}
after_recv:
	f->ctx->sendBuf = f->ctx->recvBuf * 10;
	(void)rt_chansend(f->ctx->chPong, &f->ctx->sendBuf, 1);
	if (tls->suspFrame != NULL) {
		f->hdr.child = tls->suspFrame;
		tls->suspFrame = NULL;
		f->hdr.state = 2;
		return 1;
	}
after_send:
	f->i++;
	goto loop_top;
}

static void pong_entry(void *arg) {
	pingCtx *ctx = (pingCtx *)arg;
	tlsState *tls = rt_tlsPtr();
	for (int i = 0; i < ctx->rounds; i++) {
		(void)rt_chanrecv(ctx->chPing, &ctx->recvBuf, 1);
		if (tls->suspFrame != NULL) {
			pingFrame *f = (pingFrame *)rt_coroPoolAlloc(sizeof(pingFrame));
			f->hdr.child = tls->suspFrame;
			f->hdr.resume = (uintptr_t)&pong_resume;
			f->hdr.state = 1;
			f->ctx = ctx;
			f->i = i;
			tls->suspFrame = f;
			rt_coroSuspend(1, f);
			return;
		}
		ctx->sendBuf = ctx->recvBuf * 10;
		(void)rt_chansend(ctx->chPong, &ctx->sendBuf, 1);
		if (tls->suspFrame != NULL) {
			pingFrame *f = (pingFrame *)rt_coroPoolAlloc(sizeof(pingFrame));
			f->hdr.child = tls->suspFrame;
			f->hdr.resume = (uintptr_t)&pong_resume;
			f->hdr.state = 2;
			f->ctx = ctx;
			f->i = i;
			tls->suspFrame = f;
			rt_coroSuspend(2, f);
			return;
		}
	}
}

static void test_unbuffered_pingpong(void) {
	void *chPing = rt_makechan(&i64Type, 0);
	void *chPong = rt_makechan(&i64Type, 0);
	pingCtx pctx = {.chPing = chPing, .chPong = chPong, .rounds = 5};
	pingCtx qctx = {.chPing = chPing, .chPong = chPong, .rounds = 5};
	rt_newproc((void *)&ping_entry, &pctx);
	rt_newproc((void *)&pong_entry, &qctx);
	rt_scheduleLoop();
	if (pctx.sum != 150) die("unbuffered pingpong sum != 150");
	if (rt_NumGoroutine() != 1) die("NumGoroutine != 1 after pingpong");
	printf("PASS unbuffered_pingpong sum=%lld\n", (long long)pctx.sum);
}

// --- Test 2: Buffered Channel + closechan Waking Blocked Receivers ---

typedef struct {
	void   *ch;
	int64_t val;
	int8_t  ok;
	int     parked;
	int     done;
} recvWaiterCtx;

typedef struct {
	coroFrameHeader hdr;
	recvWaiterCtx  *ctx;
} recvWaiterFrame;

static int32_t recv_waiter_resume(void *tlsRaw, void *frameRaw, void *retOut) {
	(void)retOut;
	tlsState *tls = (tlsState *)tlsRaw;
	recvWaiterFrame *f = (recvWaiterFrame *)frameRaw;
	recvSlotRes r = {0, 0};
	if (drive_child(tls, &f->hdr, &r) != 0) return 1;
	f->ctx->ok = r.received;
	f->ctx->done = 1;
	return 0;
}

static void recv_waiter_entry(void *arg) {
	recvWaiterCtx *ctx = (recvWaiterCtx *)arg;
	tlsState *tls = rt_tlsPtr();
	ctx->val = -1;
	recvCallRes r = rt_chanrecv(ctx->ch, &ctx->val, 1);
	if (tls->suspFrame != NULL) {
		ctx->parked = 1;
		recvWaiterFrame *f = (recvWaiterFrame *)rt_coroPoolAlloc(sizeof(recvWaiterFrame));
		f->hdr.child = tls->suspFrame;
		f->hdr.resume = (uintptr_t)&recv_waiter_resume;
		f->hdr.state = 1;
		f->ctx = ctx;
		tls->suspFrame = f;
		rt_coroSuspend(1, f);
		return;
	}
	ctx->ok = (int8_t)(r.received & 1);
	ctx->done = 1;
}

static void buffered_closer_entry(void *arg) {
	int64_t v = 777;
	rt_chansend(arg, &v, 1);
	rt_closechan(arg);
}

static void test_buffered_and_closechan(void) {
	void *ch = rt_makechan(&i64Type, 2);
	int64_t a = 11, b = 22, out = 0;
	if (!rt_chansend(ch, &a, 0) || !rt_chansend(ch, &b, 0)) die("buffered send within cap failed");
	if (rt_chansend(ch, &a, 0)) die("non-blocking send on full buffered chan succeeded");
	if (rt_chanlen(ch) != 2) die("buffered chanlen != 2");
	recvCallRes r1 = rt_chanrecv(ch, &out, 0);
	if (!(r1.selected & 1) || !(r1.received & 1) || out != 11) die("buffered fifo pop 1 mismatch");
	recvCallRes r2 = rt_chanrecv(ch, &out, 0);
	if (!(r2.selected & 1) || !(r2.received & 1) || out != 22) die("buffered fifo pop 2 mismatch");

	recvWaiterCtx w1 = {.ch = ch}, w2 = {.ch = ch};
	rt_newproc((void *)&recv_waiter_entry, &w1);
	rt_newproc((void *)&recv_waiter_entry, &w2);
	rt_scheduleLoop();
	if (!w1.parked || !w2.parked || w1.done || w2.done) die("expected both receivers parked");
	rt_newproc((void *)&buffered_closer_entry, ch);
	rt_scheduleLoop();
	if (!w1.done || !w2.done) die("closechan did not wake all blocked receivers");
	int got777 = (w1.ok && w1.val == 777) + (w2.ok && w2.val == 777);
	int gotClosed = (!w1.ok && w1.val == 0) + (!w2.ok && w2.val == 0);
	if (got777 != 1 || gotClosed != 1) die("expected 1 delivered 777 and 1 closed zero");
	printf("PASS buffered_closechan\n");
}

// --- Test 3: Randomized selectgo (64 trials) + Blocking selectgo ---

typedef struct {
	void    *chA;
	void    *chB;
	int64_t  valA;
	int64_t  valB;
	intptr_t chosen;
	int8_t   ok;
	int      parked;
	int      done;
} blockSelCtx;

typedef struct {
	coroFrameHeader hdr;
	blockSelCtx    *ctx;
} blockSelFrame;

static int32_t block_sel_resume(void *tlsRaw, void *frameRaw, void *retOut) {
	(void)retOut;
	tlsState *tls = (tlsState *)tlsRaw;
	blockSelFrame *f = (blockSelFrame *)frameRaw;
	selectRes sr = {-1, 0};
	if (drive_child(tls, &f->hdr, &sr) != 0) return 1;
	f->ctx->chosen = sr.chosen;
	f->ctx->ok = sr.recvOK;
	f->ctx->done = 1;
	return 0;
}

static void block_sel_entry(void *arg) {
	blockSelCtx *ctx = (blockSelCtx *)arg;
	tlsState *tls = rt_tlsPtr();
	rtSelectCase cases[2] = {
		{.dir = 2, .ch = ctx->chA, .val = &ctx->valA},
		{.dir = 2, .ch = ctx->chB, .val = &ctx->valB},
	};
	selectRes sr = rt_selectgo(cases, 2);
	if (tls->suspFrame != NULL) {
		__atomic_store_n(&ctx->parked, 1, __ATOMIC_RELEASE);
		blockSelFrame *f = (blockSelFrame *)rt_coroPoolAlloc(sizeof(blockSelFrame));
		f->hdr.child = tls->suspFrame;
		f->hdr.resume = (uintptr_t)&block_sel_resume;
		f->hdr.state = 1;
		f->ctx = ctx;
		tls->suspFrame = f;
		rt_coroSuspend(1, f);
		return;
	}
	ctx->chosen = sr.chosen;
	ctx->ok = sr.recvOK;
	ctx->done = 1;
}

static void send_b_entry(void *arg) {
	int64_t v = 9876;
	rt_chansend(arg, &v, 1);
}

static void test_select_random_and_blocking(void) {
	void *c0 = rt_makechan(&i64Type, 64);
	void *c1 = rt_makechan(&i64Type, 64);
	for (int64_t i = 0; i < 64; i++) {
		int64_t v0 = 100 + i, v1 = 200 + i;
		rt_chansend(c0, &v0, 0);
		rt_chansend(c1, &v1, 0);
	}
	int hits0 = 0, hits1 = 0;
	for (int i = 0; i < 64; i++) {
		int64_t v0 = 0, v1 = 0;
		rtSelectCase cases[2] = {
			{.dir = 2, .ch = c0, .val = &v0},
			{.dir = 2, .ch = c1, .val = &v1},
		};
		selectRes sr = rt_selectgo(cases, 2);
		if (!(sr.recvOK & 1)) die("selectgo ready recv not ok");
		if (sr.chosen == 0) hits0++;
		else if (sr.chosen == 1) hits1++;
		else die("selectgo invalid chosen index");
	}
	if (hits0 == 0 || hits1 == 0 || hits0 + hits1 != 64) {
		die("selectgo did not choose non-deterministically across both cases");
	}

	void *emptyCh = rt_makechan(&i64Type, 0);
	int64_t tmp = 0;
	rtSelectCase def0[2] = {{.dir = 2, .ch = emptyCh, .val = &tmp}, {.dir = 0}};
	if (rt_selectgo(def0, 2).chosen != 1) die("selectgo dir==0 default failed");
	rtSelectCase def3[2] = {{.dir = 2, .ch = emptyCh, .val = &tmp}, {.dir = 3}};
	if (rt_selectgo(def3, 2).chosen != 1) die("selectgo dir==3 default failed");

	void *chA = rt_makechan(&i64Type, 0);
	void *chB = rt_makechan(&i64Type, 0);
	blockSelCtx sctx = {.chA = chA, .chB = chB};
	rt_newproc((void *)&block_sel_entry, &sctx);
	wait_parked(&sctx.parked);
	rt_newproc((void *)&send_b_entry, chB);
	rt_scheduleLoop();
	if (!sctx.done || !sctx.parked || sctx.chosen != 1 || !(sctx.ok & 1) || sctx.valB != 9876) {
		die("blocking selectgo did not park and wake on chB with 9876");
	}
	int64_t probe = 42;
	if (rt_chansend(chA, &probe, 0)) die("losing sudog leaked on chA.recvq");
	printf("PASS select_random_and_blocking hits0=%d hits1=%d\n", hits0, hits1);
}

// --- Test 4: Min-Heap Timer Firing Order, stopTimer, resetTimer ---

static int timerLog[8];
static int timerLogLen = 0;

static void on_timer(void *arg) {
	int id = (int)(intptr_t)arg;
	if (timerLogLen < 8) timerLog[timerLogLen++] = id;
}

static void test_timers(void) {
	int64_t now = rt_osNanotime();
	(void)rt_timerNewRaw(now + 45000000LL,  0, (void *)&on_timer, (void *)(intptr_t)3);
	(void)rt_timerNewRaw(now + 15000000LL,  0, (void *)&on_timer, (void *)(intptr_t)1);
	void *tX = rt_timerNewRaw(now + 500000000LL, 0, (void *)&on_timer, (void *)(intptr_t)99);
	void *t2 = rt_timerNewRaw(now + 500000000LL, 0, (void *)&on_timer, (void *)(intptr_t)2);
	if (!rt_timerStop(tX)) die("rtTimerStop active timer returned false");
	if (rt_timerStop(tX)) die("rtTimerStop already stopped timer returned true");
	if (!rt_timerReset(t2, now + 30000000LL, 0)) die("rtTimerReset active timer returned false");
	rt_scheduleLoop();
	if (timerLogLen != 3 || timerLog[0] != 1 || timerLog[1] != 2 || timerLog[2] != 3) {
		fprintf(stderr, "timerLogLen=%d log=[%d,%d,%d]\n", timerLogLen, timerLog[0], timerLog[1], timerLog[2]);
		die("min-heap timers did not fire in deadline order [1,2,3]");
	}
	printf("PASS timer_minheap_order_stop_reset order=[%d,%d,%d]\n", timerLog[0], timerLog[1], timerLog[2]);
}

// --- Test 5: Real kqueue/epoll Netpoll on OS Pipes ---

typedef struct {
	uintptr_t ctx;
	int       fd;
	intptr_t  pollErr;
	int       parked;
	int       done;
	char      buf[16];
	ssize_t   nread;
} pollReaderCtx;

typedef struct {
	coroFrameHeader hdr;
	pollReaderCtx  *ctx;
} pollReaderFrame;

static int32_t poll_reader_resume(void *tlsRaw, void *frameRaw, void *retOut) {
	(void)retOut;
	tlsState *tls = (tlsState *)tlsRaw;
	pollReaderFrame *f = (pollReaderFrame *)frameRaw;
	intptr_t perr = -1;
	if (drive_child(tls, &f->hdr, &perr) != 0) return 1;
	f->ctx->pollErr = perr;
	if (perr == 0 && f->ctx->fd >= 0) {
		f->ctx->nread = read(f->ctx->fd, f->ctx->buf, 9);
	}
	f->ctx->done = 1;
	return 0;
}

static void poll_reader_entry(void *arg) {
	pollReaderCtx *ctx = (pollReaderCtx *)arg;
	tlsState *tls = rt_tlsPtr();
	intptr_t perr = rt_pollWait(ctx->ctx, 'r');
	if (tls->suspFrame != NULL) {
		__atomic_store_n(&ctx->parked, 1, __ATOMIC_RELEASE);
		pollReaderFrame *f = (pollReaderFrame *)rt_coroPoolAlloc(sizeof(pollReaderFrame));
		f->hdr.child = tls->suspFrame;
		f->hdr.resume = (uintptr_t)&poll_reader_resume;
		f->hdr.state = 1;
		f->ctx = ctx;
		tls->suspFrame = f;
		rt_coroSuspend(1, f);
		return;
	}
	ctx->pollErr = perr;
	if (perr == 0 && ctx->fd >= 0) {
		ctx->nread = read(ctx->fd, ctx->buf, 9);
	}
	ctx->done = 1;
}

static void pipe_writer_entry(void *arg) {
	if (write((int)(intptr_t)arg, "KQUEUE-OK", 9) != 9) die("pipe write failed");
}

static void pipe_unblocker_entry(void *arg) {
	rt_pollUnblock((uintptr_t)arg);
}

static void test_netpoll_pipes(void) {
	int fds[2];
	if (pipe(fds) != 0) die("pipe A failed");
	fcntl(fds[0], F_SETFL, O_NONBLOCK);
	pollOpenRes po = rt_pollOpen((uintptr_t)fds[0]);
	if (po.err != 0 || po.ctx == 0) die("rtPollOpen pipe A failed");
	pollReaderCtx rctx = {.ctx = po.ctx, .fd = fds[0], .pollErr = -1};
	rt_newproc((void *)&poll_reader_entry, &rctx);
	wait_parked(&rctx.parked);
	rt_newproc((void *)&pipe_writer_entry, (void *)(intptr_t)fds[1]);
	rt_scheduleLoop();
	if (!rctx.done || !rctx.parked || rctx.pollErr != 0 || rctx.nread != 9 || memcmp(rctx.buf, "KQUEUE-OK", 9) != 0) {
		die("netpoll EVFILT_READ park/wakeup or pipe read mismatch");
	}
	rt_pollClose(po.ctx);
	close(fds[0]);
	close(fds[1]);

	int fds2[2];
	if (pipe(fds2) != 0) die("pipe B failed");
	fcntl(fds2[0], F_SETFL, O_NONBLOCK);
	pollOpenRes po2 = rt_pollOpen((uintptr_t)fds2[0]);
	if (po2.err != 0 || po2.ctx == 0) die("rtPollOpen pipe B failed");
	rt_pollSetDeadline(po2.ctx, 8000000LL, 'r');
	pollReaderCtx tctx = {.ctx = po2.ctx, .fd = -1, .pollErr = -1};
	rt_newproc((void *)&poll_reader_entry, &tctx);
	rt_scheduleLoop();
	if (!tctx.done || !tctx.parked || tctx.pollErr != 2) die("netpoll deadline timeout mismatch");
	rt_pollClose(po2.ctx);
	close(fds2[0]);
	close(fds2[1]);

	int fds3[2];
	if (pipe(fds3) != 0) die("pipe C failed");
	fcntl(fds3[0], F_SETFL, O_NONBLOCK);
	pollOpenRes po3 = rt_pollOpen((uintptr_t)fds3[0]);
	if (po3.err != 0 || po3.ctx == 0) die("rtPollOpen pipe C failed");
	pollReaderCtx uctx = {.ctx = po3.ctx, .fd = -1, .pollErr = -1};
	rt_newproc((void *)&poll_reader_entry, &uctx);
	wait_parked(&uctx.parked);
	rt_newproc((void *)&pipe_unblocker_entry, (void *)po3.ctx);
	rt_scheduleLoop();
	if (!uctx.done || !uctx.parked || uctx.pollErr != 1) die("pollUnblock did not return pollErrClosing (1)");
	rt_pollClose(po3.ctx);
	close(fds3[0]);
	close(fds3[1]);

	printf("PASS netpoll_pipe_read_timeout_unblock payload=%.9s\n", rctx.buf);
}

// --- Test 6: cframe Pool O(1) Reuse, Goexit Isolation, Sema & NotifyList ---

static int goexitStage = 0;
static int peerDone = 0;

static void goexit_worker(void *arg) {
	(void)arg;
	goexitStage = 1;
	rt_Goexit();
	if (rt_tlsPtr()->suspFrame != NULL) return;
	goexitStage = 999;
}

static void peer_worker(void *arg) { (void)arg; peerDone = 1; }

typedef struct {
	uint32_t     *sema;
	rtNotifyList *nl;
	int           stage;
} syncCtx;

typedef struct {
	coroFrameHeader hdr;
	syncCtx        *ctx;
} syncFrame;

static int32_t sync_resume(void *tlsRaw, void *frameRaw, void *retOut) {
	(void)retOut;
	tlsState *tls = (tlsState *)tlsRaw;
	syncFrame *f = (syncFrame *)frameRaw;
	if (drive_child(tls, &f->hdr, NULL) != 0) return 1;
	if (f->hdr.state == 1) {
		uint32_t tok = rt_notifyAdd(f->ctx->nl);
		rt_notifyWait(f->ctx->nl, tok);
		if (tls->suspFrame != NULL) {
			f->hdr.child = tls->suspFrame;
			tls->suspFrame = NULL;
			f->hdr.state = 2;
			return 1;
		}
	}
	f->ctx->stage = 2;
	return 0;
}

static void sync_waiter(void *arg) {
	syncCtx *ctx = (syncCtx *)arg;
	tlsState *tls = rt_tlsPtr();
	ctx->stage = 1;
	rt_semaAcquire(ctx->sema, 0);
	if (tls->suspFrame != NULL) {
		syncFrame *f = (syncFrame *)rt_coroPoolAlloc(sizeof(syncFrame));
		f->hdr.child = tls->suspFrame;
		f->hdr.resume = (uintptr_t)&sync_resume;
		f->hdr.state = 1;
		f->ctx = ctx;
		tls->suspFrame = f;
		rt_coroSuspend(1, f);
		return;
	}
	ctx->stage = 2;
}

static void sync_sema_waker(void *arg) { rt_semaRelease(((syncCtx *)arg)->sema, 0); }
static void sync_notify_waker(void *arg) { rt_notifyAll(((syncCtx *)arg)->nl); }

static void test_cframe_goexit_sema_notify(void) {
	void *parent = rt_coroPoolAlloc(64);
	for (int i = 0; i < 200; i++) {
		void *c1 = rt_coroPoolAlloc(64);
		void *c2 = rt_coroPoolAlloc(64);
		rt_coroPoolFree(c1);
		rt_coroPoolFree(c2);
	}
	rt_coroPoolFree(parent);
	uint64_t allocs = 0, frees = 0, reuses = 0, chunks = 0;
	rt_coroPoolStats(&allocs, &frees, &reuses, &chunks);
	if (reuses < 150 || chunks > 2) die("cframe pool failed reuse or bounded high-water");

	rt_newproc((void *)&goexit_worker, NULL);
	rt_newproc((void *)&peer_worker, NULL);
	rt_scheduleLoop();
	if (goexitStage != 1 || peerDone != 1 || rt_NumGoroutine() != 1) die("Goexit isolation failed");

	uint32_t sema = 0;
	rtNotifyList nl = {0, 0};
	syncCtx sctx = {.sema = &sema, .nl = &nl};
	rt_newproc((void *)&sync_waiter, &sctx);
	rt_newproc((void *)&sync_sema_waker, &sctx);
	rt_scheduleLoop();
	rt_newproc((void *)&sync_notify_waker, &sctx);
	rt_scheduleLoop();
	if (sctx.stage != 2) die("sema/notifyList waiter did not resume to completion");
	printf("PASS cframe_goexit_sema_notify reuses=%llu chunks=%llu\n",
		(unsigned long long)reuses, (unsigned long long)chunks);
}

int main(void) {
	test_unbuffered_pingpong();
	test_buffered_and_closechan();
	test_select_random_and_blocking();
	test_timers();
	test_netpoll_pipes();
	test_cframe_goexit_sema_notify();
	return 0;
}
`
