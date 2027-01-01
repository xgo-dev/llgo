# esp-wakenet-dev

Build-matrix and hardware probe for `pkg/esp/wakenet` (ESP-SR WakeNet). It
loads the model container from the flash `model` partition (falling back to
`srmodels`), prints the engine model/chunk/rate contract, feeds one synthetic
16 kHz chunk and prints the detection state. On a board without a model
partition it reports the init error and still ends with `wakenet: DONE`.

Build targets: `esp32s31-f-flash` (hard-float S31, `.psram_bss` model
working set), `esp32s3-psram` (direct-boot Xtensa S3 with PSRAM) and
`esp32s3-psram-flash` (S3 app behind the ESP-IDF second-stage bootloader,
flashed at 0x10000 with a partition table at 0x8000 and a `model` data
partition). The probe embeds the 16 kHz mono `你好小智。小智小智。` utterance
and feeds it to the engine in 512-sample chunks.
