# idfparts 提取清单（C3 轮钉死版本）

- 来源: 本机 ESP-IDF checkout ~/esp/esp-idf, commit ad20ded62a2 (master, v6.3-dev)——
  与 S31 轮 idfparts 同一 pinned commit；OSI 函数表 v0x9 (ESP_WIFI_OS_ADAPTER_VERSION=0x9,
  MAGIC=0xDEADBEAF) 与 C3 blob 配对（components/esp_wifi/esp32c3/esp_adapter.c）。
- 提取脚本: `../pull-parts.sh`（IDF_PATH 指向该 checkout 即可逐字节复现 lib/ 与 rom/；
  bootloader/partition-table/sdkconfig 来自对 examples/wifi/scan 的 esp32c3 控制构建,
  通过 C3_BOOTLOADER / C3_PARTTABLE / SDKCONFIG_H 刷新）。
- lib/（9 个 blob .a, gitignored, sha256 见下）: esp_wifi/lib/esp32c3 的 7 个 +
  esp_phy/lib/esp32c3/libphy.a + esp_coex/lib/esp32c3/libcoexist.a。
  C3 blob 本身就是 ilp32 soft-float（C3 无 FPU, readelf e_flags=0x1 RVC only）,
  normalize-blobs.sh 只做段改名（.dram1/.wifi*iram/.coexiram/.rodata_wlog → .data/.text/.rodata）,
  不做 float-ABI 补丁（对照 S31 轮的差异点）。
- rom/（10 个 ld, gitignored）: esp32c3.rom.{ld,api,libgcc,version,eco3,eco7}.ld 六个入链;
  esp32c3.rom.{libc,newlib,newlib-nano,newlib-time}.ld 四个**提取但不入链**——它们的
  `sym = 0x4000xxxx;` 普通赋值会把 blob 的 libc 引用（memcpy/printf/sbrk 族）强制劫持到
  半初始化的 ROM newlib（syscall_table_ptr 桩表从未按 C3 桩约定安装）, 调用沿 NULL 槽
  跳 0 → 总线错误。本镜像的 libc 引用全部由 llgo 的 newlib-esp32 真实实现满足;
  blob 的 hexstr2bin 引用由 targets/device/esp/esp32c3-flash.c 提供（C3 ROM 无此函数,
  vendor 构建里来自 wpa_supplicant 源码）。
- include/ 与 include-all/（tracked）: 与 S31 轮同一 IDF commit 的 chip-generic 头树 +
  手写 shim（esp_wifi/esp_event/esp_err/esp_netif 壳）, include-all 为扁平实体化目录
  （OSAL_CFLAGS 的单一 -I）。sdkconfig.h 为 esp32c3 scan 例程默认值
  （CONFIG_ESP_COEX_ENABLED=y——C3 blob 无条件引用 coex 符号, 与 S31 坑7 同款处理）。
- bootloader @0x0 / partition-table @0x8000 / app @0x10000（C3 布局, 与 S31 的 0x2000 起步不同）。

## sha256
08b7a579211f9682f9cd75159d5e4c06f2adfebaa9479d1d3bb031e634013c2c  lib/libcoexist.a
f3a2a766b62051c369e1568f0c378fce19e57fe434097b0d95709da362d6c0ea  lib/libcore.a
ea1d20d1c7392121fdc5889cecfce4e2e5fb2260bdd3f2bf33b892fdda887f1b  lib/libespnow.a
2e02e24907869b8d45905668caafe391a8b463fa700fe5569d212647296794da  lib/libmesh.a
63e893f990153b48f970c0123fcbd8b31e5e5f87c946ab064a98bc061d0055db  lib/libnet80211.a
65d3591af8d982c6497a6b083dafce8a10f7c7beb86dde9735cece4d0a69202f  lib/libphy.a
8d36fc1211d519d692432fcf0c9aaacdd31dd8cbc17e0de753835127815b8ee9  lib/libpp.a
8cf31d078a5e8965c678ec640750770ec46b3a6107ce0d2b74994e62b57e09ad  lib/libsmartconfig.a
aba60d9cabd13da1896e21abea55d98f7089d0d2025f438b9b92253c7f1c2295  lib/libwapi.a
c2b8694a486ceaf0ec232b365a69c6bfb3bfdf20a972200ee46123c2b123f877  rom/esp32c3.rom.api.ld
da03bcb48016c2c7c4cc776adcf66fb87356787e4c8d4e0ad64d72a2a454696a  rom/esp32c3.rom.eco3.ld
a3f2108c8f7c9e8222fb125082f0d5006a369145c8edbaa1bad5419beda51fe1  rom/esp32c3.rom.eco7.ld
4ae483e57412d95c394a74a6eb8405fd7faf6ad7a9f1dc0a6adf152e5a8d3e21  rom/esp32c3.rom.ld
9af58c7604252949c7bc50765a952299e0b1c40c2dde4d724031b9c308e3ccfe  rom/esp32c3.rom.libc.ld
5f39f099ad408b7500408684be32f12e0a6b88a7cf2a6457597af81ab485c775  rom/esp32c3.rom.libgcc.ld
91a6019ad970eb718fb236b01314791221ac81d4d8f7e5c370e160d73e7d9a39  rom/esp32c3.rom.newlib-nano.ld
53aec2ffe3836250fddd161108e7751b85990a27f376528f1c5cf99b68a29f99  rom/esp32c3.rom.newlib-time.ld
05a1fa10611476774602f1fabc064799ad8414cee8f4068449ecaa76f5f44e23  rom/esp32c3.rom.newlib.ld
da6f68007ada4ad205ba9e740365e7baf8e1df7f5bca1009c5aa4363a8f26552  rom/esp32c3.rom.version.ld
a663106a12c35338dd49e228e0f7495b5917a5b311099f4fb1da3dbc51126093  sdkconfig.h
4aa69a890e37dece541286da680f3ccd71ef405a5600aad850ad9148c252d588  bootloader.bin
7f00b6c042a89b15b0cac534f82ed988caf29278ff5700b0c511eb1b5bb7c820  partition-table.bin
