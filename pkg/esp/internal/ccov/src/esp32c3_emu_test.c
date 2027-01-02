/* Host coverage harness for targets/device/esp/esp32c3-emu.c. */
#include <assert.h>
#include <stddef.h>
#include <stdint.h>
#include <sys/types.h>

static int write_calls;
static int write_fd;
static const void *write_buf;
static size_t write_len;
static ssize_t write_ret;

ssize_t _write(int fd, const void *buf, size_t n) {
    write_calls++;
    write_fd = fd;
    write_buf = buf;
    write_len = n;
    return write_ret;
}

#define UPDATE (1u << 30)
#define VALID (1u << 29)

static volatile uint32_t regs[0x48 / 4];
static const uint64_t *replies;
static size_t reply_count, next_reply;
static unsigned polls;

/* Advance the peripheral on the VALUE_VALID read, not on a host thread.
 * Each request sees one not-ready poll before the counter is latched. A
 * missing reply stays unavailable. The budget fails the test even if the
 * board loses its own poll bound or starts requesting snapshots forever. */
static uint32_t timer_poll(volatile uint32_t *op) {
    assert(op == &regs[1]);
    assert(regs[0] == 0x40000081u); /* keep bit 7 while enabling unit 0 */
    assert(*op == UPDATE);
    assert(++polls <= 3u * (1u << 16) + 16u);
    if (next_reply == reply_count || polls % 2 != 0) {
        return UPDATE;
    }
    uint64_t ticks = replies[next_reply++];
    regs[0x40 / 4] = 0xf0000000u | (uint32_t)(ticks >> 32);
    regs[0x44 / 4] = (uint32_t)ticks;
    *op = VALID;
    return VALID;
}

/* The runner redirects the MMIO operands in this generated include. */
#include <targets/device/esp/esp32c3-emu.c>

static void test_timer(void) {
    llgo_baremetal_sleep_ns(0);
    llgo_baremetal_sleep_ns(-1);
    assert(regs[0] == 0 && regs[1] == 0 && polls == 0);

    regs[0] = 0x80;
    const uint64_t snapshot[] = {0x100000003ULL};
    replies = snapshot;
    reply_count = 1;
    assert(llgo_baremetal_nanotime() == INT64_C(268435456187));
    assert(next_reply == 1 && polls == 2);
    /* No reply: bounded poll, retain the last valid timestamp. */
    assert(llgo_baremetal_nanotime() == INT64_C(268435456187));
    assert(polls == 2 + (1u << 16));
    llgo_baremetal_sleep_ns(125); /* no start snapshot */
    assert(polls == 2 + 2 * (1u << 16));

    const uint64_t deadline[] = {100, 101, 102};
    replies = deadline;
    reply_count = 3;
    next_reply = 0;
    polls = 0;
    llgo_baremetal_sleep_ns(125); /* one snapshot below and one at deadline */
    assert(next_reply == 3 && polls == 6 && regs[1] == VALID);

    reply_count = 1;
    next_reply = 0;
    polls = 0;
    llgo_baremetal_sleep_ns(125); /* start succeeds, next snapshot fails */
    assert(next_reply == 1 && polls == 2 + (1u << 16) && regs[1] == UPDATE);
}

int main(void) {
    char msg[] = "hi";

    assert(llgo_baremetal_write(1, NULL, 4) == 0);
    assert(llgo_baremetal_write(1, msg, 0) == 0);
    assert(llgo_baremetal_write(1, msg, -1) == 0);
    assert(write_calls == 0);

    write_ret = 2;
    assert(llgo_baremetal_write(1, msg, 2) == 2);
    assert(write_calls == 1);
    assert(write_fd == 1);
    assert(write_buf == msg);
    assert(write_len == 2);

    write_ret = -1;
    assert(llgo_baremetal_write(2, msg, 1) == -1);
    assert(write_calls == 2);
    assert(write_fd == 2);
    alarm(5); /* Catch hangs that never reach the fake poll budget. */
    test_timer();
    alarm(0);
    return 0;
}
