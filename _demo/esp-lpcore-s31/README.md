# esp-lpcore-s31

ESP32-S31 LP-core program load and deep-sleep wakeup probe: loads a small
assembled RISC-V program into LP RAM, enters deep sleep, and lets the LP
core wake the HP core while bumping a counter in retained LP RAM. A 5 s
timer is armed as a safety net.

## Build and flash

```bash
llgo build -target esp32s31-flash -goroutine-stack-size 8192 -obin -o app.bin .
```

Flash at `0x10000`. Each boot repeats the cycle and prints the wake cause.

## Expected output

```
esp-lpcore-s31: LP core program + deep-sleep LP core wakeup, no esp-idf
boot: reset_cause=... wake_cause=... (...)
lp: counter=... lp_ram=8192 bytes
CHECK lp core wake ok (the LP core woke the HP core from deep sleep)
entering deep sleep: lp core wakes HP (timer safety net 5s)
```
