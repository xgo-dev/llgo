//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

/* net_glue.c - the llgo_net_* C ABI behind pkg/esp/net, bare-metal lwIP
 * edition. Same ABI, same error conventions, same bounded-quantum model as
 * the ESP-IDF glue (pkg/esp/net/glue/net_glue.c): the Go package drives
 * non-blocking lwip sockets through llgo_net_poll quanta, so nothing ever
 * blocks the single llgo scheduler task unboundedly.
 *
 * Differences from the IDF template are exactly two: there is no
 * ESP_PLATFORM guard (this file only exists in the bare-metal link), and
 * llgo_net_now_ms reads the OSAL cycle-CSR clock instead of esp_timer - the
 * same clock sys_now() uses, so Go-side deadlines and lwIP timers agree.
 * Everything else is byte-identical to the IDF glue: one non-blocking
 * syscall attempt per call, lwip_select quanta that park the calling
 * goroutine (sys_arch semaphore), errno values in the picolibc numbering
 * the Go package's ErrName maps.
 */
#include <errno.h>
#include <fcntl.h>
#include <stdint.h>
#include <string.h>

#include <lwip/sockets.h>
#include <lwip/netdb.h>
#include <lwip/tcp.h>
#include <lwip/priv/tcp_priv.h>

extern int64_t llgo_osal_esp_timer_get_time(void);

/* Create a TCP socket with O_NONBLOCK already set: the bounded-quantum
 * model in net.go never touches a blocking socket. */
int32_t llgo_net_socket(int32_t *out_fd)
{
    int fd = lwip_socket(AF_INET, SOCK_STREAM, 0);
    if (fd < 0) {
        return errno;
    }
    int fl = lwip_fcntl(fd, F_GETFL, 0);
    if (fl < 0) {
        int e = errno;
        lwip_close(fd);
        return e;
    }
    if (lwip_fcntl(fd, F_SETFL, fl | O_NONBLOCK) < 0) {
        int e = errno;
        lwip_close(fd);
        return e;
    }
    *out_fd = fd;
    return 0;
}

/* One connect attempt. Returns 0 (connected), EINPROGRESS (net.go then
 * selects for writability and reads SO_ERROR), or another errno (immediate
 * failure, e.g. ENETUNREACH with no IP yet). ip is the network-order
 * address word, port the host-order port. */
int32_t llgo_net_connect(int32_t fd, uint32_t ip, int32_t port)
{
    struct sockaddr_in sa;
    memset(&sa, 0, sizeof(sa));
    sa.sin_family = AF_INET;
    sa.sin_port = htons((uint16_t)port);
    sa.sin_addr.s_addr = ip;
    if (lwip_connect(fd, (struct sockaddr *)&sa, sizeof(sa)) == 0) {
        return 0;
    }
    return errno;
}

/* Wait up to timeout_ms for the fd to become readable (want_write == 0) or
 * writable (want_write == 1). lwip_select also monitors the exception set:
 * a failed connect signals through it, and a peer reset arrives as a read
 * event, so net.go's SO_ERROR / recv handling sees both. *out_ready is 1
 * when the fd was flagged, 0 on timeout. The wait itself parks the calling
 * goroutine on the select semaphore (sys_arch) - it yields the CPU. */
int32_t llgo_net_poll(int32_t fd, int32_t want_write, int32_t timeout_ms,
                      int32_t *out_ready)
{
    *out_ready = 0;
    if (fd < 0 || fd >= FD_SETSIZE) {
        return EBADF;
    }
    if (timeout_ms <= 0) {
        timeout_ms = 1; /* net.go always passes a positive quantum */
    }
    fd_set rs, ws, es;
    FD_ZERO(&rs);
    FD_ZERO(&ws);
    FD_ZERO(&es);
    FD_SET(fd, &es);
    fd_set *rp = NULL;
    fd_set *wp = NULL;
    if (want_write) {
        FD_SET(fd, &ws);
        wp = &ws;
    } else {
        FD_SET(fd, &rs);
        rp = &rs;
    }
    struct timeval tv;
    tv.tv_sec = timeout_ms / 1000;
    tv.tv_usec = (timeout_ms % 1000) * 1000;
    int r = lwip_select(fd + 1, rp, wp, &es, &tv);
    if (r < 0) {
        return errno;
    }
    *out_ready = (r > 0) ? 1 : 0;
    return 0;
}

/* Read and clear SO_ERROR: the deferred result of a non-blocking connect
 * (0 = connected, ECONNREFUSED / ETIMEDOUT / ... = why it failed). */
int32_t llgo_net_sock_error(int32_t fd, int32_t *out_err)
{
    int so_err = 0;
    socklen_t len = sizeof(so_err);
    if (lwip_getsockopt(fd, SOL_SOCKET, SO_ERROR, &so_err, &len) < 0) {
        return errno;
    }
    *out_err = so_err;
    return 0;
}

/* One recv attempt on the non-blocking socket. *out_n is the byte count:
 * > 0 data, == 0 orderly peer close (net.go surfaces both with err 0),
 * < 0 never happens here (failures come back as the returned errno). */
int32_t llgo_net_recv(int32_t fd, uint8_t *buf, int32_t len, int32_t *out_n)
{
    int n = lwip_recvfrom(fd, buf, (size_t)len, 0, NULL, NULL);
    if (n < 0) {
        return errno;
    }
    *out_n = n;
    return 0;
}

/* One send attempt; *out_n is what the socket accepted (short writes are
 * normal once lwip's send buffers fill; net.go loops the rest). */
int32_t llgo_net_send(int32_t fd, const uint8_t *buf, int32_t len,
                      int32_t *out_n)
{
    int n = lwip_send(fd, buf, (size_t)len, 0);
    if (n < 0) {
        return errno;
    }
    *out_n = n;
    return 0;
}

/* Shutdown one or both directions (how: 0 = RD, 1 = WR, 2 = RDWR, POSIX
 * values). net.go's Close shuts RDWR first so a stalled peer can never
 * hold the close open; the wrapper stays separate so callers that want a
 * half-close before their own Close have the primitive. */
int32_t llgo_net_shutdown(int32_t fd, int32_t how)
{
    if (lwip_shutdown(fd, how) < 0) {
        return errno;
    }
    return 0;
}

/* Release the fd. After the RDWR shutdown this cannot wait on the peer:
 * lwip frees the PCB on the spot. */
int32_t llgo_net_close(int32_t fd)
{
    if (lwip_close(fd) < 0) {
        return errno;
    }
    return 0;
}

/* Bind to the wildcard address (every local IP: the station address and,
 * with LWIP_NETIF_LOOPBACK, 127.0.0.1) and start listening with the given
 * backlog. SO_REUSEADDR first: without it lwip keeps the closed listener's
 * PCB in TIME_WAIT-ish lingering state, so a development restart that
 * re-binds the same port fails with EADDRINUSE. */
static int32_t bind_listen_common(int32_t fd, uint32_t ip, int32_t port,
                                  int32_t backlog)
{
    struct sockaddr_in sa;
    int one = 1;
    memset(&sa, 0, sizeof(sa));
    sa.sin_family = AF_INET;
    sa.sin_port = htons((uint16_t)port);
    sa.sin_addr.s_addr = ip;
    if (lwip_setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one)) < 0) {
        return errno;
    }
    if (lwip_bind(fd, (struct sockaddr *)&sa, sizeof(sa)) < 0) {
        return errno;
    }
    if (lwip_listen(fd, backlog) < 0) {
        return errno;
    }
    return 0;
}

int32_t llgo_net_bind_listen(int32_t fd, int32_t port, int32_t backlog)
{
    return bind_listen_common(fd, INADDR_ANY, port, backlog);
}

/* IP-aware sibling used by the stdlib net overlay, which passes the local
 * address word from ListenTCP (0 = INADDR_ANY). The old port-only entry point
 * stays unchanged for pkg/esp/net's ABI. */
int32_t llgo_net_bind_listen_ip(int32_t fd, uint32_t ip, int32_t port,
                                 int32_t backlog)
{
    return bind_listen_common(fd, ip, port, backlog);
}

/* One accept attempt; the accepted socket is put into O_NONBLOCK too, so
 * every socket the Go side ever sees follows the same quantum model. A
 * failed F_GETFL/F_SETFL closes the connection and propagates the errno,
 * mirroring llgo_net_socket: an accepted socket must never silently stay
 * in blocking mode. The peer address is returned by the _peer variant; the
 * old entry point keeps its ABI for pkg/esp/net. */
static int32_t accept_common(int32_t fd, int32_t *out_conn_fd,
                             uint32_t *out_ip, int32_t *out_port)
{
    struct sockaddr_in sa;
    socklen_t len = sizeof(sa);
    memset(&sa, 0, sizeof(sa));
    int conn = lwip_accept(fd, (struct sockaddr *)&sa, &len);
    if (conn < 0) {
        return errno;
    }
    int fl = lwip_fcntl(conn, F_GETFL, 0);
    if (fl < 0) {
        int e = errno;
        lwip_close(conn);
        return e;
    }
    if (lwip_fcntl(conn, F_SETFL, fl | O_NONBLOCK) < 0) {
        int e = errno;
        lwip_close(conn);
        return e;
    }
    *out_conn_fd = conn;
    if (out_ip != NULL && out_port != NULL) {
        *out_ip = sa.sin_addr.s_addr;
        *out_port = (int32_t)ntohs(sa.sin_port);
    }
    return 0;
}

int32_t llgo_net_accept(int32_t fd, int32_t *out_conn_fd)
{
    return accept_common(fd, out_conn_fd, NULL, NULL);
}

int32_t llgo_net_accept_peer(int32_t fd, int32_t *out_conn_fd,
                             uint32_t *out_ip, int32_t *out_port)
{
    if (out_ip == NULL || out_port == NULL) {
        return EINVAL;
    }
    return accept_common(fd, out_conn_fd, out_ip, out_port);
}

/* ---- UDP datagram primitives (udp.go) ----
 * The same design rules as the TCP path above: non-blocking socket at
 * birth, one syscall attempt per call, and the Go side drives the quantum
 * retry loops over llgo_net_poll. UDP connect is a local PCB operation, so
 * the TCP path's llgo_net_connect serves DialUDP unchanged (lwip returns
 * immediately for SOCK_DGRAM - no EINPROGRESS, no SO_ERROR readback).
 */

/* Create a UDP (SOCK_DGRAM) socket with O_NONBLOCK already set, mirroring
 * llgo_net_socket. */
int32_t llgo_net_dgram_socket(int32_t *out_fd)
{
    int fd = lwip_socket(AF_INET, SOCK_DGRAM, 0);
    if (fd < 0) {
        return errno;
    }
    int fl = lwip_fcntl(fd, F_GETFL, 0);
    if (fl < 0) {
        int e = errno;
        lwip_close(fd);
        return e;
    }
    if (lwip_fcntl(fd, F_SETFL, fl | O_NONBLOCK) < 0) {
        int e = errno;
        lwip_close(fd);
        return e;
    }
    *out_fd = fd;
    return 0;
}

/* Bind the datagram socket to ip:port. ip is the network-order address
 * word (0 = INADDR_ANY: every local IP), port the host-order port (0 =
 * lwip picks an ephemeral one). No SO_REUSEADDR: UDP has no TIME_WAIT-ish
 * lingering, so a closed PCB frees the port immediately. */
int32_t llgo_net_bind(int32_t fd, uint32_t ip, int32_t port)
{
    struct sockaddr_in sa;
    memset(&sa, 0, sizeof(sa));
    sa.sin_family = AF_INET;
    sa.sin_port = htons((uint16_t)port);
    sa.sin_addr.s_addr = ip;
    if (lwip_bind(fd, (struct sockaddr *)&sa, sizeof(sa)) < 0) {
        return errno;
    }
    return 0;
}

/* One sendto attempt: the whole datagram goes out or the call fails (a
 * datagram socket never accepts part of a message). *out_n is what was
 * sent (== len on success). */
int32_t llgo_net_sendto(int32_t fd, const uint8_t *buf, int32_t len,
                        uint32_t ip, int32_t port, int32_t *out_n)
{
    struct sockaddr_in sa;
    memset(&sa, 0, sizeof(sa));
    sa.sin_family = AF_INET;
    sa.sin_port = htons((uint16_t)port);
    sa.sin_addr.s_addr = ip;
    int n = lwip_sendto(fd, buf, (size_t)len, 0,
                        (struct sockaddr *)&sa, sizeof(sa));
    if (n < 0) {
        return errno;
    }
    *out_n = n;
    return 0;
}

/* One recvfrom attempt: drains one datagram into buf, truncated at len
 * (the discarded tail is gone - POSIX recvfrom semantics, udp.go
 * documents it as the truncation contract). The sender's address comes
 * back in the same in-memory network-order word + host-order port the
 * other primitives take. A zero-length datagram reports *out_n == 0 with
 * a 0 return - UDP has no EOF, so udp.go reads that as an empty
 * datagram, not a close. */
int32_t llgo_net_recvfrom(int32_t fd, uint8_t *buf, int32_t len,
                          uint32_t *out_ip, int32_t *out_port, int32_t *out_n)
{
    struct sockaddr_in sa;
    socklen_t salen = sizeof(sa);
    int n = lwip_recvfrom(fd, buf, (size_t)len, 0,
                          (struct sockaddr *)&sa, &salen);
    if (n < 0) {
        return errno;
    }
    *out_ip = sa.sin_addr.s_addr;
    *out_port = (int32_t)ntohs(sa.sin_port);
    *out_n = n;
    return 0;
}

/* Name resolution through lwip's DNS client. host is NOT NUL-terminated on
 * the Go side, so it is copied into a bounded stack buffer (DNS names are
 * at most 255 bytes; net.go rejects anything longer). Dotted-quad literals
 * return immediately (lwip parses them before consulting DNS); real names
 * block the calling goroutine on lwip's DNS semaphore until its timers
 * answer - the one documented freeze in this package. Only AF_INET results
 * are accepted (this package hands out IPv4 words); anything else -
 * including a NULL hostent with h_errno left at 0 - reports
 * HOST_NOT_FOUND rather than a fabricated success. Failures return the
 * netdb h_errno family (HOST_NOT_FOUND 210, TRY_AGAIN 213, ...), not
 * errno. */
int32_t llgo_net_resolve(const uint8_t *host, int32_t host_len,
                         uint32_t *out_ip)
{
    if (host_len <= 0 || host_len > 255) {
        return EINVAL;
    }
    char name[256];
    memcpy(name, host, (size_t)host_len);
    name[host_len] = '\0';
    struct hostent ret;
    struct hostent *h = NULL;
    char buf[128];
    int herr = 0;
    if (lwip_gethostbyname_r(name, &ret, buf, sizeof(buf), &h, &herr) != 0 ||
        h == NULL || h->h_addrtype != AF_INET || h->h_addr_list[0] == NULL) {
        return herr != 0 ? herr : HOST_NOT_FOUND;
    }
    /* h_addr_list[0] is the network-order address word net.go stores. */
    memcpy(out_ip, h->h_addr_list[0], 4);
    return 0;
}

/* Monotonic uptime in milliseconds for the Go-side deadline bookkeeping -
 * the OSAL cycle-CSR clock, the same base sys_now() reports to lwip's
 * timers, so Go deadlines and lwip retransmit timers stay on one timeline.
 * The 32-bit ms counter wraps after ~49.7 days; net.go compares deadlines
 * with unsigned subtraction, which stays correct across the wrap. */
uint32_t llgo_net_now_ms(void)
{
    return (uint32_t)(llgo_osal_esp_timer_get_time() / 1000);
}

/* Copy the active TCP PCB summary into out (8 words per PCB): state,
 * snd_buf (free send buffer), snd_wnd (peer window), snd_queuelen,
 * unacked bytes (snd_nxt-snd_una), rcv_wnd, pcb pointer. Returns the number
 * of words written. */
uint32_t llgo_net_tcpsnap(uint32_t *out, uint32_t max)
{
    uint32_t n = 0;
    for (struct tcp_pcb *pcb = tcp_active_pcbs; pcb != NULL; pcb = pcb->next) {
        if (n + 8u > max) {
            break;
        }
        out[n++] = (uint32_t)pcb->state;
        out[n++] = (uint32_t)pcb->snd_buf;
        out[n++] = (uint32_t)pcb->snd_wnd;
        out[n++] = (uint32_t)pcb->snd_queuelen;
        out[n++] = (uint32_t)(pcb->snd_nxt - pcb->lastack);
        out[n++] = (uint32_t)pcb->rcv_wnd;
        out[n++] = (uint32_t)(uintptr_t)pcb;
    }
    return n;
}
