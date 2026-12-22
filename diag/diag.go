// Package diag defines structured compiler diagnostics shared across LLGo
// frontends, IR verifiers, drivers, CLI formatters, and external tools.
package diag

import "fmt"

// Severity classifies the impact level of a diagnostic.
type Severity uint8

const (
	SeverityNote Severity = iota
	SeverityWarning
	SeverityError
)

func (s Severity) String() string {
	switch s {
	case SeverityNote:
		return "note"
	case SeverityWarning:
		return "warning"
	case SeverityError:
		return "error"
	default:
		return "unknown"
	}
}

// Span locates a source range in file/line/column coordinates.
type Span struct {
	File    string
	Line    int
	Col     int
	EndLine int
	EndCol  int
}

func (s Span) IsValid() bool { return s.File != "" && s.Line > 0 }

func (s Span) String() string {
	if !s.IsValid() {
		return "<unknown>"
	}
	if s.Col > 0 {
		return fmt.Sprintf("%s:%d:%d", s.File, s.Line, s.Col)
	}
	return fmt.Sprintf("%s:%d", s.File, s.Line)
}

// Diagnostic represents one structured compiler message.
type Diagnostic struct {
	Code     string // Stable machine-readable code (e.g. "LLGO0101")
	Severity Severity
	Span     Span
	Message  string
	FixHint  string
}

func (d Diagnostic) IsError() bool { return d.Severity == SeverityError }

func (d Diagnostic) Error() string {
	if d.Code != "" {
		return fmt.Sprintf("%s: %s[%s]: %s", d.Span, d.Severity, d.Code, d.Message)
	}
	return fmt.Sprintf("%s: %s: %s", d.Span, d.Severity, d.Message)
}

// Bag collects diagnostics while preserving emission order.
type Bag struct {
	items     []Diagnostic
	hasErrors bool
}

func (b *Bag) Add(d Diagnostic) {
	b.items = append(b.items, d)
	if d.IsError() {
		b.hasErrors = true
	}
}

func (b *Bag) HasErrors() bool   { return b.hasErrors }
func (b *Bag) Len() int          { return len(b.items) }
func (b *Bag) All() []Diagnostic { return b.items }
