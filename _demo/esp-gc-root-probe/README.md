# esp-gc-root-probe

Minimal bare-metal GC root regression probe. It allocates a long-lived heap
object, forces `runtime.GC()`, then churns 2000 × 512-byte allocations while
checking the object's fields. Without shadow-root metadata the precise GC
overlay cannot see the package-global pointer and sweeps the object; with the
fix the probe prints `probe: OK`.

Run on the C3 emulator:

```sh
LLGO_ROOT=$PWD/../.. llgo run -force-esp-clang -target=esp32c3-emu -emulator .
```
