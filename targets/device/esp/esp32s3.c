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

static void esp_uart0_push(const uint8_t *buf, size_t len) {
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
  if (on_uart0) {
    esp_uart0_push(buf, len);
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
          on_uart0 = 1;
          esp_uart0_push(buf + off, len - off);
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
  s3_rom_update_cpu_freq(240);
}
