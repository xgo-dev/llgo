module github.com/xgo-dev/llgo

go 1.27.0

require (
	github.com/coder/websocket v1.8.15
	github.com/google/pprof v0.0.0-20260709232956-b9395ee17fa0
	github.com/goplus/cobra v1.9.12 //xgo:class
	github.com/goplus/gogen v1.26.7
	github.com/goplus/lib v0.7.1
	github.com/goplus/mod v0.22.1
	github.com/mattn/go-tty v0.0.8
	github.com/qiniu/x v1.19.3
	github.com/tdewolff/minify/v2 v2.24.19
	github.com/xgo-dev/llgo/runtime v0.0.0-00010101000000-000000000000
	github.com/xgo-dev/llvm v0.11.0
	github.com/xgo-dev/plan9asm v0.7.0
	go.bug.st/serial v1.6.4
	go.yaml.in/yaml/v3 v3.0.6
	golang.org/x/mod v0.43.0
	golang.org/x/sys v0.48.0
	golang.org/x/tools v0.52.0
)

require (
	github.com/creack/goselect v0.1.2 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/tdewolff/parse/v2 v2.8.16 // indirect
	golang.org/x/arch v0.14.0 // indirect
	golang.org/x/sync v0.23.0 // indirect
)

replace github.com/xgo-dev/llgo/runtime => ./runtime

// v0.51.0 plus the generic-method wrapper fix; remove when upstream includes it.
replace golang.org/x/tools => github.com/xgo-dev/tools v0.51.1

// This public fork pins the review head of xgo-dev/llvm#62. Replace it with
// the upstream module version before merging so downstream builds inherit it.
replace github.com/xgo-dev/llvm v0.11.0 => github.com/zhouguangyuan0718/go-llvm v0.0.0-20261214015817-0fac8ae02bb4
