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

## S31 BT 进展（2026-12-14）

`bt.Init()`/`ble.Init()` 已真机通过（B1/B2 PASS）——三个修复叠加：
1. runtime：goroutine 退出不再泄漏 fiber 栈（调度循环回收死 G 的栈，此前每个
   goroutine 退出漏 6-8KB，radio 栈的短命 fiber 几秒内耗尽任何窗口）
2. runtime：esp32s31-flash 增加 144KB fiber 栈池（C3 同款机制），栈不再挤占 GC 堆
3. bluedroid：bt_osi_mem_* 改走 GC 不可见的 OSAL arena

残余：B3（SPPListen）需要 ~10KB 连续 GC 堆块，512KB SRAM 配平后仍差一步——
碎片化+无压缩是本质限制。**正解 = PSRAM 堆段**（16MB，tinygogc 分段堆），专项
agent 进行中（PSRAM-HEAP-REPORT.md）。NVS 未初始化的 config_save 警告已被
weak stub 优雅处理（内存态 config），功能无碍；接真实 NVS 见 backlog。

## 串口调试姿势（S31 USJ 控制台）

复位后 CDC 枚举需几百 ms：**必须先打开串口再复位**（DTR/RTS 翻转），否则错过
全部输出得到 0 字节。已验证序列：pyserial 打开 → dtr/rts 高 → 50ms → dtr 低 →
50ms → rts 低 → 50ms → dtr 高 → 50ms → dtr 低 → 循环读。

## 构建/烧录

```
LLVM_CONFIG=/opt/homebrew/opt/llvm/bin/llvm-config LLGO_ROOT=$PWD \
  <llgo> build -target esp32s31-flash -goroutine-stack-size 6144 -obin -o /tmp/s31wifi .
esptool --chip esp32s31 -p <PORT> --baud 921600 --after hard-reset write-flash 0x10000 /tmp/s31wifi.bin
```

WiFi blob（libnet80211/libpp/libcore/libespnow）由 `extract-idf-v611.sh` 从 IDF v6.1.1
提取，`MANIFEST.sha256` 已含全部 11 个闭源库；`_lib/` 为 gitignored 生成物。
