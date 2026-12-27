package foreignmethod

type Object interface {
	Name() string
	secret() int
}

type Base struct {
	label string
	code  int
}

func NewBase(label string, code int) *Base {
	return &Base{label: label, code: code}
}

func (b *Base) Name() string { return b.label }
func (b *Base) secret() int  { return b.code }

func Inspect(o Object) (string, int) {
	return o.Name(), o.secret()
}
