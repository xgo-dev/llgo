# esp-hello-dev

Minimal bare-metal ESP hello using only the Go builtin `println` (no
`goplus/lib` dependency).

Build (use the `llgo` binary built from this tree and `LLGO_ROOT` pointing at
this checkout):

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32c3-flash-basic -obin -o hello.bin .
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32s3 -obin -o hello-s3.bin .
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32s31-flash -obin -o hello-s31.bin .
```

The program prints:

```
hello esp baremetal
```
