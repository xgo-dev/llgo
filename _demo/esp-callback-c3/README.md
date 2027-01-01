# ESP32-C3 C→Go callback step probe

Calls Go synchronously from two nested C frames and yields inside the inner
callback. The expected order keeps both C canaries live while a runnable Go
producer runs, then returns through the original C stack:

```sh
LLGO_ROOT=/path/to/llgo /path/to/llgo run -force-esp-clang -target=esp32c3-emu -emulator -Oz .
```

Expected markers: `WAIT_ENTER g 2 canaries 3`, `PRODUCER g 3 canaries 3`,
`STEP_RAN true`, `WAIT_RETURN g 2 canaries 3`, both `C_RETURN ... ok 1`, and
`MAIN_DONE`.
