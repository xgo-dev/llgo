//go:build llgo && baremetal && (esp32c3flash || esp32s31 || esp32s3)

package sntp

import (
	_ "github.com/xgo-dev/llgo/pkg/esp/lwip"
	"github.com/xgo-dev/llgo/pkg/esp/net"
)

// exchange performs one SNTP request/reply over a connected lwIP UDP
// socket. The connected form drops datagrams from any other peer, and the
// deadline bounds the whole send/receive attempt with the net package's
// bounded-quantum poll loop.
func exchange(server string, timeoutMs int32, req []byte) ([]byte, error) {
	ip, err := net.Resolve(server)
	if err != nil {
		return nil, err
	}
	c, err := net.DialUDP(nil, &net.Addr{IP: ip, Port: Port})
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if err := c.SetDeadline(timeoutMs); err != nil {
		return nil, err
	}
	if _, err := c.Write(req); err != nil {
		return nil, err
	}
	buf := make([]byte, packetSize)
	n, err := c.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}
