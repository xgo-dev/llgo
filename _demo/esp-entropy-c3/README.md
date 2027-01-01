# esp-entropy-c3

ESP32-C3 hardware-entropy and SAR ownership probe. Build for
`esp32c3-flash-basic`, flash at 0x10000, and reset. It samples four exclusive
SAR windows (256 bytes each), checks bit distribution and hashes, verifies ADC
and temperature-sensor exclusion, and checks that the RF entropy gate opens
only while the PHY is active. Emulation cannot validate the SAR/RF sources.

Expected marker: `ENTROPY PASS` and `EXCLUSION adc_busy true temp_busy true`.
