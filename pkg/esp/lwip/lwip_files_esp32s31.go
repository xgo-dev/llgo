//go:build llgo && baremetal && esp32s31

package lwip

// LLGoFiles compiles the lwIP 2.2.0 core/IPv4/DHCP/DNS/socket stack and C glue
// directly from package-relative paths via ${LLGO_PKG_DIR} (zero external scripts).
const LLGoFiles = "-I${LLGO_PKG_DIR}/_src/include " +
	"-I${LLGO_PKG_DIR}/_include " +
	"-include sys/fcntl.h " +
	"-DLP_SRAM_POOL_BYTES=(8u*1024u) " +
	"-Wno-unused-but-set-variable -Wno-unused-function -Wno-unused-variable -Wno-address-of-packed-member: " +
	"_wrap/sys_arch.c; _wrap/psram_heap.c; _wrap/dhcps.c; _wrap/netif_wifi.c; _wrap/net_glue.c; _wrap/wrap.c; " +
	"_src/core/altcp.c; _src/core/altcp_alloc.c; _src/core/altcp_tcp.c; " +
	"_src/core/def.c; _src/core/dns.c; _src/core/inet_chksum.c; _src/core/init.c; " +
	"_src/core/ip.c; _src/core/mem.c; _src/core/memp.c; _src/core/netif.c; " +
	"_src/core/pbuf.c; _src/core/stats.c; _src/core/sys.c; _src/core/tcp.c; " +
	"_src/core/tcp_in.c; _src/core/tcp_out.c; _src/core/timeouts.c; _src/core/udp.c; " +
	"_src/core/ipv4/dhcp.c; _src/core/ipv4/etharp.c; _src/core/ipv4/icmp.c; " +
	"_src/core/ipv4/ip4.c; _src/core/ipv4/ip4_addr.c; _src/core/ipv4/ip4_frag.c; " +
	"_src/netif/ethernet.c; " +
	"_src/api/api_lib.c; _src/api/api_msg.c; _src/api/err.c; _src/api/if_api.c; " +
	"_src/api/netbuf.c; _src/api/netdb.c; _src/api/netifapi.c; _src/api/sockets.c; _src/api/tcpip.c"
