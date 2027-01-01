# esp-wakenet-dev

Build-matrix and hardware probe for `pkg/esp/wakenet` (ESP-SR WakeNet). It
loads the model container from the flash `model` partition (falling back to
`srmodels`), prints the engine model/chunk/rate contract, feeds one synthetic
16 kHz chunk and prints the detection state. On a board without a model
partition it reports the init error and still ends with `wakenet: DONE`.

Build targets: `esp32s31-f-flash` (hard-float S31, `.psram_bss` model
working set) and `esp32s3-psram` (Xtensa S3 with PSRAM).
