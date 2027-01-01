# esp-opus-dev

Build-matrix and hardware roundtrip probe for `pkg/esp/opus`. It opens a
16 kHz mono Opus encoder and decoder, encodes 20 frames (20 ms each) of a
synthetic triangle tone, decodes every packet back to S16 PCM and prints the
state sizes plus signal/error energy for the SNR gate (>20 dB). The
comparison searches a few samples around OPUS_GET_LOOKAHEAD because the
fixed-point 16 kHz path can land one sample away from the nominal delay.

Built by `dev/check_esp_dev.sh` for `esp32c3-flash-basic`, `esp32s3` and
`esp32s31-flash`; on a board the console ends with `opus: DONE` and
`opus: SNR gate OK (>20 dB)`.
