# Bring-up diagnostics

Investigation tools from the ESP32-S31 radio/PSRAM bring-up campaign. They
are not product demos: each one drives a specific diagnostic surface of the
runtime or `pkg/esp` to capture evidence on a bench board.

| directory | what it probes |
| --- | --- |
| `bt-ems-probe` | Bluedroid EMS/tlsf pool state at the orca assert |
| `bt-radio-probe` | classic SPP + BLE advertisement side by side on one board |
| `esp-bt-heap-probe` | collector-heap sentinel camera across the BT bring-up stages |
| `esp-bt-psram-probe` | PSRAM-resident pattern buffer verified at every BT bring-up stage (`llgo_bt_stage_probe`) |
| `esp-cache-semantics` | S31 MSPI cache write-back/invalidate semantics (`lab.c`) |
| `psram-g1` | PSRAM heap segment G1 gate: map, pattern, read-back |
| `sram-baseline` | SRAM runtime & GC baseline: heap accounting over allocate/release cycles |

The probe machinery these drive stays idle unless armed, so production
firmware pays nothing for it (see `targets/device/esp/esp32s31-psram.c`
and the OSAL stats surfaces).
