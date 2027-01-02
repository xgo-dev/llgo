/* C-kernel build: the NN stack compiles as the esp32c3-class C target so
 * dl_base_isa.hpp picks dl_base_c.h (the portable kernel declarations) and
 * dl_define_private turns every PIE/XTENSA boost off. The ESP32-S31/ESP32-S3
 * chip identity lives in the firmware; only this NN compile sees the c3 one. */
#define CONFIG_IDF_TARGET "esp32c3"
#define CONFIG_IDF_TARGET_ESP32C3 1
#define CONFIG_FREERTOS_UNICORE 1
#define CONFIG_FREERTOS_NUMBER_OF_CORES 1
