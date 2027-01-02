// Build-matrix link probe for pkg/esp/tls. The C3 flash-basic and S31
// f-flash targets pull the mbedTLS archive, lwIP socket ABI and radio entropy
// provider into the link; other targets compile the stub. It is not meant to
// be run without a configured network and TLS server.
package main

import "github.com/xgo-dev/llgo/pkg/esp/tls"

func main() {
	c, err := tls.Dial("127.0.0.1:443", 1000, &tls.Config{InsecureSkipVerify: true})
	if c != nil {
		_ = c.Close()
	}
	println("esp-tls-dev link probe:", err != nil)
}
