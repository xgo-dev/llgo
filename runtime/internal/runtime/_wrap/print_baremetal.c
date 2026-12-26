#include <stdint.h>
#include <unistd.h>

// clite uses /dev/stdout for both builtin output streams on this target.
void llgo_baremetal_console_write(const void *data, size_t length) {
    const unsigned char *p = data;
    while (length != 0) {
        ssize_t n = write(STDOUT_FILENO, p, length);
        if (n <= 0)
            return;
        p += n;
        length -= n;
    }
}

void llgo_baremetal_console_byte(unsigned char value) {
    llgo_baremetal_console_write(&value, 1);
}

/* Weak ENOSYS fallbacks for the bare-metal stdlib net patch. When a firmware
 * links pkg/esp/lwip, its strong C definitions in net_glue.c override these;
 * non-lwIP bare-metal programs that import net still link cleanly. */
#define LLGO_NET_ENOSYS 88
__attribute__((weak)) int32_t llgo_net_socket(int32_t *fd) { (void)fd; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_dgram_socket(int32_t *fd) { (void)fd; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_connect(int32_t fd, uint32_t ip, int32_t port) { (void)fd; (void)ip; (void)port; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_bind(int32_t fd, uint32_t ip, int32_t port) { (void)fd; (void)ip; (void)port; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_bind_listen(int32_t fd, int32_t port, int32_t backlog) { (void)fd; (void)port; (void)backlog; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_accept(int32_t fd, int32_t *conn_fd) { (void)fd; (void)conn_fd; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_poll(int32_t fd, int32_t want_write, int32_t timeout_ms, int32_t *ready) { (void)fd; (void)want_write; (void)timeout_ms; if (ready) *ready = 0; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_sock_error(int32_t fd, int32_t *err) { (void)fd; if (err) *err = LLGO_NET_ENOSYS; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_recv(int32_t fd, uint8_t *buf, int32_t len, int32_t *n) { (void)fd; (void)buf; (void)len; if (n) *n = 0; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_send(int32_t fd, const uint8_t *buf, int32_t len, int32_t *n) { (void)fd; (void)buf; (void)len; if (n) *n = 0; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_recvfrom(int32_t fd, uint8_t *buf, int32_t len, uint32_t *ip, int32_t *port, int32_t *n) { (void)fd; (void)buf; (void)len; (void)ip; (void)port; if (n) *n = 0; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_sendto(int32_t fd, const uint8_t *buf, int32_t len, uint32_t ip, int32_t port, int32_t *n) { (void)fd; (void)buf; (void)len; (void)ip; (void)port; if (n) *n = 0; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_shutdown(int32_t fd, int32_t how) { (void)fd; (void)how; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_close(int32_t fd) { (void)fd; return LLGO_NET_ENOSYS; }
__attribute__((weak)) int32_t llgo_net_resolve(const uint8_t *host, int32_t host_len, uint32_t *ip) { (void)host; (void)host_len; if (ip) *ip = 0; return LLGO_NET_ENOSYS; }
