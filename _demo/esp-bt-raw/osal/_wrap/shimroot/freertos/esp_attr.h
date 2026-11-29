/* esp_attr.h override (BT build): the P1 link has no cache-disabled path,
 * and the esp32s31 image format packs one flash segment per output section,
 * so sectioned attributes must collapse into the default sections. This
 * file precedes the wifi tree's real esp_attr.h in the include path and
 * provides the macros the vendored BT sources use, all expanding to the
 * plain declaration - the same shape the wifi demo's normalized blobs use
 * (their *.iram1 sections were renamed into .text for the same reason). */
#ifndef SHIM_ESP_ATTR_H
#define SHIM_ESP_ATTR_H

#include <stdint.h>

#define IRAM_ATTR
#define DRAM_ATTR
#define IRAM_DATA_ATTR
#define IRAM_BSS_ATTR
#define DMA_ATTR
#define DRAM_ATTR_ALIGNED(n)
#define WORD_ALIGNED_ATTR
#define RTC_DATA_ATTR
#define RTC_RODATA_ATTR
#define RTC_NOINIT_ATTR
#define RTC_SLOW_ATTR
#define RTC_FAST_ATTR
#define NOINIT_ATTR
#define EXT_RAM_ATTR
#define EXT_RAM_BSS_ATTR

#ifndef FORCE_INLINE_ATTR
#define FORCE_INLINE_ATTR static inline __attribute__((always_inline))
#endif
#ifndef __NOINIT_ATTR
#define __NOINIT_ATTR
#endif

#ifndef IRAM_ATTR_64MCPU
#define IRAM_ATTR_64MCPU
#endif
#define ESP_ATTR_SECTION(x)

#endif /* SHIM_ESP_ATTR_H */
