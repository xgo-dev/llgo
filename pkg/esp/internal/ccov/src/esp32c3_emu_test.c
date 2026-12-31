/* Host coverage harness for targets/device/esp/esp32c3-emu.c.
 *
 * The file's console hook is plain C: it validates the (fd, buf, len)
 * arguments and forwards to newlib's _write. The harness supplies a _write
 * that records the call, so both the zero-return guards and the forward
 * path are exercised on the host.
 */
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

#include "../../../../../targets/device/esp/esp32c3-emu.c"

int main(void) {
    char msg[] = "hi";

    /* Null buffer and non-positive lengths are refused without calling _write. */
    assert(llgo_baremetal_write(1, NULL, 4) == 0);
    assert(llgo_baremetal_write(1, msg, 0) == 0);
    assert(llgo_baremetal_write(1, msg, -1) == 0);
    assert(write_calls == 0);

    /* The forward path passes fd/buf/len through and returns _write's result. */
    write_ret = 2;
    assert(llgo_baremetal_write(1, msg, 2) == 2);
    assert(write_calls == 1);
    assert(write_fd == 1);
    assert(write_buf == msg);
    assert(write_len == 2);

    /* A negative _write result is passed back unchanged. */
    write_ret = -1;
    assert(llgo_baremetal_write(2, msg, 1) == -1);
    assert(write_calls == 2);
    assert(write_fd == 2);
    return 0;
}
