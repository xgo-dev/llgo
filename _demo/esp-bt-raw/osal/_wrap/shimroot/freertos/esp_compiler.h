/* esp_compiler.h shim (BT build): attribute + diagnostic macros. This file
 * flat-links after the wifi tree's shim in assemble-includes.sh and
 * overrides it, because the BT tree's esp_macros.h needs the diagnostic
 * push/pop pair the wifi shim does not carry. */
#ifndef SHIM_ESP_COMPILER_H
#define SHIM_ESP_COMPILER_H
#ifndef __attribute_deprecated__
#define __attribute_deprecated__ __attribute__((deprecated))
#endif
#define ESP_COMPILER_LOG_ATTR(tag, level)
#define ESP_COMPILER_DIAGNOSTIC_PUSH_IGNORE(warning)
#define ESP_COMPILER_DIAGNOSTIC_POP(warning)
#define ESP_COMPILER_DIAGNOSTIC_IGNORE(warning)
#endif
#ifndef ESP_UNUSED
#define ESP_UNUSED(x) ((void)(x))
#endif
