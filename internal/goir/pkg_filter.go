package goir

// FilterGlobals removes every global for which keep(g) returns false from a
// mutable Package without affecting any frozen parent Package.
func (p *Package) FilterGlobals(keep func(Global) bool) {
	p.requireMutable()
	if len(p.globals) == 0 || keep == nil {
		return
	}
	dst := p.globals[:0]
	for _, g := range p.globals {
		if keep(g) {
			dst = append(dst, g)
		}
	}
	if len(dst) == len(p.globals) {
		return
	}
	clear(p.globals[len(dst):])
	p.globals = dst
}

// FilterFuncs removes every function for which keep(f) returns false from a
// mutable Package and rebuilds funcIndex without affecting any frozen parent Package.
func (p *Package) FilterFuncs(keep func(Func) bool) {
	p.requireMutable()
	if len(p.funcs) == 0 || keep == nil {
		return
	}
	dst := p.funcs[:0]
	for _, rec := range p.funcs {
		if keep(Func{rec: rec}) {
			dst = append(dst, rec)
		}
	}
	if len(dst) == len(p.funcs) {
		return
	}
	clear(p.funcs[len(dst):])
	p.funcs = dst
	p.funcIndex = make(map[string]int, len(dst))
	for i, rec := range dst {
		p.funcIndex[rec.sym] = i
	}
}
