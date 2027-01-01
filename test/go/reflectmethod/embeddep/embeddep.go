package embeddep

type Base struct {
	X int
	Y int
}

func (b Base) M1() int    { return b.X + 1 }
func (b Base) M2() int    { return b.Y + 2 }
func (b Base) M3() string { return "base" }
func (b Base) M4(d int) int {
	return b.X + b.Y + d
}

type PtrBase struct {
	V int
}

func (p *PtrBase) Inc(d int) int {
	p.V += d
	return p.V
}

func (p *PtrBase) Val() int {
	return p.V
}

type Coder interface {
	Encode(v string) string
}

type RawCoder struct{}

func (RawCoder) Encode(v string) string { return "raw:" + v }

type PrefixCoder struct {
	Prefix string
	Coder
}

func (p PrefixCoder) Encode(v string) string {
	return p.Prefix + ":" + p.Coder.Encode(v)
}

type ShadowTLS struct {
	Token string
}

func (s ShadowTLS) String() string   { return "tls-string" }
func (s ShadowTLS) GoString() string { return "tls-gostring" }

type ShadowConfig struct {
	Host string
	ShadowTLS
}

func (c *ShadowConfig) String() string   { return "cfg-string:" + c.Host }
func (c *ShadowConfig) GoString() string { return "cfg-gostring:" + c.Host }
