// peersrv - the host-side peer for the esp-net-raw acceptance run, one
// process serving all three gates:
//
//	:9000  TCP echo (G2: the firmware's Dial lands on the NAT alias
//	       192.168.4.1:9000, which the emulator forwards here)
//	:9201  UDP echo (G4: the firmware's datagrams, forwarded the same way)
//	:9713  TCP connect-in (G3: the emulator's hostfwd maps host 127.0.0.1:9713
//	       to the firmware's 192.168.4.2:9713, so this client connects into
//	       the firmware's Listener; it echoes every chunk the firmware
//	       sends, which is the data the firmware's gate reads back)
//
// Log lines are the host-side evidence in the acceptance run.
package main

import (
	"io"
	"net"
	"time"
)

func main() {
	go udpEcho()
	go connectIn()
	tcpEcho()
}

func tcpEcho() {
	ln, err := net.Listen("tcp", "127.0.0.1:9000")
	if err != nil {
		println("peersrv: tcp listen:", err.Error())
		return
	}
	println("peersrv: tcp echo on 127.0.0.1:9000")
	for {
		c, err := ln.Accept()
		if err != nil {
			continue
		}
		println("peersrv: echo peer in:", c.RemoteAddr().String())
		go func(c net.Conn) {
			defer c.Close()
			n, _ := io.Copy(c, c)
			println("peersrv: echo done:", n, "bytes")
		}(c)
	}
}

func udpEcho() {
	a, err := net.ResolveUDPAddr("udp", "127.0.0.1:9201")
	if err != nil {
		return
	}
	c, err := net.ListenUDP("udp", a)
	if err != nil {
		println("peersrv: udp listen:", err.Error())
		return
	}
	println("peersrv: udp echo on 127.0.0.1:9201")
	var buf [2048]byte
	for {
		n, ra, err := c.ReadFrom(buf[:])
		if err != nil {
			continue
		}
		c.WriteTo(buf[:n], ra)
	}
}

// connectIn retries until the firmware's listener answers (the gate opens
// it a few seconds into the run), then echoes everything back - the shape
// the gate needs for its write/read-back round.
func connectIn() {
	for {
		c, err := net.DialTimeout("tcp", "127.0.0.1:9713", 2*time.Second)
		if err == nil {
			println("peersrv: connected into firmware listener")
			n, _ := io.Copy(c, c)
			println("peersrv: connect-in echoed:", n, "bytes")
			c.Close()
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}
