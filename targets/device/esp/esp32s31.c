/*
 * SPDX-FileCopyrightText: 2021-2024 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */
#ifndef _SOC_USB_SERIAL_JTAG_STRUCT_H_
#define _SOC_USB_SERIAL_JTAG_STRUCT_H_

#ifdef __cplusplus
extern "C" {
#endif
#include "stdint.h"

// note(zzy): Structure definition from ESP-IDF:
// components/soc/esp32s31/register/soc/usb_serial_jtag_struct.h
// The ESP32-S31 register layout matches the ESP32-C3 one: USB_SERIAL_JTAG
// sits at a different base address (bound by targets/esp32s31.memory.ld),
// but EP1, EP1_CONF and the status/interrupt bit positions are identical.
typedef volatile struct usb_serial_jtag_dev_s {
    union {
        struct {
            uint32_t rdwr_byte                     :    32;  /*Although only low 8-bits is valid, but change it to 32bits to avoid there's no read/modify/write behaviour*/ /*Write and read byte data to/from UART Tx/Rx FIFO through this field. When USB_SERIAL_JTAG_SERIAL_IN_EMPTY_INT is set  then user can write data (up to 64 bytes) into UART Tx FIFO. When USB_SERIAL_JTAG_SERIAL_OUT_RECV_PKT_INT is set, user can check USB_SERIAL_JTAG_OUT_EP1_WR_ADDR and USB_SERIAL_JTAG_OUT_EP0_RD_ADDR to know how many data is received, then read that amount of data from UART Rx FIFO. */
        };
        uint32_t val;
    } ep1;
    union {
        struct {
            uint32_t wr_done : 1; /*Set this bit to indicate writing byte data to UART Tx FIFO is done.  This bit then
                                     stays 0 until data in UART Tx FIFO is read by the USB Host.*/
            uint32_t serial_in_ep_data_free
                : 1; /*1'b1: Indicate UART Tx FIFO is not full and data can be written into in. After writing
                        USB_SERIAL_JTAG_WR_DONE, this will be 1’b0 until the data is sent to the USB Host.*/
            uint32_t serial_out_ep_data_avail : 1; /*1'b1: Indicate there is data in UART Rx FIFO.*/
            uint32_t reserved3 : 29;               /*reserved*/
        };
        uint32_t val;
    } ep1_conf;
    union {
        struct {
            uint32_t jtag_in_flush_int_raw : 1; /*The raw interrupt bit turns to high level when a flush command is
                                                   received for IN endpoint 2 of JTAG.*/
            uint32_t sof_int_raw : 1; /*The raw interrupt bit turns to high level when a SOF frame is received.*/
            uint32_t serial_out_recv_pkt_int_raw : 1; /*The raw interrupt bit turns to high level when the Serial Port
                                                         OUT Endpoint received one packet.*/
            uint32_t serial_in_empty_int_raw
                : 1; /*The raw interrupt bit turns to high level when the Serial Port IN Endpoint is empty.*/
            uint32_t pid_err_int_raw : 1;  /*The raw interrupt bit turns to high level when a PID error is detected.*/
            uint32_t crc5_err_int_raw : 1; /*The raw interrupt bit turns to high level when a CRC5 error is detected.*/
            uint32_t crc16_err_int_raw
                : 1; /*The raw interrupt bit turns to high level when a CRC16 error is detected.*/
            uint32_t stuff_err_int_raw
                : 1; /*The raw interrupt bit turns to high level when a bit stuffing error is detected.*/
            uint32_t in_token_rec_in_ep1_int_raw
                : 1; /*The raw interrupt bit turns to high level when an IN token for IN endpoint 1 is received.*/
            uint32_t usb_bus_reset_int_raw
                : 1; /*The raw interrupt bit turns to high level when a USB bus reset is detected.*/
            uint32_t out_ep1_zero_payload_int_raw : 1; /*The raw interrupt bit turns to high level when OUT endpoint 1
                                                          received packet with zero payload.*/
            uint32_t out_ep2_zero_payload_int_raw : 1; /*The raw interrupt bit turns to high level when OUT endpoint 2
                                                          received packet with zero payload.*/
            uint32_t reserved12 : 20;                  /*reserved*/
        };
        uint32_t val;
    } int_raw;
    union {
        struct {
            uint32_t jtag_in_flush_int_st
                : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_JTAG_IN_FLUSH_INT interrupt.*/
            uint32_t sof_int_st : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_SOF_INT interrupt.*/
            uint32_t serial_out_recv_pkt_int_st
                : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_SERIAL_OUT_RECV_PKT_INT interrupt.*/
            uint32_t serial_in_empty_int_st
                : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_SERIAL_IN_EMPTY_INT interrupt.*/
            uint32_t pid_err_int_st : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_PID_ERR_INT interrupt.*/
            uint32_t crc5_err_int_st
                : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_CRC5_ERR_INT interrupt.*/
            uint32_t crc16_err_int_st
                : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_CRC16_ERR_INT interrupt.*/
            uint32_t stuff_err_int_st
                : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_STUFF_ERR_INT interrupt.*/
            uint32_t in_token_rec_in_ep1_int_st
                : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_IN_TOKEN_REC_IN_EP1_INT interrupt.*/
            uint32_t usb_bus_reset_int_st
                : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_USB_BUS_RESET_INT interrupt.*/
            uint32_t out_ep1_zero_payload_int_st
                : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_OUT_EP1_ZERO_PAYLOAD_INT interrupt.*/
            uint32_t out_ep2_zero_payload_int_st
                : 1; /*The raw interrupt status bit for the USB_SERIAL_JTAG_OUT_EP2_ZERO_PAYLOAD_INT interrupt.*/
            uint32_t reserved12 : 20; /*reserved*/
        };
        uint32_t val;
    } int_st;
    union {
        struct {
            uint32_t jtag_in_flush_int_ena
                : 1;                  /*The interrupt enable bit for the USB_SERIAL_JTAG_JTAG_IN_FLUSH_INT interrupt.*/
            uint32_t sof_int_ena : 1; /*The interrupt enable bit for the USB_SERIAL_JTAG_SOF_INT interrupt.*/
            uint32_t serial_out_recv_pkt_int_ena
                : 1; /*The interrupt enable bit for the USB_SERIAL_JTAG_SERIAL_OUT_RECV_PKT_INT interrupt.*/
            uint32_t serial_in_empty_int_ena
                : 1; /*The interrupt enable bit for the USB_SERIAL_JTAG_SERIAL_IN_EMPTY_INT interrupt.*/
            uint32_t pid_err_int_ena : 1;  /*The interrupt enable bit for the USB_SERIAL_JTAG_PID_ERR_INT interrupt.*/
            uint32_t crc5_err_int_ena : 1; /*The interrupt enable bit for the USB_SERIAL_JTAG_CRC5_ERR_INT interrupt.*/
            uint32_t crc16_err_int_ena
                : 1; /*The interrupt enable bit for the USB_SERIAL_JTAG_CRC16_ERR_INT interrupt.*/
            uint32_t stuff_err_int_ena
                : 1; /*The interrupt enable bit for the USB_SERIAL_JTAG_STUFF_ERR_INT interrupt.*/
            uint32_t in_token_rec_in_ep1_int_ena
                : 1; /*The interrupt enable bit for the USB_SERIAL_JTAG_IN_TOKEN_REC_IN_EP1_INT interrupt.*/
            uint32_t usb_bus_reset_int_ena
                : 1; /*The interrupt enable bit for the USB_SERIAL_JTAG_USB_BUS_RESET_INT interrupt.*/
            uint32_t out_ep1_zero_payload_int_ena
                : 1; /*The interrupt enable bit for the USB_SERIAL_JTAG_OUT_EP1_ZERO_PAYLOAD_INT interrupt.*/
            uint32_t out_ep2_zero_payload_int_ena
                : 1; /*The interrupt enable bit for the USB_SERIAL_JTAG_OUT_EP2_ZERO_PAYLOAD_INT interrupt.*/
            uint32_t reserved12 : 20; /*reserved*/
        };
        uint32_t val;
    } int_ena;
    union {
        struct {
            uint32_t jtag_in_flush_int_clr
                : 1;                  /*Set this bit to clear the USB_SERIAL_JTAG_JTAG_IN_FLUSH_INT interrupt.*/
            uint32_t sof_int_clr : 1; /*Set this bit to clear the USB_SERIAL_JTAG_JTAG_SOF_INT interrupt.*/
            uint32_t serial_out_recv_pkt_int_clr
                : 1; /*Set this bit to clear the USB_SERIAL_JTAG_SERIAL_OUT_RECV_PKT_INT interrupt.*/
            uint32_t serial_in_empty_int_clr
                : 1;                        /*Set this bit to clear the USB_SERIAL_JTAG_SERIAL_IN_EMPTY_INT interrupt.*/
            uint32_t pid_err_int_clr : 1;   /*Set this bit to clear the USB_SERIAL_JTAG_PID_ERR_INT interrupt.*/
            uint32_t crc5_err_int_clr : 1;  /*Set this bit to clear the USB_SERIAL_JTAG_CRC5_ERR_INT interrupt.*/
            uint32_t crc16_err_int_clr : 1; /*Set this bit to clear the USB_SERIAL_JTAG_CRC16_ERR_INT interrupt.*/
            uint32_t stuff_err_int_clr : 1; /*Set this bit to clear the USB_SERIAL_JTAG_STUFF_ERR_INT interrupt.*/
            uint32_t in_token_rec_in_ep1_int_clr
                : 1; /*Set this bit to clear the USB_SERIAL_JTAG_IN_TOKEN_IN_EP1_INT interrupt.*/
            uint32_t usb_bus_reset_int_clr
                : 1; /*Set this bit to clear the USB_SERIAL_JTAG_USB_BUS_RESET_INT interrupt.*/
            uint32_t out_ep1_zero_payload_int_clr
                : 1; /*Set this bit to clear the USB_SERIAL_JTAG_OUT_EP1_ZERO_PAYLOAD_INT interrupt.*/
            uint32_t out_ep2_zero_payload_int_clr
                : 1;                  /*Set this bit to clear the USB_SERIAL_JTAG_OUT_EP2_ZERO_PAYLOAD_INT interrupt.*/
            uint32_t reserved12 : 20; /*reserved*/
        };
        uint32_t val;
    } int_clr;
    union {
        struct {
            uint32_t phy_sel : 1;             /*Select internal/external PHY. 1’b0: internal PHY, 1’b1: external PHY*/
            uint32_t exchg_pins_override : 1; /*Enable software control USB D+ D- exchange*/
            uint32_t exchg_pins : 1;          /*USB D+ D- exchange*/
            uint32_t vrefh : 2;               /*Control single-end input high threshold. 1.76V to 2V, step 80mV */
            uint32_t vrefl : 2;               /*Control single-end input low threshold. 0.8V to 1.04V, step 80mV*/
            uint32_t vref_override : 1;       /*Enable software control input  threshold*/
            uint32_t pad_pull_override : 1;   /*Enable software control USB D+ D- pullup pulldown*/
            uint32_t dp_pullup : 1;           /*Control USB D+ pull up.*/
            uint32_t dp_pulldown : 1;         /*Control USB D+ pull down.*/
            uint32_t dm_pullup : 1;           /*Control USB D- pull up.*/
            uint32_t dm_pulldown : 1;         /*Control USB D- pull down.*/
            uint32_t pullup_value : 1;        /*Control pull up value.*/
            uint32_t usb_pad_enable : 1;      /*Enable USB pad function.*/
            uint32_t reserved15 : 17;
        };
        uint32_t val;
    } conf0;
    union {
        struct {
            uint32_t test_enable : 1; /*Enable test of the USB pad*/
            uint32_t test_usb_oe : 1; /*USB pad oen in test*/
            uint32_t test_tx_dp : 1;  /*USB D+ tx value in test*/
            uint32_t test_tx_dm : 1;  /*USB D- tx value in test*/
            uint32_t reserved4 : 28;
        };
        uint32_t val;
    } test;
    union {
        struct {
            uint32_t in_fifo_cnt : 2;    /*JTAG in fifo counter.*/
            uint32_t in_fifo_empty : 1;  /*1: JTAG in fifo is empty.*/
            uint32_t in_fifo_full : 1;   /*1: JTAG in fifo is full.*/
            uint32_t out_fifo_cnt : 2;   /*JTAT out fifo counter.*/
            uint32_t out_fifo_empty : 1; /*1: JTAG out fifo is empty.*/
            uint32_t out_fifo_full : 1;  /*1: JTAG out fifo is full.*/
            uint32_t in_fifo_reset : 1;  /*Write 1 to reset JTAG in fifo.*/
            uint32_t out_fifo_reset : 1; /*Write 1 to reset JTAG out fifo.*/
            uint32_t reserved10 : 22;
        };
        uint32_t val;
    } jfifo_st;
    union {
        struct {
            uint32_t sof_frame_index : 11; /*Frame index of received SOF frame.*/
            uint32_t reserved11 : 21;
        };
        uint32_t val;
    } fram_num;
    union {
        struct {
            uint32_t in_ep0_state : 2;   /*State of IN Endpoint 0.*/
            uint32_t in_ep0_wr_addr : 7; /*Write data address of IN endpoint 0.*/
            uint32_t in_ep0_rd_addr : 7; /*Read data address of IN endpoint 0.*/
            uint32_t reserved16 : 16;    /*reserved*/
        };
        uint32_t val;
    } in_ep0_st;
    union {
        struct {
            uint32_t in_ep1_state : 2;   /*State of IN Endpoint 1.*/
            uint32_t in_ep1_wr_addr : 7; /*Write data address of IN endpoint 1.*/
            uint32_t in_ep1_rd_addr : 7; /*Read data address of IN endpoint 1.*/
            uint32_t reserved16 : 16;    /*reserved*/
        };
        uint32_t val;
    } in_ep1_st;
    union {
        struct {
            uint32_t in_ep2_state : 2;   /*State of IN Endpoint 2.*/
            uint32_t in_ep2_wr_addr : 7; /*Write data address of IN endpoint 2.*/
            uint32_t in_ep2_rd_addr : 7; /*Read data address of IN endpoint 2.*/
            uint32_t reserved16 : 16;    /*reserved*/
        };
        uint32_t val;
    } in_ep2_st;
    union {
        struct {
            uint32_t in_ep3_state : 2;   /*State of IN Endpoint 3.*/
            uint32_t in_ep3_wr_addr : 7; /*Write data address of IN endpoint 3.*/
            uint32_t in_ep3_rd_addr : 7; /*Read data address of IN endpoint 3.*/
            uint32_t reserved16 : 16;    /*reserved*/
        };
        uint32_t val;
    } in_ep3_st;
    union {
        struct {
            uint32_t out_ep0_state : 2; /*State of OUT Endpoint 0.*/
            uint32_t out_ep0_wr_addr
                : 7; /*Write data address of OUT endpoint 0. When USB_SERIAL_JTAG_SERIAL_OUT_RECV_PKT_INT is detected.
                        there are USB_SERIAL_JTAG_OUT_EP0_WR_ADDR-2 bytes data in OUT EP0. */
            uint32_t out_ep0_rd_addr : 7; /*Read data address of OUT endpoint 0.*/
            uint32_t reserved16 : 16;     /*reserved*/
        };
        uint32_t val;
    } out_ep0_st;
    union {
        struct {
            uint32_t out_ep1_state : 2; /*State of OUT Endpoint 1.*/
            uint32_t out_ep1_wr_addr
                : 7; /*Write data address of OUT endpoint 1. When USB_SERIAL_JTAG_SERIAL_OUT_RECV_PKT_INT is detected.
                        there are USB_SERIAL_JTAG_OUT_EP1_WR_ADDR-2 bytes data in OUT EP1.*/
            uint32_t out_ep1_rd_addr : 7;      /*Read data address of OUT endpoint 1.*/
            uint32_t out_ep1_rec_data_cnt : 7; /*Data count in OUT endpoint 1 when one packet is received.*/
            uint32_t reserved23 : 9;           /*reserved*/
        };
        uint32_t val;
    } out_ep1_st;
    union {
        struct {
            uint32_t out_ep2_state : 2; /*State of OUT Endpoint 2.*/
            uint32_t out_ep2_wr_addr
                : 7; /*Write data address of OUT endpoint 2. When USB_SERIAL_JTAG_SERIAL_OUT_RECV_PKT_INT is detected.
                        there are USB_SERIAL_JTAG_OUT_EP2_WR_ADDR-2 bytes data in OUT EP2.*/
            uint32_t out_ep2_rd_addr : 7; /*Read data address of OUT endpoint 2.*/
            uint32_t reserved16 : 16;     /*reserved*/
        };
        uint32_t val;
    } out_ep2_st;
    union {
        struct {
            uint32_t clk_en
                : 1; /*1'h1: Force clock on for register. 1'h0: Support clock only when application writes registers.*/
            uint32_t reserved1 : 31;
        };
        uint32_t val;
    } misc_conf;
    union {
        struct {
            uint32_t usb_mem_pd : 1;     /*1: power down usb memory.*/
            uint32_t usb_mem_clk_en : 1; /*1: Force clock on for usb memory.*/
            uint32_t reserved2 : 30;
        };
        uint32_t val;
    } mem_conf;
    uint32_t reserved_4c;
    uint32_t reserved_50;
    uint32_t reserved_54;
    uint32_t reserved_58;
    uint32_t reserved_5c;
    uint32_t reserved_60;
    uint32_t reserved_64;
    uint32_t reserved_68;
    uint32_t reserved_6c;
    uint32_t reserved_70;
    uint32_t reserved_74;
    uint32_t reserved_78;
    uint32_t reserved_7c;
    uint32_t date;
} usb_serial_jtag_dev_t;
extern usb_serial_jtag_dev_t USB_SERIAL_JTAG;

// note(zzy): Functions below are based on ESP-IDF HAL layer:
// https://github.com/espressif/esp-idf/blob/release/v6.0/components/hal/esp32s31/include/hal/usb_serial_jtag_ll.h

/**
 * @brief  Flushes the TX buffer, that is, make it available for the
 *         host to pick up.
 *
 * @note  When fifo is full (with 64 byte), HW will flush the buffer automatically,
 *        if this function is called directly after, this effectively turns into a
 *        no-op. Because a 64-byte packet will be interpreted as a not-complete USB
 *        transaction, you need to transfer either more data or a zero-length packet
 *        for the data to actually end up at the program listening to the CDC-ACM
 *        serial port. To send a zero-length packet, call
 *        usb_serial_jtag_ll_txfifo_flush() again when
 *        usb_serial_jtag_ll_txfifo_writable() returns true.
 *
 * @return na
 */
static inline void usb_serial_jtag_ll_txfifo_flush(void) { USB_SERIAL_JTAG.ep1_conf.wr_done = 1; }

/**
 * @brief  Returns 1 if the USB_SERIAL_JTAG txfifo has room.
 *
 * @return 0 if no data available, 1 if data available
 */
static inline int usb_serial_jtag_ll_txfifo_writable(void) { return USB_SERIAL_JTAG.ep1_conf.serial_in_ep_data_free; }

/**
 * @brief  Write byte to the USB_SERIAL_JTAG txfifo. Only writes bytes as long / if there
 *         is room in the buffer.
 *
 * @param  buf The data buffer.
 * @param  wr_len The data length needs to be written.
 *
 * @return Amount of bytes actually written. May be less than wr_len.
 */
static inline int usb_serial_jtag_ll_write_txfifo(const uint8_t *buf, uint32_t wr_len) {
    int i;
    for (i = 0; i < (int)wr_len; i++) {
        if (!USB_SERIAL_JTAG.ep1_conf.serial_in_ep_data_free)
            break;
        USB_SERIAL_JTAG.ep1.rdwr_byte = buf[i];
    }
    return i;
}

// ============================================================================
// Boot-time HP watchdog shutdown
// ============================================================================
// The ROM bootloader arms the RWDT (RTC watchdog) in flashboot mode with an
// ~8 s timeout and arms MWDT0 flashboot protection as well. Bare-metal images
// boot straight from the ROM with no second-stage bootloader, so nothing ever
// reconfigures them and any task that legitimately runs longer than ~8 s gets
// reset mid-run. Mirror what the ESP-IDF second-stage bootloader does in
// bootloader_config_wdt(): unlock with the WDT key, clear the enable and
// flashboot bits, feed, and re-lock.
//
// Register addresses and bit positions follow ESP-IDF:
//   components/soc/<chip>/register/soc/{rtc_cntl,timer_group,rtc_wdt}_reg.h
//   components/esp_hal_wdt/<chip>/include/hal/{rwdt,mwdt}_ll.h
// The constructor runs from crt0's __libc_init_array, before main and before
// the Go runtime starts scheduling, which is the earliest hook the device C
// file can install.

#define ESP_WDT_WKEY 0x50D83AA1u

#define ESP_WDT_EN (1u << 31)
#define ESP_WDT_CONF_UPDATE (1u << 22)
#define ESP_RWDT_FLASHBOOT_EN (1u << 12)
#define ESP_MWDT_FLASHBOOT_EN (1u << 14)

// RWDT is a dedicated LP block; MWDT0 in timer group 0.
#define ESP_RWDT_CONFIG0_REG (0x20801000u + 0x00)
#define ESP_RWDT_FEED_REG (0x20801000u + 0x14)
#define ESP_RWDT_WPROTECT_REG (0x20801000u + 0x18)
#define ESP_MWDT_CONFIG0_REG (0x20580000u + 0x48)
#define ESP_MWDT_FEED_REG (0x20580000u + 0x60)
#define ESP_MWDT_WPROTECT_REG (0x20580000u + 0x64)


// UART0 fallback: boards whose only host link is the UART bridge wired to
// UART0 never see a USB-Serial/JTAG packet. The ROM has already programmed
// UART0 (115200 8N1) for its boot banner, so a fallback byte only needs the
// TX FIFO: STATUS bits 16..23 carry TXFIFO_CNT against the 128-byte depth
// (SOC_UART_FIFO_LEN, soc_caps.h:511; register/soc/uart_reg.h).
#define ESP_UART0_BASE 0x2038A000u
#define ESP_UART0_FIFO_REG (ESP_UART0_BASE + 0x00)
#define ESP_UART0_STATUS_REG (ESP_UART0_BASE + 0x1C)
#define ESP_UART0_TXFIFO_FULL 0x7Cu

static void esp_disable_hp_wdt(void) {
  volatile uint32_t *rwdt_config0 = (volatile uint32_t *)ESP_RWDT_CONFIG0_REG;
  volatile uint32_t *rwdt_feed = (volatile uint32_t *)ESP_RWDT_FEED_REG;
  volatile uint32_t *rwdt_wprotect = (volatile uint32_t *)ESP_RWDT_WPROTECT_REG;
  volatile uint32_t *mwdt_config0 = (volatile uint32_t *)ESP_MWDT_CONFIG0_REG;
  volatile uint32_t *mwdt_feed = (volatile uint32_t *)ESP_MWDT_FEED_REG;
  volatile uint32_t *mwdt_wprotect = (volatile uint32_t *)ESP_MWDT_WPROTECT_REG;

  // RWDT (RTC watchdog): disarm and drop flashboot mode.
  *rwdt_wprotect = ESP_WDT_WKEY;
  *rwdt_config0 &= ~(ESP_WDT_EN | ESP_RWDT_FLASHBOOT_EN);
  *rwdt_feed = 1;
  *rwdt_wprotect = 0;

  // MWDT0: disarm and drop flashboot mode. The config registers latch
  // asynchronously on this silicon, so request an update explicitly.
  *mwdt_wprotect = ESP_WDT_WKEY;
  *mwdt_config0 = (*mwdt_config0 & ~(ESP_WDT_EN | ESP_MWDT_FLASHBOOT_EN)) |
                  ESP_WDT_CONF_UPDATE;
  *mwdt_feed = 1;
  *mwdt_wprotect = 0;
}

// ============================================================================
// System Call Implementation for Bare-Metal ESP32-S31
// ============================================================================
// note(zzy): _write() implementation is inspired by ESP-IDF VFS layer:
// https://github.com/espressif/esp-idf/blob/release/v6.0/components/esp_driver_usb_serial_jtag/src/usb_serial_jtag_vfs.c

#include <errno.h>
#include <sys/types.h>

// The EP1 TX FIFO holds one 64-byte packet. A full 64-byte packet is treated
// as an incomplete USB transaction by CDC-ACM hosts (it only completes when a
// further packet or a zero-length packet follows), so chunks are capped at 63
// bytes and every chunk ends with an explicit wr_done flush.
#define USB_SJ_CHUNK_MAX 63

// After wr_done, the writable flag only returns once the host has picked the
// packet up, which takes at most a few USB frames (~1 ms each). A missing host
// (no terminal attached) never returns the flag, so every wait is bounded and
// degrades to dropped output instead of hanging the program.
#define USB_SJ_FLUSH_SPIN 500000

/* Byte-at-a-time UART0 output, used once USB-Serial/JTAG has proven hostless.
 * The FIFO drains at the programmed baud, so the wait below is what paces the
 * caller; it never spins forever because every ROM banner has already enabled
 * and clocked the port. */
static void esp_uart0_push(const uint8_t *buf, size_t len) {
    volatile uint32_t *fifo = (volatile uint32_t *)ESP_UART0_FIFO_REG;
    volatile uint32_t *status = (volatile uint32_t *)ESP_UART0_STATUS_REG;
    for (size_t i = 0; i < len; i++) {
        while (((*status >> 16) & 0xFFu) >= ESP_UART0_TXFIFO_FULL) {
        }
        *fifo = buf[i];
    }
}

/**
 * @brief Push buf into the TX FIFO, handing full packets to the host as needed.
 */
static void usb_serial_jtag_push(const uint8_t *buf, size_t len) {
    // Once a timeout proves that nothing drains the FIFO, stop paying the full
    // spin for every later chunk - but keep re-probing every 64th one. A host
    // that attaches late must still get output: opening the port resets the
    // chip, so the enumeration window itself produces no reader, and a
    // permanent "no host" latch would silence every line printed afterwards.
    static unsigned int lost_chunks;
    static int uart0_pending; /* one timeout seen; a second consecutive one latches */
    static int on_uart0;
    if (on_uart0) {
        esp_uart0_push(buf, len);
        return;
    }
    if (lost_chunks != 0 && (lost_chunks & 63u) != 0) {
        lost_chunks++;
        return;
    }
    size_t off = 0;
    while (off < len) {
        off += usb_serial_jtag_ll_write_txfifo(buf + off, len - off);
        if (off < len) {
            usb_serial_jtag_ll_txfifo_flush();
            int spin = USB_SJ_FLUSH_SPIN;
            while (!usb_serial_jtag_ll_txfifo_writable() && spin-- > 0) {
                // Busy wait until the host drains the packet
            }
            if (spin <= 0) {
                // No USB host is draining this packet. One timeout proves
                // nothing yet: on a native USB-Serial/JTAG board the first
                // writes race the host's enumeration after the port-open
                // reset, so a lone early timeout must not abandon the port.
                // Only a second consecutive timeout (no successful push in
                // between) latches the console to the ROM-programmed UART0 -
                // the shape a UART-bridge board shows from the first byte.
                if (uart0_pending) {
                    on_uart0 = 1;
                    esp_uart0_push(buf + off, len - off);
                    lost_chunks = 0;
                    uart0_pending = 0;
                    return;
                }
                uart0_pending = 1;
                lost_chunks = 0;
                return;
            }
            uart0_pending = 0;
            lost_chunks = 0;
        }
    }
}

/**
 * @brief System call: write to file descriptor
 *
 * For bare-metal ESP32-S31, only stdout (1) and stderr (2) are supported
 * via USB Serial JTAG. Other file descriptors return error.
 *
 * Output is batched into stack chunks of up to 63 bytes instead of writing
 * byte by byte: each chunk needs one wr_done handshake with the host, so
 * batching removes most of that per-byte overhead. Chunks flush on newline
 * for interactive output, and the final partial chunk is flushed before
 * returning.
 *
 * @param fd File descriptor (only 1 and 2 supported)
 * @param buf Data buffer to write
 * @param count Number of bytes to write
 * @return Number of bytes written, or -1 on error
 */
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
        size_t need = (c == '\n') ? 2 : 1; // LF expands to CRLF

        if (n + need > sizeof(chunk)) {
            usb_serial_jtag_push(chunk, n);
            usb_serial_jtag_ll_txfifo_flush();
            n = 0;
        }
        if (c == '\n') {
            chunk[n++] = '\r';
        }
        chunk[n++] = c;

        if (c == '\n') {
            usb_serial_jtag_push(chunk, n);
            usb_serial_jtag_ll_txfifo_flush();
            n = 0;
        }
    }

    if (n > 0) {
        usb_serial_jtag_push(chunk, n);
        usb_serial_jtag_ll_txfifo_flush();
    }

    return (ssize_t)count;
}

// ============================================================================
// Final termination on ESP32-S31
// ============================================================================
// crt0 calls newlib's exit when main returns. Keep its cleanup, but provide
// the final _exit here: the libsemihost fallback executes ebreak, which is
// not a valid way to terminate on a board without a debugger.
__attribute__((noreturn)) static void esp_baremetal_halt(void) {
    esp_disable_hp_wdt();
    __asm__ volatile("fence iorw, iorw" ::: "memory");
    for (;;) {
        __asm__ volatile("wfi");
    }
}

__attribute__((noreturn)) void _exit(int status) {
    (void)status;
    // Give the host a bounded window to drain the final USB packet before
    // parking, even if nothing is attached to the console.
    for (uint32_t i = 0; i < 1500000u && !usb_serial_jtag_ll_txfifo_writable(); i++) {
    }
    esp_baremetal_halt();
}

// ============================================================================
// Cycle counter health probe
// ============================================================================
// csrr cycle feeds the runtime monotonic clock, time.Sleep deadlines and GC
// pacing. These cores do not implement mcountinhibit: IDF reads the counter
// directly (riscv/rv_utils.h) and only the H4 sleep code touches 0x320, so
// *writing* that CSR traps as an illegal instruction here - measured on an
// ESP32-C3 board (mtval carried the csrr encoding). A board that reports a
// frozen counter therefore needs a different time base, not a CSR poke; this
// probe only says so out loud instead of letting time.Sleep spin forever.
static void esp_probe_cycle_count(void) {
  uint32_t t0, t1;
  __asm__ volatile("csrr %0, cycle" : "=r"(t0));
  for (volatile int i = 0; i < 64; i++) {
  }
  __asm__ volatile("csrr %0, cycle" : "=r"(t1));
  if (t1 == t0) {
    static const char msg[] =
        "[c] warning: cycle counter is frozen; time.Sleep cannot advance\n";
    _write(2, msg, sizeof msg - 1);
  }
}

// ============================================================================
// APM / PMS access-path unlock
// ============================================================================
// The ROM enters only the HP CPU in TEE mode; every other bus master (AXI
// GDMA, the WiFi/BT modem block, LP core) boots in REE, and the APM
// access-path filters deny REE masters by default. The modem master issues
// the RX/TX DMA transfers, so with the filters left armed the radio engines
// can never fetch descriptors or buffer memory even though the CPU-side
// bring-up (calibration, register I/O) works fine.
//
// A second-stage bootloader would run bootloader_init_mem() (IDF
// bootloader_mem.c), which disables the three APM control filters and opens
// the peripheral PMS control registers for all security modes; esp-hal does
// the same in its pre_init(). Bare-metal boots straight from ROM, so neither
// ever runs - do the identical sequence here.
//
// Addresses follow IDF soc headers (soc/reg_base.h + *_apm_reg.h):
//   HP_APM      0x20504400, FUNC_CTRL at +0xc4
//   HP_MEM_APM  0x20504800, FUNC_CTRL at +0xc4
//   LP_APM      0x20706c00, FUNC_CTRL at +0xbc
//   LP_PERI_PMS 0x20706000, ctrl regs 0x00..0x70
//   HP_PERI0_PMS 0x20505000, ctrl regs 0x00..0x78
//   HP_PERI1_PMS 0x2058a000, ctrl regs 0x00..0x98

#define ESP_APM_FUNC_CTRL_WRITE(base, off) (*(volatile uint32_t *)((base) + (off)) = 0)
#define ESP_APM_PMS_OPEN(base, last)                                    \
    do {                                                                \
        for (uint32_t off = 0; off <= (last); off += 4)                 \
            *(volatile uint32_t *)((base) + off) = 0xff;                \
    } while (0)

static void esp_open_apm_pms(void) {
  ESP_APM_FUNC_CTRL_WRITE(0x20504400u, 0xc4); // HP_APM
  ESP_APM_FUNC_CTRL_WRITE(0x20504800u, 0xc4); // HP_MEM_APM
  ESP_APM_FUNC_CTRL_WRITE(0x20706c00u, 0xbc); // LP_APM
  ESP_APM_PMS_OPEN(0x20706000u, 0x70);        // LP_PERI_PMS
  ESP_APM_PMS_OPEN(0x20505000u, 0x78);        // HP_PERI0_PMS
  ESP_APM_PMS_OPEN(0x2058a000u, 0x98);        // HP_PERI1_PMS
}

// ============================================================================
// CPU clock: run the boot at 320 MHz
// ============================================================================
// The second-stage bootloader leaves HP_SYS_CLKRST on CPLL 320 MHz divided
// by 4 (cpu_freq_ctrl0 = 3), i.e. 80 MHz. Re-clock the core to CPLL/1 =
// 320 MHz with the dividers IDF's rtc_clk_cpu_freq_to_cpll_mhz(320) writes
// (esp_hw_support/port/esp32s31/rtc_clk.c):
//
//            CPU_CLK   MEM_CLK   SYS_CLK   APB_CLK
//   80 MHz:    80        80        80        40
//  160 MHz:   160       160        80        40
//  320 MHz:   320       160     320/3      320/6
//
// The CPLL constraint holds: MEM <= 160, SYS <= 320/3, APB <= 320/6.
// Every peripheral in pkg/esp picks a fixed clock source (XTAL 40 MHz, the
// 80 MHz REF tick or BBPLL) rather than SYS/APB, so the SYS/APB change
// does not disturb them.
//
// Registers: HP_SYS_CLKRST (0x20587000) per hp_sys_clkrst_reg.h:
//   0x00 soc_clk_sel (1 = CPLL)
//   0x04 cpu_freq_ctrl0: div_num[7:0] (divider-1), num[10:8], den[13:11]
//   0x08 mem_freq_ctrl0: div_num[0]
//   0x0c sys_freq_ctrl0: div_num[7:0], num[10:8], den[13:11]
//   0x10 apb_freq_ctrl0: div_num[7:0], num[10:8], den[13:11]
//   0x14 root_clk_ctrl0: soc_clk_update[0] - write 1, reads back 0 when
//        the new dividers are latched (clk_ll_bus_update).
// ets_update_cpu_frequency (ROM 0x2f800044, esp32s31.rom.ld) keeps the ROM
// ticks-per-us variable behind ets_delay_us in step with the core.
#define ESP_S31_HP_SYS_CLKRST 0x20587000u
#define ESP_S31_ROM_ETS_UPDATE_CPU_FREQ 0x2f800044u

static void esp_s31_boot_cpu_320mhz(void) {
    volatile uint32_t *base = (volatile uint32_t *)ESP_S31_HP_SYS_CLKRST;
    if ((base[0] & 3u) != 1u) /* soc_clk_sel: only touch a CPLL-sourced core */
        return;
    if ((base[1] & 0xffu) != 3u) /* cpu div_num 3 = divider 4 (80 MHz) */
        return;
    base[1] = (base[1] & ~0x3fffu) | 0u; /* CPU divider 1 -> 320 MHz */
    base[2] = (base[2] & ~1u) | 1u;      /* MEM divider 2 -> 160 MHz */
    base[3] = (base[3] & ~0x3fffu) | 2u; /* SYS divider 3 -> 106.67 MHz */
    base[4] = (base[4] & ~0x3fffu) | 1u; /* APB divider 2 -> 53.33 MHz */
    base[5] = 1u;                        /* soc_clk_update */
    for (uint32_t i = 0; i < 100000u && (base[5] & 1u); i++) {
    }
    ((void (*)(uint32_t))ESP_S31_ROM_ETS_UPDATE_CPU_FREQ)(320u);
}

// Boot hook: disarm the ROM-armed watchdogs.
// crt0 runs .init_array constructors before main, so this happens before
// any Go code - the earliest hook the device C file can install.
__attribute__((constructor)) static void esp_boot_early(void) {
    esp_s31_boot_cpu_320mhz();
    esp_open_apm_pms();
    esp_probe_cycle_count();
    esp_disable_hp_wdt();
}

#ifdef __cplusplus
}
#endif

#endif /*_SOC_USB_SERIAL_JTAG_STRUCT_H_ */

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
    esp_baremetal_halt();
}

static uint32_t esp_s31_board_cycle(void) {
    uint32_t v;
    __asm__ volatile("csrr %0, cycle" : "=r"(v));
    return v;
}

/* The S31 runtime clock is the CPU cycle CSR; pm frequency switches change
 * its rate. Accumulate elapsed nanoseconds in C, flushing the previous
 * segment before a rate change so the monotonic clock stays continuous. The
 * Go runtime adds the post-light-sleep offset on top of this reading. */
static uint32_t s31_ticks_per_us = 320u;
static uint32_t s31_clock_last;
static uint32_t s31_clock_rem;
static uint64_t s31_clock_ns;
static int s31_clock_started;

/* Mask local interrupts while the clock state is updated. The helpers are
 * core-0 only: core-1 jobs must not call time.Now/clock helpers (the S31
 * scheduler contract already keeps core 1 out of Go runtime code). */
static uint32_t s31_clock_lock(void) {
    uint32_t prev;
    __asm__ volatile("csrrci %0, mstatus, 8" : "=r"(prev) :: "memory");
    return prev & 8u;
}

static void s31_clock_unlock(uint32_t prev) {
    if (prev & 8u) {
        __asm__ volatile("csrsi mstatus, 8" ::: "memory");
    }
}

static void s31_clock_advance_locked(void) {
    uint32_t now = esp_s31_board_cycle();
    uint32_t rate = s31_ticks_per_us ? s31_ticks_per_us : 320u;
    if (!s31_clock_started) {
        s31_clock_started = 1;
        s31_clock_last = now;
        s31_clock_ns = (uint64_t)now * 1000u / rate;
        return;
    }
    uint32_t delta = now - s31_clock_last;
    s31_clock_last = now;
    uint64_t num = (uint64_t)s31_clock_rem + (uint64_t)delta * 1000u;
    s31_clock_ns += num / rate;
    s31_clock_rem = (uint32_t)(num % rate);
}

void llgoS31SetTicksPerUs(unsigned int mhz) {
    if (mhz == 0) {
        return;
    }
    uint32_t state = s31_clock_lock();
    if (s31_clock_started) {
        s31_clock_advance_locked();
    }
    s31_ticks_per_us = mhz;
    s31_clock_unlock(state);
}

int64_t llgo_baremetal_nanotime(void) {
    uint32_t state = s31_clock_lock();
    s31_clock_advance_locked();
    int64_t ns = (int64_t)s31_clock_ns;
    s31_clock_unlock(state);
    return ns;
}

void llgo_baremetal_sleep_ns(int64_t ns) {
    if (ns <= 0) {
        return;
    }
    uint32_t rate = s31_ticks_per_us ? s31_ticks_per_us : 320u;
    uint32_t start = esp_s31_board_cycle();
    /* rate is ticks per microsecond; ns is nanoseconds. */
    uint64_t ticks = ((uint64_t)ns * rate + 999u) / 1000u;
    if (ticks == 0 || ticks > 0xffffffffu) {
        return;
    }
    for (uint32_t guard = 0; guard < (1u << 22); guard++) {
        if ((uint32_t)(esp_s31_board_cycle() - start) >= (uint32_t)ticks) {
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

/* mmio.Cycles uses the S31 cycle CSR at the current CPU clock rate. */
unsigned int llgoTimeTicksPerUs(void) {
    return s31_ticks_per_us;
}
