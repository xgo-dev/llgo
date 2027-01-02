/*
 * ESP32-S3 baremetal console and C runtime glue.
 *
 * Output goes to the USB-Serial/JTAG controller (the native USB port of the
 * ESP32-S3 devkits) and falls back to UART0 when no USB host drains the
 * endpoint (e.g. a board wired only through a USB-UART bridge).
 *
 * Register offsets follow ESP-IDF v6.1.1:
 *   components/soc/esp32s3/register/soc/usb_serial_jtag_reg.h
 *   components/soc/esp32s3/register/soc/uart_reg.h
 *   components/soc/esp32s3/register/soc/timer_group_reg.h
 *   components/soc/esp32s3/register/soc/rtc_cntl_reg.h
 */

#include <errno.h>
#include <stddef.h>
#include <stdint.h>
#include <sys/types.h>

#ifdef ESP32S3_BOOTLOADER
/* ESP-IDF app descriptor for the second-stage bootloader.  The S3 MMU page
 * size is fixed at 64 KiB (log2 = 16). */
typedef struct {
    unsigned int magic_word;
    unsigned int secure_version;
    unsigned int reserv1[2];
    char version[32];
    char project_name[32];
    char time[16];
    char date[16];
    char idf_ver[32];
    unsigned char app_elf_sha256[32];
    unsigned short min_efuse_blk_rev_full;
    unsigned short max_efuse_blk_rev_full;
    unsigned char mmu_page_size;
    unsigned char spi_flash_mode;
    unsigned char reserv3[2];
    unsigned int reserv2[18];
} esp_app_desc_t;

__attribute__((section(".appdesc"), used, aligned(4)))
const esp_app_desc_t llgo_app_desc = {
    .magic_word = 0xABCD5432u,
    .version = "1.0.0",
    .project_name = "llgo",
    .time = "00:00:00",
    .date = "Jan  1 2025",
    .idf_ver = "llgo-baremetal",
    .min_efuse_blk_rev_full = 0,
    .max_efuse_blk_rev_full = 0xFFFF,
    .mmu_page_size = 16, /* log2(64 KiB), the S3 MMU page size */
    .spi_flash_mode = 2, /* DIO, matching the image header */
};
#endif

/* USB-Serial/JTAG: EP1 at +0x0, EP1_CONF at +0x4.
 * EP1_CONF: bit0 wr_done (flush), bit1 serial_in_ep_data_free (TX room). */
#define ESP_USB_SJ_BASE 0x60038000u
#define ESP_USB_SJ_EP1 (*(volatile uint32_t *)(ESP_USB_SJ_BASE + 0x0u))
#define ESP_USB_SJ_EP1_CONF (*(volatile uint32_t *)(ESP_USB_SJ_BASE + 0x4u))

/* UART0: FIFO at +0x0, STATUS at +0x1c (TXFIFO_CNT bits 25:16). */
#define ESP_UART0_FIFO_REG (*(volatile uint32_t *)0x60000000u)
#define ESP_UART0_STATUS_REG (*(volatile uint32_t *)0x6000001Cu)
#define ESP_UART0_TXFIFO_FULL 126u

static inline int esp_usb_sj_writable(void) {
  return (int)((ESP_USB_SJ_EP1_CONF >> 1) & 1u);
}

static inline void esp_usb_sj_flush(void) {
  ESP_USB_SJ_EP1_CONF |= 1u; /* wr_done */
}

/* One 64-byte packet: a full packet is an incomplete USB transaction until a
 * ZLP follows, so keep chunks at 63 bytes and flush explicitly. */
#define USB_SJ_CHUNK_MAX 63
/* After wr_done the writable flag returns once the host drains the packet.
 * Bound the wait so a hostless port degrades to dropped output. */
#define USB_SJ_FLUSH_SPIN 200000

/* ---- UART0 console fallback setup ----------------------------------------
 *
 * The ROM leaves UART0 on its own 40 MHz XTAL-derived configuration; after
 * esp_s3_clk_init moves the APB clock to 80 MHz the old divider no longer
 * gives the right baud, and the pads are not routed through the GPIO
 * matrix. The first fallback write programs UART0 the way the S3 uart
 * backend does (pkg/esp/uart/uart_regs_esp32s3.go): bus clock on, reset
 * pulse, memory forced on, APB clock source, 115200 8N1 on GPIO43 (U0TXD)
 * / GPIO44 (U0RXD).
 */
#define ESP_UART0_BASE 0x60000000u
#define ESP_UART0_CLKDIV (ESP_UART0_BASE + 0x14u)
#define ESP_UART0_CONF0 (ESP_UART0_BASE + 0x20u)
#define ESP_UART0_MEM_CONF (ESP_UART0_BASE + 0x60u)
#define ESP_UART0_CLK_CONF (ESP_UART0_BASE + 0x78u)
#define ESP_SYSTEM_BASE 0x600C0000u
#define ESP_SYSTEM_PERIP_CLK_EN0 (ESP_SYSTEM_BASE + 0x18u)
#define ESP_SYSTEM_PERIP_RST_EN0 (ESP_SYSTEM_BASE + 0x20u)
#define ESP_GPIO_BASE 0x60004000u
#define ESP_IO_MUX_BASE 0x60009000u

static void esp_uart0_init(void) {
  volatile uint32_t *uart_clk_conf = (volatile uint32_t *)ESP_UART0_CLK_CONF;
  volatile uint32_t *uart_conf0 = (volatile uint32_t *)ESP_UART0_CONF0;
  volatile uint32_t *uart_mem_conf = (volatile uint32_t *)ESP_UART0_MEM_CONF;
  volatile uint32_t *uart_clkdiv = (volatile uint32_t *)ESP_UART0_CLKDIV;
  volatile uint32_t *sys_clk_en0 = (volatile uint32_t *)ESP_SYSTEM_PERIP_CLK_EN0;
  volatile uint32_t *sys_rst_en0 = (volatile uint32_t *)ESP_SYSTEM_PERIP_RST_EN0;

  /* Bus clock on (SYSTEM_UART_CLK_EN bit 2) and a reset pulse with the
   * rst_core workaround. */
  *sys_clk_en0 |= 1u << 2;
  *sys_rst_en0 &= ~(1u << 2);
  *uart_clk_conf |= 1u << 23;
  *sys_rst_en0 |= 1u << 2;
  *sys_rst_en0 &= ~(1u << 2);
  *uart_clk_conf &= ~(1u << 23);

  /* The UART memory is power-gated by default on the S3. */
  *uart_mem_conf &= ~(1u << 27); /* mem_force_pd */
  *uart_mem_conf |= 1u << 28;    /* mem_force_pu */

  /* APB (80 MHz) source, pre-divider 1, 115200 post-divider:
   * (80e6 << 4) / 115200 = 11111 -> clkdiv 694, frag 7. */
  uint32_t conf = *uart_clk_conf;
  conf &= ~((0xFFu << 12) | (0x3u << 20));
  conf |= 1u << 20; /* sclk_sel = APB */
  *uart_clk_conf = conf;
  uint32_t clkdiv = (80u * 1000000u << 4) / 115200u;
  *uart_clkdiv = (clkdiv >> 4) | ((clkdiv & 0xFu) << 20);

  /* 8N1, no parity or flow control, then reset both FIFOs. */
  uint32_t c0 = *uart_conf0;
  c0 &= ~((0x3u << 2) | (0x3u << 4) | 0x3u);
  c0 |= (3u << 2) | (1u << 4);
  *uart_conf0 = c0;
  *uart_conf0 |= (1u << 17) | (1u << 18);
  *uart_conf0 &= ~((1u << 17) | (1u << 18));

  /* GPIO43 = U0TXD, GPIO44 = U0RXD through the GPIO matrix (IO_MUX GPIO
   * function = 1, input enable; UART0 signal index 12). */
  volatile uint32_t *mux43 = (volatile uint32_t *)(ESP_IO_MUX_BASE + 0x04u + 43u * 4u);
  volatile uint32_t *mux44 = (volatile uint32_t *)(ESP_IO_MUX_BASE + 0x04u + 44u * 4u);
  *mux43 = (*mux43 & ~(0x7u << 12)) | (1u << 12) | (1u << 9);
  *mux44 = (*mux44 & ~(0x7u << 12)) | (1u << 12) | (1u << 9) | (1u << 8);
  *(volatile uint32_t *)(ESP_GPIO_BASE + 0x554u + 43u * 4u) = 12u;
  *(volatile uint32_t *)(ESP_GPIO_BASE + 0x154u + 12u * 4u) = 44u | (1u << 7);
  *(volatile uint32_t *)(ESP_GPIO_BASE + 0x30u) = 1u << (43u - 32u);
}

static void esp_uart0_push(const uint8_t *buf, size_t len) {
  static int inited;
  if (!inited) {
    esp_uart0_init();
    inited = 1;
  }
  for (size_t i = 0; i < len; i++) {
    /* A UART0 that is not clocked (for instance after a light sleep
     * dropped the HP domain's clock) never drains the TX FIFO; bound the
     * wait so the console degrades to dropped output instead of hanging. */
    int spin = USB_SJ_FLUSH_SPIN;
    while (((ESP_UART0_STATUS_REG >> 16) & 0x3FFu) >= ESP_UART0_TXFIFO_FULL && spin-- > 0) {
    }
    if (spin <= 0) {
      return;
    }
    ESP_UART0_FIFO_REG = buf[i];
  }
}

static void esp_usb_push(const uint8_t *buf, size_t len) {
  static int on_uart0;
  static int uart0_pending;
  /* Mirror every write to UART0 as well, so a board whose native USB port
   * is not connected (or whose host never opens the USB-SJ port) still has
   * a console on the UART0 pins. */
  esp_uart0_push(buf, len);
  if (on_uart0) {
    return;
  }
  size_t off = 0;
  while (off < len) {
    while (off < len && esp_usb_sj_writable()) {
      ESP_USB_SJ_EP1 = buf[off++];
    }
    if (off < len) {
      esp_usb_sj_flush();
      int spin = USB_SJ_FLUSH_SPIN;
      while (!esp_usb_sj_writable() && spin-- > 0) {
      }
      if (spin <= 0) {
        /* Two consecutive timeouts prove there is no USB host; a lone early
         * timeout may just be the enumeration race after a port-open reset. */
        if (uart0_pending) {
          /* Already mirrored to UART0 at the top of this call. */
          on_uart0 = 1;
          uart0_pending = 0;
          return;
        }
        uart0_pending = 1;
        return;
      }
      uart0_pending = 0;
    }
  }
  esp_usb_sj_flush();
}

/* Polled console write for the early panic/fault report
 * (runtime/internal/runtime/_wrap/earlypanic_xtensa.c): reuses the same
 * USB-Serial/JTAG EP1 + UART0 tee as _write, with no stdio, allocation or
 * locks, so reports still print before the runtime console exists. */
void llgo_early_s3_console_write(const char *s, unsigned int n) {
  esp_usb_push((const uint8_t *)s, n);
}

ssize_t _write(int fd, const void *buf, size_t count) {
  if (fd != 1 && fd != 2) {
    errno = EBADF;
    return -1;
  }
  const uint8_t *data = (const uint8_t *)buf;
  uint8_t chunk[USB_SJ_CHUNK_MAX];
  size_t n = 0;
  for (size_t i = 0; i < count; i++) {
    uint8_t c = data[i];
    size_t need = (c == '\n') ? 2 : 1;
    if (n + need > sizeof(chunk)) {
      esp_usb_push(chunk, n);
      n = 0;
    }
    if (c == '\n') {
      chunk[n++] = '\r';
    }
    chunk[n++] = c;
    if (c == '\n') {
      esp_usb_push(chunk, n);
      n = 0;
    }
  }
  if (n > 0) {
    esp_usb_push(chunk, n);
  }
  return (ssize_t)count;
}

/* Strong override of newlib's weak _exit (glibc syscalls.c uses semihosting
 * through sim-call.S, which has no host on bare hardware). Watchdogs were
 * already disarmed at startup, so park the core quietly. */
__attribute__((used, noreturn)) void _exit(int status) {
  (void)status;
  for (;;) {
    __asm__ volatile("waiti 0");
  }
}

/* ---- ESP32-S3 clock bring-up ---------------------------------------------
 *
 * The ROM bootloader leaves the CPU on XTAL/2 (20 MHz) with the BBPLL
 * unconfigured.  The WiFi/BT modem (and therefore the PHY calibration) needs
 * the 480 MHz BBPLL, and the rest of the port expects the CPU at 240 MHz like
 * an IDF build.  Sequence from ESP-IDF v6.1.1: rtc_clk_init ->
 * rtc_clk_cpu_freq_to_pll_mhz -> clk_ll_bbpll_*.
 */
/* The three ROM entries live in esp32s3.rom.ld, which only the radio
 * package links (LLGoPackage); a baremetal program without WiFi/BT does
 * not pull the script in, so call the ROM by address - the same shape the
 * C3 clock code uses. Addresses from esp32s3.rom.ld:445,1395-1396. */
#define S3_ROM_ETS_UPDATE_CPU_FREQ 0x40001a4cu
#define S3_ROM_REGI2C_WRITE        0x40005d60u
#define S3_ROM_REGI2C_WRITE_MASK   0x40005d6cu

static void s3_rom_regi2c_write(uint8_t block, uint8_t host_id, uint8_t reg_add, uint8_t data) {
  ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t))(uintptr_t)S3_ROM_REGI2C_WRITE)(block, host_id, reg_add, data);
}

static void s3_rom_regi2c_write_mask(uint8_t block, uint8_t host_id, uint8_t reg_add,
                                     uint8_t msb, uint8_t lsb, uint8_t data) {
  ((void (*)(uint8_t, uint8_t, uint8_t, uint8_t, uint8_t, uint8_t))(uintptr_t)S3_ROM_REGI2C_WRITE_MASK)(
      block, host_id, reg_add, msb, lsb, data);
}

static void s3_rom_update_cpu_freq(uint32_t cpu_freq_mhz) {
  ((void (*)(uint32_t))(uintptr_t)S3_ROM_ETS_UPDATE_CPU_FREQ)(cpu_freq_mhz);
}

#define ESP_REG32(addr) (*(volatile uint32_t *)(uintptr_t)(addr))

void esp_s3_clk_init(void) {
  /* BBPLL: enable the internal i2c bus, power up, select 480 MHz */
  ESP_REG32(0x6000E044u) &= ~(1u << 17); /* ANA_CONFIG: I2C_BBPLL */
  ESP_REG32(0x60008000u) &= ~((1u << 10) | (1u << 8) | (1u << 9));
  ESP_REG32(0x600C0010u) |= (1u << 2); /* PLL_FREQ_SEL = 480M */

  /* analog part: 480 MHz from 40 MHz XTAL, self-calibrating */
  ESP_REG32(0x6000E040u) &= ~(1u << 2);
  ESP_REG32(0x6000E040u) |= (1u << 3);
  s3_rom_regi2c_write(0x66, 1, 4, 0x6B);
  s3_rom_regi2c_write(0x66, 1, 2, 0x50);
  s3_rom_regi2c_write(0x66, 1, 3, 8);
  s3_rom_regi2c_write_mask(0x66, 1, 5, 2, 0, 0);
  s3_rom_regi2c_write_mask(0x66, 1, 5, 6, 4, 0);
  s3_rom_regi2c_write(0x66, 1, 6, 0x73);
  s3_rom_regi2c_write_mask(0x66, 1, 9, 1, 0, 3);
  while (!(ESP_REG32(0x6000E040u) & (1u << 24))) {
  }
  ESP_REG32(0x6000E040u) &= ~(1u << 3);
  ESP_REG32(0x6000E040u) |= (1u << 2);

  /* CPU: 240 MHz from PLL */
  ESP_REG32(0x600C0010u) = (ESP_REG32(0x600C0010u) & ~3u) | 2u;
  ESP_REG32(0x600C0060u) &= ~0x3FFu;
  ESP_REG32(0x600C0060u) = (ESP_REG32(0x600C0060u) & ~0xC00u) | (1u << 10);
  /* Let the PLL switch settle: a flash literal fetch right after the
   * switch hangs (the S3 flash clock follows the CPU clock source). */
  for (volatile int i = 0; i < 200; i++) {
  }
  s3_rom_update_cpu_freq(240);
}

// ============================================================================
// Strong board hooks for the dev baremetal runtime (os_baremetal.go)
// ============================================================================
int32_t llgo_baremetal_write(uintptr_t fd, const void *p, int32_t n) {
    if (p == 0 || n <= 0) {
        return 0;
    }
    return (int32_t)_write((int)fd, p, (size_t)n);
}

void llgo_baremetal_abort(int32_t code) {
    (void)code;
    for (;;) {
        __asm__ volatile("waiti 0");
    }
}

static uint32_t esp_s3_board_ccount(void) {
    uint32_t v;
    __asm__ volatile("rsr %0, ccount" : "=r"(v));
    return v;
}

/* The CCOUNT clock rate follows the CPU frequency selector. Keep the
 * monotonic nanosecond accumulator in this C substrate so pm/sleep clock
 * changes flush the elapsed segment at the old rate before switching; the
 * Go runtime adds its post-light-sleep offset on top of this reading. */
unsigned int llgoS3TicksPerUs = 240u;
static uint32_t s3_clock_last;
static uint32_t s3_clock_rem;
static uint64_t s3_clock_ns;
static int s3_clock_started;

/* Mask interrupts while the 32-bit CCOUNT accumulator and rate are updated:
 * the level-2 BT ISR can reach the timer hook through the vendor blob. */
static uint32_t s3_clock_lock(void) {
    uint32_t state;
    __asm__ volatile("rsil %0, 15" : "=r"(state) :: "memory");
    return state;
}

static void s3_clock_unlock(uint32_t state) {
    __asm__ volatile("wsr %0, ps; rsync" :: "r"(state) : "memory");
}

static void s3_clock_advance_locked(void) {
    uint32_t now = esp_s3_board_ccount();
    uint32_t rate = llgoS3TicksPerUs ? llgoS3TicksPerUs : 240u;
    if (!s3_clock_started) {
        s3_clock_started = 1;
        s3_clock_last = now;
        s3_clock_ns = (uint64_t)now * 1000u / rate;
        return;
    }
    uint32_t delta = now - s3_clock_last;
    s3_clock_last = now;
    uint64_t num = (uint64_t)s3_clock_rem + (uint64_t)delta * 1000u;
    s3_clock_ns += num / rate;
    s3_clock_rem = (uint32_t)(num % rate);
}

void llgoS3SetTicksPerUs(unsigned int mhz) {
    if (mhz == 0) {
        return;
    }
    uint32_t state = s3_clock_lock();
    if (s3_clock_started) {
        s3_clock_advance_locked();
    }
    llgoS3TicksPerUs = mhz;
    s3_clock_unlock(state);
}

int64_t llgo_baremetal_nanotime(void) {
    uint32_t state = s3_clock_lock();
    s3_clock_advance_locked();
    int64_t ns = (int64_t)s3_clock_ns;
    s3_clock_unlock(state);
    return ns;
}

void llgo_baremetal_sleep_ns(int64_t ns) {
    if (ns <= 0) {
        return;
    }
    uint32_t rate = llgoS3TicksPerUs ? llgoS3TicksPerUs : 240u;
    uint32_t start = esp_s3_board_ccount();
    /* rate is ticks per microsecond; ns is nanoseconds. */
    uint64_t ticks = ((uint64_t)ns * rate + 999u) / 1000u;
    if (ticks == 0 || ticks > 0xffffffffu) {
        return;
    }
    for (uint32_t guard = 0; guard < (1u << 22); guard++) {
        if ((uint32_t)(esp_s3_board_ccount() - start) >= (uint32_t)ticks) {
            return;
        }
    }
}

/* Scheduler idle wait: try the optional light-sleep hook (exported by
 * pkg/esp/pm when linked), otherwise busy-wait for the same interval. The
 * weak reference is null for images without pm, so normal sleep_ns timing is
 * unchanged. */
extern int32_t llgo_baremetal_idle_light_sleep(uint32_t delta_us) __attribute__((weak));

void llgo_baremetal_idle_wait_ns(int64_t ns)
{
    if (ns > 0 && ns >= 2000000) {
        uint64_t us = (uint64_t)ns / 1000u;
        if (us > 0xffffffffu) {
            us = 0xffffffffu;
        }
        if (llgo_baremetal_idle_light_sleep != 0 &&
            llgo_baremetal_idle_light_sleep((uint32_t)us) != 0) {
            return;
        }
    }
    llgo_baremetal_sleep_ns(ns);
}

/* mmio.Cycles uses CCOUNT at the current CPU clock rate. */
unsigned int llgoTimeTicksPerUs(void) {
    return llgoS3TicksPerUs;
}
