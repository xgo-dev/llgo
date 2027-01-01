# esp-audio-s31

Board bring-up probe for the ES8311 codec and the I2S audio path on the
ESP32-S31 Function-CoreBoard-1.

It drives the ES8311 over I2C (SDA 51, SCL 50, address 0x18) with the
audited 16 kHz / 4.096 MHz MCLK configuration from `pkg/esp/es8311`,
captures four 32 ms mono blocks through I2S RX (MCLK 52, BCLK 53, WS 55,
DIN 54) and prints RMS/peak/DC, then plays sixteen 32 ms stereo blocks of a
440 Hz tone through I2S TX (DOUT 56) with the NS4150B amplifier enabled on
GPIO 57. RX and TX are enabled one at a time because they share the clock
pins and the codec is the I2S slave.

Build with:

```sh
LLGO_ROOT=$PWD/../.. llgo build -force-esp-clang -target=esp32s31-flash -obin -o audio-s31.bin .
```

On the S31 board the console ends with `audio: DONE`; the speaker plays
the 440 Hz tone during the TX phase.

## Board note (2027-01-01, `/dev/cu.usbmodem2101`)

The ES8311 analog microphone path is live; its bias/ADC needs about one
second to settle after RX starts. With a 200 ms wait the capture read
digital silence (peak 1), while the 1 s wait reads the normal raw noise
floor (RMS ~10, peak ~45-52, matching the old xiaozhi raw-noise level of
39-64 before its +18 dB software gain). The audited register table is
unchanged (`0x14=0x1A` selects the analog MIC1P/MIC1N path,
`0x16=0x04`, `0x17=0xC8`). An I2S TX->RX loopback and the ES8311
ADCDAT_SEL=4 DAC digital-feedback probe both returned peak 8000, confirming
the I2S clock/DMA and codec DAC/ASDOUT paths.
