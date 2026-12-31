/* Host coverage harness for lwip/_wrap/net_glue.c. Every lwIP socket call
 * is stubbed with scriptable results so each wrapper's success and error
 * paths (and the sockaddr translation) can be checked directly. */
#include "../../../lwip/_wrap/net_glue.c"
#include <stdio.h>

u16_t lwip_htons(u16_t x) { return (u16_t)((x >> 8) | (x << 8)); }

static int fail_errno = ECONNREFUSED;
static int socket_fd = 7;
static int fcntl_rc = 0;
static int close_rc = 0;
static int connect_rc = 0;
static int select_rc = 0;
static int getsockopt_rc = 0;
static int so_err_val = 0;
static int recv_rc = 3;
static int send_rc = 4;
static int shutdown_rc = 0;
static int setsockopt_rc = 0;
static int bind_rc = 0;
static int listen_rc = 0;
static int accept_rc = 9;
static int sendto_rc = 5;
static int recvfrom_rc = 6;
static int gethostbyname_rc = 0;
static int gethostbyname_herr = 0;
static struct hostent *gethostbyname_h;
static uint32_t host_ip = 0x01020304;
static int hostent_addrtype = AF_INET;
static int hostent_list_null = 0;

static int socket_calls, fcntl_calls, close_calls, connect_calls, select_calls;
static int getsockopt_calls, recv_calls, send_calls, shutdown_calls;
static int setsockopt_calls, bind_calls, listen_calls, accept_calls;
static int sendto_calls, recvfrom_calls, gethost_calls;
static int last_socket_type, last_fd, last_fcntl_cmd, last_fcntl_arg;
static int last_close_fd, last_shutdown_how;
static struct sockaddr_in last_sa;
static socklen_t last_sa_len;
static fd_set last_rs, last_ws, last_es;
static int last_select_nfds;
static struct timeval last_tv;
static int last_setsockopt_opt, last_setsockopt_val;
static int last_getsockopt_opt;
static int last_listen_backlog;
static uint32_t last_sendto_ip;
static int last_sendto_port;
static int last_recvfrom_len;
static char last_hostname[256];
static int last_hostname_buflen;

int lwip_socket(int domain, int type, int protocol) {
    (void)domain; (void)protocol;
    socket_calls++;
    last_socket_type = type;
    if (socket_fd < 0) { errno = fail_errno; return -1; }
    return socket_fd;
}
int lwip_fcntl(int s, int cmd, int val) {
    fcntl_calls++;
    last_fd = s; last_fcntl_cmd = cmd; last_fcntl_arg = val;
    if (fcntl_rc < 0) { errno = fail_errno; return -1; }
    if (cmd == F_GETFL) return 0;
    return 0;
}
int lwip_close(int s) {
    close_calls++;
    last_close_fd = s;
    if (close_rc < 0) { errno = fail_errno; return -1; }
    return 0;
}
int lwip_connect(int s, const struct sockaddr *name, socklen_t namelen) {
    (void)s;
    connect_calls++;
    memcpy(&last_sa, name, namelen);
    last_sa_len = namelen;
    if (connect_rc < 0) { errno = fail_errno; return -1; }
    return 0;
}
int lwip_select(int maxfdp1, fd_set *readset, fd_set *writeset,
                fd_set *exceptset, struct timeval *timeout) {
    select_calls++;
    last_select_nfds = maxfdp1;
    if (readset) last_rs = *readset;
    if (writeset) last_ws = *writeset;
    if (exceptset) last_es = *exceptset;
    if (timeout) last_tv = *timeout;
    if (select_rc < 0) { errno = fail_errno; return -1; }
    return select_rc;
}
int lwip_getsockopt(int s, int level, int optname, void *optval, socklen_t *optlen) {
    (void)s; (void)level; (void)optlen;
    getsockopt_calls++;
    last_getsockopt_opt = optname;
    if (getsockopt_rc < 0) { errno = fail_errno; return -1; }
    *(int *)optval = so_err_val;
    return 0;
}
ssize_t lwip_recvfrom(int s, void *mem, size_t len, int flags,
                      struct sockaddr *from, socklen_t *fromlen) {
    (void)s; (void)mem; (void)len; (void)flags;
    recv_calls++;
    last_recvfrom_len = (int)len;
    if (from && fromlen) {
        struct sockaddr_in *sa = (struct sockaddr_in *)from;
        memset(sa, 0, sizeof *sa);
        sa->sin_family = AF_INET;
        sa->sin_addr.s_addr = 0x04030201;
        sa->sin_port = htons(9999);
        *fromlen = sizeof *sa;
    }
    if (recv_rc < 0) { errno = fail_errno; return -1; }
    return recv_rc;
}
ssize_t lwip_send(int s, const void *data, size_t size, int flags) {
    (void)s; (void)data; (void)size; (void)flags;
    send_calls++;
    if (send_rc < 0) { errno = fail_errno; return -1; }
    return send_rc;
}
int lwip_shutdown(int s, int how) {
    (void)s;
    shutdown_calls++;
    last_shutdown_how = how;
    if (shutdown_rc < 0) { errno = fail_errno; return -1; }
    return 0;
}
int lwip_setsockopt(int s, int level, int optname, const void *optval, socklen_t optlen) {
    (void)s; (void)level; (void)optlen;
    setsockopt_calls++;
    last_setsockopt_opt = optname;
    last_setsockopt_val = *(const int *)optval;
    if (setsockopt_rc < 0) { errno = fail_errno; return -1; }
    return 0;
}
int lwip_bind(int s, const struct sockaddr *name, socklen_t namelen) {
    (void)s;
    bind_calls++;
    memcpy(&last_sa, name, namelen);
    last_sa_len = namelen;
    if (bind_rc < 0) { errno = fail_errno; return -1; }
    return 0;
}
int lwip_listen(int s, int backlog) {
    (void)s;
    listen_calls++;
    last_listen_backlog = backlog;
    if (listen_rc < 0) { errno = fail_errno; return -1; }
    return 0;
}
int lwip_accept(int s, struct sockaddr *addr, socklen_t *addrlen) {
    (void)s; (void)addr; (void)addrlen;
    accept_calls++;
    if (accept_rc < 0) { errno = fail_errno; return -1; }
    return accept_rc;
}
ssize_t lwip_sendto(int s, const void *data, size_t size, int flags,
                    const struct sockaddr *to, socklen_t tolen) {
    (void)s; (void)data; (void)size; (void)flags;
    sendto_calls++;
    struct sockaddr_in sa;
    memcpy(&sa, to, tolen);
    last_sendto_ip = sa.sin_addr.s_addr;
    last_sendto_port = ntohs(sa.sin_port);
    if (sendto_rc < 0) { errno = fail_errno; return -1; }
    return sendto_rc;
}
int lwip_gethostbyname_r(const char *name, struct hostent *ret, char *buf,
                         size_t buflen, struct hostent **result, int *h_errnop) {
    gethost_calls++;
    strncpy(last_hostname, name, sizeof last_hostname - 1);
    last_hostname_buflen = (int)buflen;
    (void)buf;
    if (gethostbyname_herr) *h_errnop = gethostbyname_herr;
    else *h_errnop = 0;
    if (gethostbyname_rc != 0) return gethostbyname_rc;
    if (gethostbyname_h == NULL) { *result = NULL; return 0; }
    gethostbyname_h->h_addrtype = hostent_addrtype;
    gethostbyname_h->h_addr_list[0] = hostent_list_null ? NULL : (char *)&host_ip;
    gethostbyname_h->h_addr_list[1] = NULL;
    *result = gethostbyname_h;
    return 0;
}
int64_t llgo_osal_esp_timer_get_time(void) { return 1234567; }

struct tcp_pcb *tcp_active_pcbs;

#define CHECK(cond) do { if (!(cond)) { printf("FAIL %s:%d: %s\n", __FILE__, __LINE__, #cond); return 1; } } while (0)

int main(void) {
    int32_t fd = 0, out = 0, n = 0, err = 0;
    uint32_t uip = 0;
    int32_t port = 0;

    /* ---- socket ---- */
    socket_fd = -1; fail_errno = EMFILE;
    CHECK(llgo_net_socket(&fd) == EMFILE);
    socket_fd = 7; fcntl_rc = -1; fail_errno = EBADF;
    CHECK(llgo_net_socket(&fd) == EBADF);
    CHECK(close_calls == 1 && last_close_fd == 7);
    fcntl_rc = -1; fail_errno = EINVAL;
    /* second fcntl (F_SETFL) failure path */
    CHECK(llgo_net_socket(&fd) == EINVAL);
    fcntl_rc = 0;
    CHECK(llgo_net_socket(&fd) == 0 && fd == 7);
    CHECK(last_socket_type == SOCK_STREAM);
    CHECK(fcntl_calls > 0 && last_fcntl_cmd == F_SETFL && (last_fcntl_arg & O_NONBLOCK));

    /* ---- connect ---- */
    connect_rc = 0;
    CHECK(llgo_net_connect(7, 0x01020304, 8080) == 0);
    CHECK(last_sa.sin_family == AF_INET && last_sa.sin_addr.s_addr == 0x01020304 &&
          ntohs(last_sa.sin_port) == 8080);
    connect_rc = -1; fail_errno = EINPROGRESS;
    CHECK(llgo_net_connect(7, 1, 2) == EINPROGRESS);

    /* ---- poll ---- */
    int32_t ready = -1;
    CHECK(llgo_net_poll(-1, 0, 10, &ready) == EBADF && ready == 0);
    CHECK(llgo_net_poll(FD_SETSIZE, 0, 10, &ready) == EBADF);
    select_rc = 0;
    CHECK(llgo_net_poll(7, 0, 0, &ready) == 0 && ready == 0);
    CHECK(last_select_nfds == 8 && last_tv.tv_sec == 0 && last_tv.tv_usec == 1000);
    CHECK(FD_ISSET(7, &last_rs) && !FD_ISSET(7, &last_ws) && FD_ISSET(7, &last_es));
    CHECK(llgo_net_poll(7, 1, 2500, &ready) == 0 && ready == 0);
    CHECK(FD_ISSET(7, &last_ws) && last_tv.tv_sec == 2 && last_tv.tv_usec == 500000);
    select_rc = 1;
    CHECK(llgo_net_poll(7, 0, 5, &ready) == 0 && ready == 1);
    select_rc = -1; fail_errno = EINTR;
    CHECK(llgo_net_poll(7, 0, 5, &ready) == EINTR);

    /* ---- sock_error ---- */
    so_err_val = 111;
    CHECK(llgo_net_sock_error(7, &err) == 0 && err == 111);
    CHECK(last_getsockopt_opt == SO_ERROR);
    getsockopt_rc = -1; fail_errno = EBADF;
    CHECK(llgo_net_sock_error(7, &err) == EBADF);
    getsockopt_rc = 0;

    /* ---- recv / send ---- */
    recv_rc = 3;
    CHECK(llgo_net_recv(7, (uint8_t *)"abc", 3, &n) == 0 && n == 3);
    recv_rc = -1; fail_errno = EAGAIN;
    CHECK(llgo_net_recv(7, NULL, 0, &n) == EAGAIN);
    send_rc = 4;
    CHECK(llgo_net_send(7, (const uint8_t *)"abcd", 4, &n) == 0 && n == 4);
    send_rc = -1; fail_errno = EPIPE;
    CHECK(llgo_net_send(7, NULL, 0, &n) == EPIPE);

    /* ---- shutdown / close ---- */
    shutdown_rc = 0;
    CHECK(llgo_net_shutdown(7, 2) == 0 && last_shutdown_how == 2);
    shutdown_rc = -1; fail_errno = ENOTCONN;
    CHECK(llgo_net_shutdown(7, 2) == ENOTCONN);
    close_rc = 0;
    CHECK(llgo_net_close(7) == 0);
    close_rc = -1; fail_errno = EBADF;
    CHECK(llgo_net_close(7) == EBADF);
    close_rc = 0;

    /* ---- bind_listen ---- */
    setsockopt_rc = -1; fail_errno = EINVAL;
    CHECK(llgo_net_bind_listen(7, 80, 4) == EINVAL);
    setsockopt_rc = 0;
    bind_rc = -1; fail_errno = EADDRINUSE;
    CHECK(llgo_net_bind_listen(7, 80, 4) == EADDRINUSE);
    bind_rc = 0; listen_rc = -1; fail_errno = EOPNOTSUPP;
    CHECK(llgo_net_bind_listen(7, 80, 4) == EOPNOTSUPP);
    listen_rc = 0;
    CHECK(llgo_net_bind_listen(7, 80, 4) == 0);
    CHECK(last_setsockopt_opt == SO_REUSEADDR && last_setsockopt_val == 1);
    CHECK(last_sa.sin_addr.s_addr == INADDR_ANY && ntohs(last_sa.sin_port) == 80);
    CHECK(last_listen_backlog == 4);

    /* ---- accept ---- */
    int32_t conn = 0;
    accept_rc = -1; fail_errno = EAGAIN;
    CHECK(llgo_net_accept(7, &conn) == EAGAIN);
    accept_rc = 9;
    fcntl_rc = -1; fail_errno = EBADF;
    CHECK(llgo_net_accept(7, &conn) == EBADF && close_calls > 0);
    fcntl_rc = 0;
    CHECK(llgo_net_accept(7, &conn) == 0 && conn == 9);
    CHECK(last_fd == 9);

    /* ---- datagram socket ---- */
    socket_fd = -1; fail_errno = ENFILE;
    CHECK(llgo_net_dgram_socket(&fd) == ENFILE);
    socket_fd = 11; fcntl_rc = -1; fail_errno = EBADF;
    CHECK(llgo_net_dgram_socket(&fd) == EBADF);
    fcntl_rc = 0;
    CHECK(llgo_net_dgram_socket(&fd) == 0 && fd == 11);
    CHECK(last_socket_type == SOCK_DGRAM);

    /* ---- bind ---- */
    bind_rc = -1; fail_errno = EADDRINUSE;
    CHECK(llgo_net_bind(11, 0x0100007f, 5000) == EADDRINUSE);
    bind_rc = 0;
    CHECK(llgo_net_bind(11, 0x0100007f, 5000) == 0);
    CHECK(last_sa.sin_addr.s_addr == 0x0100007f && ntohs(last_sa.sin_port) == 5000);

    /* ---- sendto ---- */
    sendto_rc = 5;
    CHECK(llgo_net_sendto(11, (const uint8_t *)"hello", 5, 0x01020304, 53, &n) == 0 && n == 5);
    CHECK(last_sendto_ip == 0x01020304 && last_sendto_port == 53);
    sendto_rc = -1; fail_errno = ENETUNREACH;
    CHECK(llgo_net_sendto(11, NULL, 0, 1, 2, &n) == ENETUNREACH);
    sendto_rc = 5;

    /* ---- recvfrom ---- */
    recv_rc = 6;
    CHECK(llgo_net_recvfrom(11, (uint8_t *)"buf", 6, &uip, &port, &n) == 0);
    CHECK(uip == 0x04030201 && port == 9999 && n == 6);
    recv_rc = -1; fail_errno = EAGAIN;
    CHECK(llgo_net_recvfrom(11, NULL, 0, &uip, &port, &n) == EAGAIN);
    recv_rc = 3;

    /* ---- resolve ---- */
    CHECK(llgo_net_resolve((const uint8_t *)"a", 0, &uip) == EINVAL);
    CHECK(llgo_net_resolve((const uint8_t *)"a", 256, &uip) == EINVAL);
    struct hostent he;
    char *addr_list[2] = {NULL, NULL};
    memset(&he, 0, sizeof he);
    he.h_addr_list = addr_list;
    gethostbyname_h = NULL;
    gethostbyname_rc = 0;
    CHECK(llgo_net_resolve((const uint8_t *)"host", 4, &uip) == HOST_NOT_FOUND);
    gethostbyname_rc = -1; gethostbyname_herr = TRY_AGAIN;
    CHECK(llgo_net_resolve((const uint8_t *)"host", 4, &uip) == TRY_AGAIN);
    gethostbyname_rc = 0; gethostbyname_herr = 0;
    gethostbyname_h = &he;
    hostent_addrtype = AF_INET6;
    CHECK(llgo_net_resolve((const uint8_t *)"host", 4, &uip) == HOST_NOT_FOUND);
    hostent_addrtype = AF_INET;
    hostent_list_null = 1;
    CHECK(llgo_net_resolve((const uint8_t *)"host", 4, &uip) == HOST_NOT_FOUND);
    hostent_list_null = 0;
    host_ip = 0x0a000001;
    CHECK(llgo_net_resolve((const uint8_t *)"host", 4, &uip) == 0 && uip == 0x0a000001);
    CHECK(strcmp(last_hostname, "host") == 0 && last_hostname_buflen == 128);

    /* ---- now_ms ---- */
    CHECK(llgo_net_now_ms() == 1234);

    /* ---- tcpsnap ---- */
    struct tcp_pcb p1, p2, p3;
    memset(&p1, 0, sizeof p1);
    memset(&p2, 0, sizeof p2);
    memset(&p3, 0, sizeof p3);
    p1.state = 4; p1.snd_buf = 100; p1.snd_wnd = 200; p1.snd_queuelen = 3;
    p1.snd_nxt = 500; p1.lastack = 400; p1.rcv_wnd = 300;
    p1.next = &p2;
    p2.state = 5; p2.snd_buf = 101; p2.snd_wnd = 201; p2.snd_queuelen = 4;
    p2.snd_nxt = 600; p2.lastack = 550; p2.rcv_wnd = 301;
    p2.next = &p3;
    p3.state = 6; p3.next = NULL;
    tcp_active_pcbs = &p1;
    uint32_t outw[32];
    memset(outw, 0, sizeof outw);
    uint32_t wn = llgo_net_tcpsnap(outw, 16);
    CHECK(wn == 14);
    CHECK(outw[0] == 4 && outw[1] == 100 && outw[2] == 200 && outw[3] == 3);
    CHECK(outw[4] == 100 && outw[5] == 300 && outw[6] == (uint32_t)(uintptr_t)&p1);
    CHECK(outw[7] == 5 && outw[13] == (uint32_t)(uintptr_t)&p2);
    /* max limit stops before the next PCB. */
    memset(outw, 0, sizeof outw);
    wn = llgo_net_tcpsnap(outw, 8);
    CHECK(wn == 7);
    tcp_active_pcbs = NULL;
    CHECK(llgo_net_tcpsnap(outw, 8) == 0);

    printf("lwip_net_glue_test ok\n");
    return 0;
}
