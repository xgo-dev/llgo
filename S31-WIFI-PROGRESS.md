# ESP32-S31 裸机 WiFi 状态

更新：2026-12-13　分支：`esp32s31-baremetal`（PR #3202）

## 当前状态：WiFi STA 全绿

真机（`ssh mba`，`/dev/cu.usbmodem11401`）连续多轮复测稳定：

```
W3 PASS count= 10
connected with w, aid=..., channel 1, BW20
W4 PASS IP= 192.168.1.182
STDNET DNS/TCP/UDP/LISTEN PASS
NETIF stats: err=0 drop=0/0
=== ALL DONE (STDNET W1-W5 PASS) ===
```

WiFi 密码只进 gitignored 的 `creds_local.go`，不入库。

## 两个关键修复

1. **APM/PMS 访问控制解锁**（`targets/device/esp/esp32s31.c` 的 `esp_open_apm_pms()`）：
   S31 ROM 只让 HP CPU 以 TEE 进来，其余总线 master（AXI GDMA / modem）默认 REE 被 APM
   filter 拦截，modem 的 RX/TX DMA 永远取不到描述符。无二阶段 bootloader 的裸机没有
   `bootloader_init_mem()` 等价步骤，需在 boot constructor 自行执行：三个 APM
   FUNC_CTRL 清零 + 三段 PMS 控制寄存器逐字写 0xFF。这是「扫描 0 AP / 零 RX 中断 /
   上一代 TX 空口零辐射 / esp-emu 全绿」的唯一根因。
2. **lwIP 数据面接线**（`pkg/esp/internal/radio/wifi_esp32s31.go`）：
   STAConnected 事件补 `cNetifSetConnected(1)`（否则 netif bring-up 的 abort 条件恒真，
   DHCP 永不启动）；`Start()` 尾部补 settle + `cNetifSetTxEnabled(1)`（否则 DHCP
   DISCOVER 被 `espradio_netif_tx` 的门静默丢弃）。

## S31 BT 残余问题

`bt.Init()` 在真机：控制器初始化已过（Gemini 的 BBPLL/ICG/PHY 修复生效，MAC 已是真实
efuse 值），但 host 栈初始化中 `NVS not initialized` → `BT_OSI config_save err 0x2` →
`out of memory` 退出。两个方向：初始化前接 NVS（`pkg/esp/nvs` 已有裸机实现）；排查
OOM 来源（Go GC 堆窗口 vs BT arena vs blob malloc）。

## 构建/烧录

```
LLVM_CONFIG=/opt/homebrew/opt/llvm/bin/llvm-config LLGO_ROOT=$PWD \
  <llgo> build -target esp32s31-flash -goroutine-stack-size 6144 -obin -o /tmp/s31wifi .
esptool --chip esp32s31 -p <PORT> --baud 921600 --after hard-reset write-flash 0x10000 /tmp/s31wifi.bin
```

WiFi blob（libnet80211/libpp/libcore/libespnow）由 `extract-idf-v611.sh` 从 IDF v6.1.1
提取，`MANIFEST.sha256` 已含全部 11 个闭源库；`_lib/` 为 gitignored 生成物。
