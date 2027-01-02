//go:build llgo && baremetal

package tls

import (
	"context"
	"errors"
	"io"
	"net"
	"time"
)

const (
	VersionTLS10                            = 0x0301
	VersionTLS11                            = 0x0302
	VersionTLS12                            = 0x0303
	VersionTLS13                            = 0x0304
	TLS_AES_128_GCM_SHA256                  = 0x1301
	TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256   = 0xc02f
	TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256 = 0xc02b
	TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384   = 0xc030
	TLS_RSA_WITH_RC4_128_SHA                = 0x0005
)

type Certificate struct {
	Certificate                 [][]byte
	PrivateKey                  any
	OCSPStaple                  []byte
	SignedCertificateTimestamps [][]byte
	Leaf                        any
}
type ClientHelloInfo struct {
	CipherSuites      []uint16
	ServerName        string
	SupportedCurves   []CurveID
	SupportedPoints   []uint8
	SignatureSchemes  []SignatureScheme
	SupportedProtos   []string
	SupportedVersions []uint16
	Conn              net.Conn
	config            *Config
}
type ConnectionState struct {
	Version                     uint16
	HandshakeComplete           bool
	DidResume                   bool
	CipherSuite                 uint16
	NegotiatedProtocol          string
	NegotiatedProtocolIsMutual  bool
	ServerName                  string
	PeerCertificates            []any
	VerifiedChains              [][]any
	SignedCertificateTimestamps [][]byte
	OCSPResponse                []byte
	TLSUnique                   []byte
	ECHAccepted                 bool
	eCHInner                    bool
	curveID                     CurveID
	ekm                         func(string, []byte, int) ([]byte, error)
}
type CurveID uint16
type SignatureScheme uint16
type ClientAuthType int

const (
	NoClientCert ClientAuthType = iota
	RequestClientCert
	RequireAnyClientCert
	VerifyClientCertIfGiven
	RequireAndVerifyClientCert
)

type RenegotiationSupport int

const (
	RenegotiateNever RenegotiationSupport = iota
	RenegotiateOnceAsClient
	RenegotiateFreelyAsClient
)

type Config struct {
	Rand                                io.Reader
	Time                                func() time.Time
	Certificates                        []Certificate
	NameToCertificate                   map[string]*Certificate
	GetCertificate                      func(*ClientHelloInfo) (*Certificate, error)
	GetClientCertificate                func(*CertificateRequestInfo) (*Certificate, error)
	GetConfigForClient                  func(*ClientHelloInfo) (*Config, error)
	VerifyPeerCertificate               func(rawCerts [][]byte, verifiedChains [][]any) error
	VerifyConnection                    func(ConnectionState) error
	RootCAs                             any
	NextProtos                          []string
	ServerName                          string
	ClientAuth                          ClientAuthType
	ClientCAs                           any
	InsecureSkipVerify                  bool
	CipherSuites                        []uint16
	PreferServerCipherSuites            bool
	SessionTicketsDisabled              bool
	SessionTicketKey                    [32]byte
	ClientSessionCache                  ClientSessionCache
	MinVersion                          uint16
	MaxVersion                          uint16
	CurvePreferences                    []CurveID
	DynamicRecordSizingDisabled         bool
	Renegotiation                       RenegotiationSupport
	KeyLogWriter                        io.Writer
	EncryptedClientHelloConfigList      []byte
	EncryptedClientHelloRejectionVerify func(ConnectionState) error
}
type ClientSessionCache any
type CertificateRequestInfo struct {
	AcceptableCAs    [][]byte
	SignatureSchemes []SignatureScheme
	Version          uint16
}

func (c *Config) Clone() *Config {
	if c == nil {
		return &Config{}
	}
	n := *c
	return &n
}

type Conn struct {
	net.Conn
	config            *Config
	isClient          bool
	handshakeComplete bool
	handshakeErr      error
}

func Client(c net.Conn, config *Config) *Conn              { return &Conn{Conn: c, config: config, isClient: true} }
func Server(c net.Conn, config *Config) *Conn              { return &Conn{Conn: c, config: config} }
func (c *Conn) Handshake() error                           { return errors.New("crypto/tls: TLS not supported on bare metal") }
func (c *Conn) HandshakeContext(ctx context.Context) error { return c.Handshake() }
func (c *Conn) ConnectionState() ConnectionState           { return ConnectionState{} }
func (c *Conn) NetConn() net.Conn                          { return c.Conn }
func (c *Conn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}
func (c *Conn) Read(b []byte) (int, error)         { return c.Conn.Read(b) }
func (c *Conn) Write(b []byte) (int, error)        { return c.Conn.Write(b) }
func (c *Conn) Close() error                       { return c.Conn.Close() }
func (c *Conn) LocalAddr() net.Addr                { return c.Conn.LocalAddr() }
func (c *Conn) RemoteAddr() net.Addr               { return c.Conn.RemoteAddr() }
func (c *Conn) SetDeadline(t time.Time) error      { return c.Conn.SetDeadline(t) }
func (c *Conn) SetReadDeadline(t time.Time) error  { return c.Conn.SetReadDeadline(t) }
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.Conn.SetWriteDeadline(t) }
func Dial(network, addr string, config *Config) (*Conn, error) {
	return nil, errors.New("crypto/tls: TLS not supported on bare metal")
}

type Dialer struct {
	NetDialer *net.Dialer
	Config    *Config
	NetDial   func(network, addr string) (net.Conn, error)
}

func (d *Dialer) Dial(network, addr string) (net.Conn, error) {
	return nil, errors.New("crypto/tls: TLS not supported on bare metal")
}
func (d *Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return nil, errors.New("crypto/tls: TLS not supported on bare metal")
}
func DialWithDialer(dialer *net.Dialer, network, addr string, config *Config) (*Conn, error) {
	return nil, errors.New("crypto/tls: TLS not supported on bare metal")
}

type listener struct {
	net.Listener
	config *Config
}

func (l *listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return Server(c, l.config), nil
}
func NewListener(l net.Listener, config *Config) net.Listener {
	return &listener{Listener: l, config: config}
}
func Listen(network, laddr string, config *Config) (net.Listener, error) {
	l, err := net.Listen(network, laddr)
	if err != nil {
		return nil, err
	}
	return NewListener(l, config), nil
}
func LoadX509KeyPair(certFile, keyFile string) (Certificate, error) {
	return Certificate{}, errors.New("crypto/tls: TLS not supported on bare metal")
}
func X509KeyPair(certPEMBlock, keyPEMBlock []byte) (Certificate, error) {
	return Certificate{}, errors.New("crypto/tls: TLS not supported on bare metal")
}

type RecordHeaderError struct {
	Msg          string
	RecordHeader [5]byte
	Conn         net.Conn
}

func (e RecordHeaderError) Error() string { return "tls: " + e.Msg }
