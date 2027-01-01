# ESP32-C3 runtime regression probe

The probe checks RV32 mixed-width struct stores and reads, including the array stride used by `unsafe.Sizeof`. It then runs a parent and child with overlapping `time.Sleep` calls. It does not link Wi-Fi or use a network.

From this directory, with `LLGO_ROOT` pointing to this checkout:

```sh
llgo build -force-esp-clang -target esp32c3-flash-basic -gc=nogc -obin -o app.bin .
esptool --chip esp32c3 merge-bin -o app.img \
  0x0 "$BOOTLOADER" 0x8000 "$PARTITION_TABLE" 0x10000 app.bin
esp-emu --chip esp32c3 --firmware app.img --console usb-jtag --timeout 5s > probe.log 2>&1
grep -Fx 'runtime probe: PASS' probe.log
```

Use a bootloader and factory-app partition table matching the board. Check the `PASS` line: emulator timeouts alone do not signal a failing probe. The no-GC option isolates scheduling and layout from heap pressure. Repeat without it to exercise the default conservative GC.
