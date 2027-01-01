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

The codec/I2S control and data paths were verified separately on this
board: an I2S TX->RX pin loopback returned peak 8000, and setting
ES8311 `0x44` ADCDAT_SEL=4 (DACL + ADC digital feedback) while playing
the tone returned peak 8000 on the left channel, proving the codec clock,
DAC and ASDOUT paths work. The microphone/ADC path returned peak 1 (digital
silence) with the audited register values read back (`0x0D=0x01`,
`0x0E=0x02`, `0x14=0x1A`, `0x16=0x04`, `0x17=0xBF`, `0x44=0x08`), so the
remaining issue is the board's microphone/analog input or bias hardware,
not the I2S or codec register transport. This probe keeps the normal
audited init sequence; it does not add diagnostic register overrides.
