#ifndef __ESP_ATTR_H__
#define __ESP_ATTR_H__

/* Keep NimBLE host & mempool code in Flash XIP to preserve C3's 384 KiB SRAM. */
#ifndef IRAM_ATTR
#define IRAM_ATTR
#endif
#ifndef DRAM_ATTR
#define DRAM_ATTR
#endif
#ifndef EXT_RAM_BSS_ATTR
#define EXT_RAM_BSS_ATTR
#endif
#ifndef WORD_ALIGNED_ATTR
#define WORD_ALIGNED_ATTR __attribute__((aligned(4)))
#endif
#ifndef FLAG_ATTR
#define FLAG_ATTR(TYPE)
#endif
#ifndef FORCE_INLINE_ATTR
#define FORCE_INLINE_ATTR static inline __attribute__((always_inline))
#endif
#ifndef NOINLINE_ATTR
#define NOINLINE_ATTR __attribute__((noinline))
#endif
#ifndef BIT
#define BIT(nr) (1UL << (nr))
#endif
#ifndef IDF_DEPRECATED
#define IDF_DEPRECATED(REASON)
#endif

#endif
